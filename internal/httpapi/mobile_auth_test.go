package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"clubpay/internal/config"
	"clubpay/internal/core"
	clubdb "clubpay/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

type mobileTestTransport func(*http.Request) (*http.Response, error)

func (f mobileTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMobileInputAndSecrets(t *testing.T) {
	for _, phone := range []string{"+998901234567", "+998991112233"} {
		if !mobilePhonePattern.MatchString(phone) {
			t.Fatal("valid phone rejected")
		}
	}
	for _, phone := range []string{"+79012345678", "998901234567", "+9989012345678", "+99890abc4567"} {
		if mobilePhonePattern.MatchString(phone) {
			t.Fatal("invalid phone accepted")
		}
	}
	secret := mobileSecret("mob_a_")
	if len(secret) != 70 || secret == hashToken(secret) {
		t.Fatal("bad token")
	}
	if mobileOTPHash("pepper1", "123456") == mobileOTPHash("pepper2", "123456") {
		t.Fatal("OTP not bound to pepper")
	}
	s := NewServer(config.Config{}, nil, core.NewMockAdapter())
	for _, path := range []string{"/api/mobile/me", "/api/mobile/balances", "/api/mobile/orders/test", "/api/mobile/sessions/test"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer auth_qr_token")
		w := httptest.NewRecorder()
		s.Routes().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("%s accepted QR credentials", path)
		}
	}
}

func TestMobileTestPaymentAccess(t *testing.T) {
	profile := playerIdentity{Phone: "+998901234567"}
	if !(&Server{cfg: config.Config{MobileTestPaymentsEnabled: true}}).mobileTestPaymentAllowed(profile) {
		t.Fatal("an empty beta allowlist must enable test payments for every verified mobile profile")
	}
	if (&Server{cfg: config.Config{MobileTestPaymentsEnabled: false}}).mobileTestPaymentAllowed(profile) {
		t.Fatal("disabled beta test payments must remain unavailable")
	}
	if (&Server{cfg: config.Config{MobileTestPaymentsEnabled: true}}).mobileTestPaymentAllowed(playerIdentity{}) {
		t.Fatal("profiles without a verified phone must not access test payments")
	}
}

// Uses an isolated schema in an explicitly configured disposable PostgreSQL DB.
// Telegram HTTP calls are intercepted; no real messages or payments are sent.
func TestMobileIntegration(t *testing.T) {
	databaseURL := os.Getenv("MOBILE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set MOBILE_TEST_DATABASE_URL for PostgreSQL integration tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "mobile_test_" + randomHex(6)
	if _, err = admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`)
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = clubdb.RunMigrations(ctx, pool, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	// Migration must be restart-safe.
	if err = clubdb.RunMigrations(ctx, pool, "../../migrations"); err != nil {
		t.Fatal(err)
	}
	s := NewServer(config.Config{SMSUsername: "test-sms", SMSSecretKey: "test-sms-pepper", SMSService: 1, TelegramBotToken: "test-bot-pepper", TelegramBotUsername: "clubpay_test", TelegramWebhookSecret: "test-hook", MobileReturnBaseURL: "http://localhost:7357", FrontendBaseURL: "http://localhost:5173", PublicBaseURL: "http://localhost:8080", DefaultPaymentProvider: "mock", MobileTestPaymentsEnabled: true, MobileTestPaymentPhones: []string{"+998901234567"}, SessionGraceSeconds: 180}, pool, core.NewMockAdapter())
	var mu sync.Mutex
	var delivered string
	original := http.DefaultClient
	http.DefaultClient = &http.Client{Transport: mobileTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.telegram.org" {
			return nil, fmt.Errorf("unexpected network destination")
		}
		var j map[string]any
		_ = json.NewDecoder(r.Body).Decode(&j)
		mu.Lock()
		delivered, _ = j["text"].(string)
		mu.Unlock()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}
	defer func() { http.DefaultClient = original }()
	call := func(method, path, token, key string, body any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r.RemoteAddr = "127.0.0.1:1234"
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		s.Routes().ServeHTTP(w, r)
		var j map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &j)
		return w.Code, j
	}
	expect := func(want int, method, path, token, key string, body any) map[string]any {
		t.Helper()
		code, j := call(method, path, token, key, body)
		if code != want {
			t.Fatalf("%s %s: got %d want %d: %v", method, path, code, want, j)
		}
		return j
	}
	device := strings.Repeat("d", 32)
	challenge := func(phone string) string {
		return expect(201, "POST", "/api/mobile/auth/challenge", "", "", map[string]any{"phone": phone, "device_id": device})["challenge"].(string)
	}
	// New challenges use SMS. Capture only requests sent to the test transport.
	oldSMS := mobileSMSHTTPClient
	defer func() { mobileSMSHTTPClient = oldSMS }()
	var deliveredPhone, deliveredCode string
	mobileSMSHTTPClient = &http.Client{Transport: mobileTestTransport(func(r *http.Request) (*http.Response, error) {
		var payload struct{ Message struct{ Phone, Text string } }
		if r.Method != http.MethodPost || r.URL.String() != mobileSMSEndpoint || json.NewDecoder(r.Body).Decode(&payload) != nil {
			return nil, fmt.Errorf("unexpected SMS request")
		}
		deliveredPhone = payload.Message.Phone
		deliveredCode = regexp.MustCompile(`[0-9]{6}`).FindString(payload.Message.Text)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"transactionid":1}`)), Header: make(http.Header)}, nil
	})}
	smsChallenge := func(phone string) (string, string) {
		t.Helper()
		deliveredPhone, deliveredCode = "", ""
		ch := challenge(phone)
		if deliveredPhone != strings.TrimPrefix(phone, "+") || deliveredCode == "" {
			t.Fatal("SMS did not reach the expected test phone")
		}
		return ch, deliveredCode
	}
	// Historical Telegram rows exercise contact ownership separately. They
	// must not become valid SMS sessions through the current verify route.
	legacyChallenge := func(phone string) string {
		t.Helper()
		token := mobileSecret("m_")[:62]
		if _, err := pool.Exec(ctx, `INSERT INTO mobile_auth_challenges(token_hash,phone,device_hash,status,expires_at)
		    VALUES($1,$2,$3,'pending',now()+interval '5 minutes')`, hashToken(token), phone, hashToken(device)); err != nil {
			t.Fatal(err)
		}
		return token
	}
	ch := legacyChallenge("+998901234567")
	// A manually typed /start must offer the mobile contact flow rather than
	// falling into the legacy voucher flow.
	mu.Lock()
	delivered = ""
	mu.Unlock()
	if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: telegramMessage{Text: "/start", Chat: telegramChat{ID: 700}, From: telegramUser{ID: 700}}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	bareStartMessage := delivered
	mu.Unlock()
	if !strings.Contains(bareStartMessage, "Подтвердите номер из приложения") || strings.Contains(bareStartMessage, "Номер привязан") {
		t.Fatalf("bare start entered the legacy flow: %q", bareStartMessage)
	}
	// Telegram clients may attach an opaque start argument even though the
	// player has just pressed the ordinary Start button. It must still enter
	// mobile authorization rather than the historical voucher flow.
	mu.Lock()
	delivered = ""
	mu.Unlock()
	if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: telegramMessage{Text: "/start telegram_web", Chat: telegramChat{ID: 702}, From: telegramUser{ID: 702}}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	parameterStartMessage := delivered
	mu.Unlock()
	if !strings.Contains(parameterStartMessage, "Подтвердите номер из приложения") || strings.Contains(parameterStartMessage, "Номер привязан") {
		t.Fatalf("parameterized start entered the legacy flow: %q", parameterStartMessage)
	}
	// A first-time player does not need a signed Telegram start payload: after
	// one normal /start, their own contact must claim the matching pending
	// mobile challenge and receive an OTP without entering voucher handling.
	freshPhone := "+998905555556"
	freshChallenge := legacyChallenge(freshPhone)
	mu.Lock()
	delivered = ""
	mu.Unlock()
	freshMessage := telegramMessage{Text: "/start", Chat: telegramChat{ID: 701}, From: telegramUser{ID: 701}}
	if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: freshMessage}); err != nil {
		t.Fatal(err)
	}
	freshMessage.Text = ""
	freshMessage.Contact = telegramContact{PhoneNumber: freshPhone, UserID: 701}
	if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: freshMessage}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	freshMessageText := delivered
	mu.Unlock()
	if strings.Contains(freshMessageText, "Номер привязан") || !strings.Contains(freshMessageText, "Код входа ClubPay") {
		t.Fatalf("fresh mobile contact entered legacy flow: %q", freshMessageText)
	}
	freshOTP := regexp.MustCompile(`[0-9]{6}`).FindString(freshMessageText)
	if freshOTP == "" {
		t.Fatal("fresh mobile flow did not deliver an OTP")
	}
	expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": freshChallenge, "device_id": device, "otp": freshOTP})
	// Wrong contact and forwarded contact cannot verify the requested phone.
	msg := telegramMessage{Text: "/start " + ch, Chat: telegramChat{ID: 77}, From: telegramUser{ID: 77}}
	if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: msg}); err != nil {
		t.Fatal(err)
	}
	for _, contact := range []telegramContact{{PhoneNumber: "+998901111111", UserID: 77}, {PhoneNumber: "+998901234567", UserID: 88}, {PhoneNumber: "+998901234567", UserID: 0}} {
		msg.Text = ""
		msg.Contact = contact
		if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: msg}); err != nil {
			t.Fatal(err)
		}
		var status string
		_ = pool.QueryRow(ctx, `SELECT status FROM mobile_auth_challenges WHERE token_hash=$1`, hashToken(ch)).Scan(&status)
		if status != "contact" {
			t.Fatal("foreign contact accepted")
		}
	}
	msg.Contact = telegramContact{PhoneNumber: "+998901234567", UserID: 77}
	if _, err = s.processTelegramUpdate(ctx, telegramUpdate{Message: msg}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	otp := regexp.MustCompile(`[0-9]{6}`).FindString(delivered)
	mu.Unlock()
	if otp == "" {
		t.Fatal("missing OTP")
	}
	expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": otp})
	ch, otp = smsChallenge("+998901234567")
	verify := map[string]any{"challenge": ch, "device_id": device, "otp": otp}
	expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": strings.Repeat("x", 32), "otp": otp})
	tokens := expect(200, "POST", "/api/mobile/auth/verify", "", "", verify)
	access := tokens["access_token"].(string)
	refresh := tokens["refresh_token"].(string)
	expect(401, "POST", "/api/mobile/auth/verify", "", "", verify)
	me := expect(200, "GET", "/api/mobile/me", access, "", nil)
	if me["phone"] != "+998901234567" {
		t.Fatal("phone profile mismatch")
	}
	balances := expect(200, "GET", "/api/mobile/balances", access, "", nil)
	if len(balances["balances"].([]any)) != 0 {
		t.Fatal("fake balance")
	}
	// A previously confirmed bot contact receives a new mobile OTP directly
	// from a signed app link; it must not fall through to voucher delivery.
	knownPhone := "+998906666666"
	knownChat := int64(66)
	if _, err = pool.Exec(ctx, `INSERT INTO telegram_users(phone,chat_id,status) VALUES($1,$2,'active')`, knownPhone, fmt.Sprint(knownChat)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	delivered = ""
	mu.Unlock()
	ch = legacyChallenge(knownPhone)
	if err = s.deliverMobileOTPToBoundTelegram(ctx, ch, knownPhone); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	knownMessage := delivered
	mu.Unlock()
	if !strings.Contains(knownMessage, "Код входа ClubPay") || strings.Contains(knownMessage, "Ваш ваучер") {
		t.Fatalf("known mobile binding did not receive an OTP: %q", knownMessage)
	}
	knownOTP := regexp.MustCompile(`[0-9]{6}`).FindString(knownMessage)
	if knownOTP == "" {
		t.Fatal("known mobile binding received no OTP digits")
	}
	expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": knownOTP})
	ch, otp = smsChallenge(knownPhone)
	expect(200, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": otp})
	var rawStored int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM mobile_tokens WHERE token_hash=$1 OR token_hash=$2`, access, refresh).Scan(&rawStored)
	if rawStored != 0 {
		t.Fatal("raw token persisted")
	}
	rotated := expect(200, "POST", "/api/mobile/auth/refresh", "", "", map[string]any{"refresh_token": refresh, "device_id": device})
	expect(401, "GET", "/api/mobile/me", access, "", nil)
	access = rotated["access_token"].(string)
	expect(200, "GET", "/api/mobile/me", access, "", nil)
	expect(401, "POST", "/api/mobile/auth/refresh", "", "", map[string]any{"refresh_token": refresh, "device_id": device})
	expect(401, "GET", "/api/mobile/me", access, "", nil)
	ch, otp = smsChallenge("+998901234567")
	tokens = expect(200, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": otp})
	access = tokens["access_token"].(string)
	// Seed game time directly in the fixture, preserving the existing ledger path.
	var club, pc, qr, tariff string
	err = pool.QueryRow(ctx, `SELECT c.id,p.id,q.public_token,t.id FROM clubs c JOIN pc_refs p ON p.club_id=c.id JOIN qr_codes q ON q.pc_ref_id=p.id JOIN tariff_blocks t ON t.zone_id=p.zone_id WHERE q.type='static_pc' LIMIT 1`).Scan(&club, &pc, &qr, &tariff)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE clubs SET controller_synced_at=now() WHERE id=$1`, club); err != nil {
		t.Fatal(err)
	}
	// The mobile catalog is the public selection path. It exposes only the
	// signed-in user's visible club/zone/PC data; the opaque QR token merely
	// preserves the existing checkout protocol after the player picks a PC.
	expect(401, "GET", "/api/mobile/clubs", "", "", nil)
	catalog := expect(200, "GET", "/api/mobile/clubs", access, "", nil)
	clubs := catalog["clubs"].([]any)
	foundClub := false
	for _, item := range clubs {
		if item.(map[string]any)["club_id"] == club {
			foundClub = true
			break
		}
	}
	if !foundClub {
		t.Fatalf("mobile club catalog missing fixture club: %#v", catalog)
	}
	detail := expect(200, "GET", "/api/mobile/clubs/"+club, access, "", nil)
	zones := detail["club"].(map[string]any)["zones"].([]any)
	if len(zones) == 0 || len(zones[0].(map[string]any)["pcs"].([]any)) == 0 {
		t.Fatalf("mobile club detail missing PCs: %#v", detail)
	}
	if zones[0].(map[string]any)["pcs"].([]any)[0].(map[string]any)["qr_token"] == "" {
		t.Fatalf("mobile club PC did not retain a checkout token: %#v", detail)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.recordPlayerTime(ctx, tx, me["id"].(string), club, 725, "manual_adjustment", "", "", "fixture-seconds"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	balances = expect(200, "GET", "/api/mobile/balances", access, "", nil)
	balance := balances["balances"].([]any)[0].(map[string]any)
	if balance["seconds_balance"] != float64(725) {
		t.Fatal("seconds changed")
	}
	if amount, ok := balance["balance_uzs"].(float64); !ok || amount <= 0 {
		t.Fatalf("missing monetary club balance: %#v", balance["balance_uzs"])
	}
	body := map[string]any{"qr_token": qr, "tariff_block_id": tariff, "payment_provider": "mock"}
	publicQR := expect(200, "GET", "/api/qr/"+qr, "", "", nil)
	for _, provider := range publicQR["payment_providers"].([]any) {
		if provider.(map[string]any)["provider"] == "mock" {
			t.Fatal("public QR exposed mobile test payment")
		}
	}
	authorizedQR := expect(200, "GET", "/api/qr/"+qr, access, "", nil)
	var mobileTestProvider bool
	for _, provider := range authorizedQR["payment_providers"].([]any) {
		if provider.(map[string]any)["provider"] == "mock" && provider.(map[string]any)["configured"] == true {
			mobileTestProvider = true
		}
	}
	if !mobileTestProvider {
		t.Fatal("allowed mobile profile did not receive test payment")
	}
	expect(400, "POST", "/api/checkouts", access, "", body)
	bodyWithToken := map[string]any{"qr_token": qr, "tariff_block_id": tariff, "payment_provider": "mock", "player_auth_token": access}
	expect(401, "POST", "/api/checkouts", "", "", bodyWithToken)
	checkout := expect(201, "POST", "/api/checkouts", access, "checkout-test-key-001", body)
	duplicate := expect(201, "POST", "/api/checkouts", access, "checkout-test-key-001", body)
	invoice := checkout["order"].(map[string]any)["invoice_id"].(string)
	if duplicate["order"].(map[string]any)["invoice_id"] != invoice {
		t.Fatal("duplicate order")
	}
	expect(409, "POST", "/api/checkouts", access, "checkout-test-key-001", map[string]any{"qr_token": qr, "amount_uzs": 5000})
	status := expect(200, "GET", "/api/mobile/orders/"+invoice, access, "", nil)
	if status["grant_status"] == "accepted" {
		t.Fatal("unpaid session marked started")
	}
	expect(404, "GET", "/api/mobile/orders/cp_other", access, "", nil)
	expect(403, "POST", "/api/payments/mock/success/"+invoice, "", "", nil)
	expect(401, "POST", "/api/mobile/payments/test/success/"+invoice, "", "", nil)
	expect(200, "POST", "/api/mobile/payments/test/success/"+invoice, access, "", nil)
	status = expect(200, "GET", "/api/mobile/orders/"+invoice, access, "", nil)
	if status["grant_status"] != "accepted" {
		t.Fatalf("mobile test payment did not start through the connected Agent: %v", status)
	}
	var ledgerBalance int
	_ = pool.QueryRow(ctx, `SELECT seconds_balance FROM player_club_balances WHERE player_id=$1 AND club_id=$2`, me["id"], club).Scan(&ledgerBalance)
	if ledgerBalance != 0 {
		t.Fatal("existing time was not auto-applied")
	}
	// Foreign mobile player cannot read the order/grant or operation.
	ch2, otp2 := smsChallenge("+998902222222")
	other := expect(200, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch2, "device_id": device, "otp": otp2})["access_token"].(string)
	expect(403, "POST", "/api/mobile/payments/test/success/"+invoice, other, "", nil)
	expect(404, "GET", "/api/mobile/orders/"+invoice, other, "", nil)
	expect(404, "GET", "/api/mobile/sessions/"+status["grant_id"].(string), other, "", nil)
	expect(404, "GET", "/api/mobile/operations/checkout-test-key-001", other, "", nil)
	// End the profile session through the existing mechanism and return seconds.
	if _, err = s.finishGrant(ctx, status["grant_id"].(string), "player_end", 321); err != nil {
		t.Fatal(err)
	}
	balances = expect(200, "GET", "/api/mobile/balances", access, "", nil)
	if balances["balances"].([]any)[0].(map[string]any)["seconds_balance"] != float64(321) {
		t.Fatal("remaining seconds not returned")
	}
	// A different zone costs twice as much: 321 Standard seconds become
	// 160 VIP seconds, with the half-second value retained in the club balance.
	var vipZone, vipPC string
	if err = pool.QueryRow(ctx, `INSERT INTO zones(club_id,name,hourly_price_tiyin) SELECT $1,'VIP conversion',reference_price_tiyin*2 FROM player_club_balances WHERE player_id=$2 AND club_id=$1 RETURNING id`, club, me["id"]).Scan(&vipZone); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `INSERT INTO pc_refs(club_id,zone_id,external_pc_id,number,label) SELECT $1,$2,'vip-conversion',MAX(number)+1,'VIP conversion PC' FROM pc_refs WHERE club_id=$1 RETURNING id`, club, vipZone).Scan(&vipPC); err != nil {
		t.Fatal(err)
	}
	qr = "pc_vip_conversion"
	if _, err = pool.Exec(ctx, `INSERT INTO qr_codes(club_id,pc_ref_id,type,public_token,status) VALUES($1,$2,'static_pc',$3,'active')`, club, vipPC, qr); err != nil {
		t.Fatal(err)
	}
	balances = expect(200, "GET", "/api/mobile/balances", access, "", nil)
	var foundVIP bool
	for _, value := range balances["balances"].([]any)[0].(map[string]any)["zones"].([]any) {
		z := value.(map[string]any)
		if z["id"] == vipZone {
			foundVIP = true
			if z["seconds_available"] != float64(160) {
				t.Fatal("wrong VIP preview", z)
			}
		}
	}
	if !foundVIP {
		t.Fatal("missing zone equivalents")
	}
	// A reservation is consumed by the session created from its owner's mobile
	// balance and remains resolved after the Agent ends that session.
	var reservationID string
	if err = pool.QueryRow(ctx, `
		INSERT INTO mobile_reservations(player_id,club_id,pc_ref_id,starts_at,duration_minutes,entry_code,status)
		VALUES($1,$2,$3,now(),60,'654321','confirmed') RETURNING id
	`, me["id"], club, vipPC).Scan(&reservationID); err != nil {
		t.Fatal(err)
	}
	redeem := expect(200, "POST", "/api/player-balance/redeem", access, "redeem-test-key-001", map[string]any{"qr_token": qr})
	again := expect(200, "POST", "/api/player-balance/redeem", access, "redeem-test-key-001", map[string]any{"qr_token": qr})
	if redeem["grant_id"] != again["grant_id"] || redeem["seconds_used"] != float64(160) {
		t.Fatal("duplicate balance redemption")
	}
	balanceStatus := expect(200, "GET", "/api/mobile/sessions/"+redeem["grant_id"].(string), access, "", nil)
	if balanceStatus["grant_status"] != "accepted" {
		t.Fatal("mobile balance grant did not start")
	}
	var reservationStatus string
	if err = pool.QueryRow(ctx, `SELECT status FROM mobile_reservations WHERE id=$1`, reservationID).Scan(&reservationStatus); err != nil || reservationStatus != "started" {
		t.Fatalf("reservation after mobile start = %q, %v", reservationStatus, err)
	}

	if _, err = s.finishGrant(ctx, redeem["grant_id"].(string), "player_end", 160); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT status FROM mobile_reservations WHERE id=$1`, reservationID).Scan(&reservationStatus); err != nil || reservationStatus != "completed" {
		t.Fatalf("reservation after Agent session end = %q, %v", reservationStatus, err)
	}
	// Records left by older Controllers are repaired on the next mobile or
	// Agent bootstrap read rather than being shown as a new pending booking.
	if _, err = pool.Exec(ctx, `UPDATE mobile_reservations SET status='confirmed',updated_at=now() WHERE id=$1`, reservationID); err != nil {
		t.Fatal(err)
	}
	s.resolveCompletedReservations(ctx)
	if err = pool.QueryRow(ctx, `SELECT status FROM mobile_reservations WHERE id=$1`, reservationID).Scan(&reservationStatus); err != nil || reservationStatus != "completed" {
		t.Fatalf("stale reservation repair = %q, %v", reservationStatus, err)
	}
	balances = expect(200, "GET", "/api/mobile/balances", access, "", nil)
	if balances["balances"].([]any)[0].(map[string]any)["seconds_balance"] != float64(321) {
		t.Fatal("VIP round trip lost value")
	}

	expect(204, "POST", "/api/mobile/auth/logout", "", "", map[string]any{"refresh_token": tokens["refresh_token"], "device_id": device})
	expect(401, "GET", "/api/mobile/me", access, "", nil)
	// OTP lockout and expiration.
	_, _ = pool.Exec(ctx, `DELETE FROM mobile_rate_limits`)
	ch, otp = smsChallenge("+998903333333")
	wrong := "000000"
	if otp == wrong {
		wrong = "111111"
	}
	for i := 0; i < 5; i++ {
		expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": wrong})
	}
	expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": otp})
	ch, otp = smsChallenge("+998904444444")
	_, _ = pool.Exec(ctx, `UPDATE mobile_auth_challenges SET otp_expires_at=$2 WHERE token_hash=$1`, hashToken(ch), time.Now().Add(-time.Second))
	expect(401, "POST", "/api/mobile/auth/verify", "", "", map[string]any{"challenge": ch, "device_id": device, "otp": otp})
	_, _ = pool.Exec(ctx, `DELETE FROM mobile_rate_limits`)
	for i := 0; i < 5; i++ {
		challenge("+998905555555")
	}
	expect(429, "POST", "/api/mobile/auth/challenge", "", "", map[string]any{"phone": "+998905555555", "device_id": device})
	var count int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'mobile.%'`).Scan(&count)
	if count < 10 {
		t.Fatal("missing audit trail")
	}
}
