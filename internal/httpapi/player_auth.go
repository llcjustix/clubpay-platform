package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"clubpay/internal/core"

	"github.com/jackc/pgx/v5"
)

const (
	playerAuthTTL       = 10 * time.Minute
	telegramInitDataTTL = 10 * time.Minute
)

type playerIdentity struct {
	ID        string
	Phone     string
	FirstName string
}

// telegramMiniAppUser is trusted only after validateTelegramMiniAppInitData
// verifies Telegram's HMAC signature. initDataUnsafe in the browser is never
// used as an identity source.
type telegramMiniAppUser struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	Username  string `json:"username"`
}

type telegramMiniAppIdentity struct {
	User       telegramMiniAppUser
	StartParam string
}

func validateTelegramMiniAppInitData(raw, botToken string, now time.Time) (telegramMiniAppIdentity, error) {
	if strings.TrimSpace(botToken) == "" {
		return telegramMiniAppIdentity{}, fmt.Errorf("Telegram login is not configured")
	}
	values, err := url.ParseQuery(strings.TrimSpace(raw))
	if err != nil {
		return telegramMiniAppIdentity{}, fmt.Errorf("invalid Telegram authorization")
	}
	receivedHash := values.Get("hash")
	if receivedHash == "" {
		return telegramMiniAppIdentity{}, fmt.Errorf("Telegram authorization signature is required")
	}
	authDate, err := strconv.ParseInt(values.Get("auth_date"), 10, 64)
	if err != nil || authDate <= 0 {
		return telegramMiniAppIdentity{}, fmt.Errorf("Telegram authorization time is required")
	}
	authAt := time.Unix(authDate, 0)
	if now.Sub(authAt) > telegramInitDataTTL || authAt.After(now.Add(time.Minute)) {
		return telegramMiniAppIdentity{}, fmt.Errorf("Telegram authorization has expired. Reopen Clubpay from the QR code")
	}

	parts := make([]string, 0, len(values))
	for key, items := range values {
		if key == "hash" {
			continue
		}
		for _, item := range items {
			parts = append(parts, key+"="+item)
		}
	}
	sort.Strings(parts)
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	_, _ = secret.Write([]byte(botToken))
	check := hmac.New(sha256.New, secret.Sum(nil))
	_, _ = check.Write([]byte(strings.Join(parts, "\n")))
	if !hmac.Equal([]byte(receivedHash), []byte(fmt.Sprintf("%x", check.Sum(nil)))) {
		return telegramMiniAppIdentity{}, fmt.Errorf("Telegram authorization signature is invalid")
	}

	var user telegramMiniAppUser
	if err := json.Unmarshal([]byte(values.Get("user")), &user); err != nil || user.ID == 0 {
		return telegramMiniAppIdentity{}, fmt.Errorf("Telegram user is required")
	}
	return telegramMiniAppIdentity{User: user, StartParam: strings.TrimSpace(values.Get("start_param"))}, nil
}

func (s *Server) handleStartPlayerAuth(w http.ResponseWriter, r *http.Request) {
	var req startPlayerAuthRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.QRToken) == "" {
		writeError(w, http.StatusBadRequest, "qr_token is required")
		return
	}
	if strings.TrimSpace(s.cfg.TelegramBotToken) == "" {
		writeError(w, http.StatusServiceUnavailable, "Telegram login is not configured")
		return
	}

	var clubID, pcID string
	err := s.db.QueryRow(r.Context(), `
		SELECT q.club_id, q.pc_ref_id
		FROM qr_codes q
		JOIN clubs c ON c.id = q.club_id
		JOIN pc_refs p ON p.id = q.pc_ref_id
		WHERE q.public_token = $1 AND q.status = 'active'
		  AND q.type IN ('static_pc', 'session_extend')
		  AND c.status = 'active' AND p.status_cache <> 'deleted'
	`, req.QRToken).Scan(&clubID, &pcID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "QR token not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	username, err := s.telegramBotUsername(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Telegram login is unavailable")
		return
	}

	token := "auth_" + randomHex(18)
	expiresAt := time.Now().UTC().Add(playerAuthTTL)
	returnURL := fmt.Sprintf("%s/qr/%s?player_auth_token=%s",
		strings.TrimRight(s.cfg.FrontendBaseURL, "/"),
		url.PathEscape(req.QRToken),
		url.QueryEscape(token),
	)
	_, err = s.db.Exec(r.Context(), `
		INSERT INTO player_auth_challenges (token_hash, club_id, pc_ref_id, return_url, expires_at)
		VALUES ($1, $2, $3, $4, $5)
	`, hashToken(token), clubID, pcID, returnURL, expiresAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"auth_token":    token,
		"telegram_link": fmt.Sprintf("https://t.me/%s?start=%s", username, url.QueryEscape(token)),
		"expires_at":    expiresAt,
		"status":        "active",
	})
}

// handleMiniAppPlayerAuth turns a signed Telegram Mini App launch into the
// same short-lived, QR-scoped player token used by checkout and balance redeem.
// The player is identified by Telegram's signed user id, not a browser/device id.
func (s *Server) handleMiniAppPlayerAuth(w http.ResponseWriter, r *http.Request) {
	var req miniAppPlayerAuthRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.QRToken) == "" || strings.TrimSpace(req.InitData) == "" {
		writeError(w, http.StatusBadRequest, "qr_token and Telegram authorization are required")
		return
	}
	identity, err := validateTelegramMiniAppInitData(req.InitData, s.cfg.TelegramBotToken, time.Now())
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if identity.StartParam == "" || identity.StartParam != strings.TrimSpace(req.QRToken) {
		writeError(w, http.StatusUnauthorized, "Telegram launch does not match this QR code")
		return
	}

	var clubID, pcID string
	err = s.db.QueryRow(r.Context(), `
		SELECT q.club_id, q.pc_ref_id
		FROM qr_codes q
		JOIN clubs c ON c.id = q.club_id
		JOIN pc_refs p ON p.id = q.pc_ref_id
		WHERE q.public_token = $1 AND q.status = 'active'
		  AND q.type = 'static_pc'
		  AND c.status = 'active' AND p.status_cache <> 'deleted'
	`, req.QRToken).Scan(&clubID, &pcID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "QR token not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	chatID := strconv.FormatInt(identity.User.ID, 10)
	var player playerIdentity
	err = s.db.QueryRow(r.Context(), `
		SELECT id, phone, COALESCE(first_name, '')
		FROM players
		WHERE telegram_chat_id = $1 AND status = 'active'
	`, chatID).Scan(&player.ID, &player.Phone, &player.FirstName)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	authToken := "auth_" + randomHex(18)
	expiresAt := time.Now().UTC().Add(playerAuthTTL)
	returnURL := s.miniAppURL(req.QRToken)
	if returnURL == "" {
		returnURL = fmt.Sprintf("%s/qr/%s", strings.TrimRight(s.cfg.FrontendBaseURL, "/"), url.PathEscape(req.QRToken))
	}
	status := "active"
	var playerID any
	if err == nil {
		status = "verified"
		playerID = player.ID
	}
	_, err = s.db.Exec(r.Context(), `
		INSERT INTO player_auth_challenges (token_hash, club_id, pc_ref_id, player_id, chat_id, status, return_url, expires_at, started_at, verified_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), CASE WHEN $6 = 'verified' THEN now() ELSE NULL END)
	`, hashToken(authToken), clubID, pcID, playerID, chatID, status, returnURL, expiresAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	result := map[string]any{
		"auth_token": authToken,
		"status":     status,
		"expires_at": expiresAt,
	}
	if status == "verified" {
		balance, balanceErr := s.playerBalanceSeconds(r.Context(), s.db, player.ID, clubID)
		if balanceErr != nil {
			writeError(w, http.StatusInternalServerError, balanceErr.Error())
			return
		}
		result["player"] = map[string]any{"id": player.ID, "phone": player.Phone, "first_name": player.FirstName, "balance_seconds": balance}
	} else {
		username, usernameErr := s.telegramBotUsername(r.Context())
		if usernameErr != nil {
			writeError(w, http.StatusServiceUnavailable, "Telegram login is unavailable")
			return
		}
		result["telegram_link"] = fmt.Sprintf("https://t.me/%s?start=%s", username, url.QueryEscape(authToken))
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handlePlayerAuthStatus(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	if token == "" {
		writeError(w, http.StatusBadRequest, "auth token is required")
		return
	}
	var status string
	var expiresAt time.Time
	var playerID *string
	var clubID string
	err := s.db.QueryRow(r.Context(), `
		SELECT status, expires_at, player_id, club_id
		FROM player_auth_challenges
		WHERE token_hash = $1
	`, hashToken(token)).Scan(&status, &expiresAt, &playerID, &clubID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "authorization not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if expiresAt.Before(time.Now()) {
		status = "expired"
		_, _ = s.db.Exec(r.Context(), `UPDATE player_auth_challenges SET status = 'expired', updated_at = now() WHERE token_hash = $1 AND status <> 'expired'`, hashToken(token))
	}
	result := map[string]any{"status": status, "expires_at": expiresAt}
	if status == "verified" && playerID != nil {
		player, err := s.playerForAuthToken(r.Context(), s.db, token)
		if err == nil {
			balance, balanceErr := s.playerBalanceSeconds(r.Context(), s.db, player.ID, clubID)
			if balanceErr == nil {
				result["player"] = map[string]any{"id": player.ID, "phone": player.Phone, "first_name": player.FirstName, "balance_seconds": balance}
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) playerForAuthToken(ctx context.Context, q queryRower, token string) (playerIdentity, error) {
	var player playerIdentity
	err := q.QueryRow(ctx, `
		SELECT p.id, p.phone, COALESCE(p.first_name, '')
		FROM player_auth_challenges c
		JOIN players p ON p.id = c.player_id
		WHERE c.token_hash = $1 AND c.status = 'verified' AND c.expires_at > now() AND p.status = 'active'
	`, hashToken(token)).Scan(&player.ID, &player.Phone, &player.FirstName)
	return player, err
}

func (s *Server) verifiedPlayerForAuthToken(ctx context.Context, q queryRower, token, clubID string) (playerIdentity, error) {
	if strings.HasPrefix(token, "mob_a_") {
		return s.mobilePlayer(ctx, q, token)
	}
	var player playerIdentity
	err := q.QueryRow(ctx, `
		SELECT p.id, p.phone, COALESCE(p.first_name, '')
		FROM player_auth_challenges c
		JOIN players p ON p.id = c.player_id
		WHERE c.token_hash = $1 AND c.club_id = $2
		  AND c.status = 'verified' AND c.expires_at > now() AND p.status = 'active'
	`, hashToken(token), clubID).Scan(&player.ID, &player.Phone, &player.FirstName)
	return player, err
}

func (s *Server) playerBalanceSeconds(ctx context.Context, q queryRower, playerID, clubID string) (int, error) {
	if clubID == "" {
		var seconds int
		err := q.QueryRow(ctx, `SELECT COALESCE(SUM(seconds_balance), 0) FROM player_club_balances WHERE player_id = $1`, playerID).Scan(&seconds)
		return seconds, err
	}
	var seconds int
	err := q.QueryRow(ctx, `SELECT COALESCE(seconds_balance, 0) FROM player_club_balances WHERE player_id = $1 AND club_id = $2`, playerID, clubID).Scan(&seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return seconds, err
}

// recordPlayerTime writes an immutable ledger record before changing the fast balance projection.
// A duplicate idempotency key is a completed no-op, which makes retrying session-end events safe.
func (s *Server) recordPlayerTime(ctx context.Context, tx pgx.Tx, playerID, clubID string, secondsDelta int, kind, grantID, paymentOrderID, idempotencyKey string) error {
	if secondsDelta == 0 {
		return nil
	}
	return s.recordTimeValue(ctx, tx, playerID, clubID, secondsDelta, kind, grantID, paymentOrderID, idempotencyKey)
}

func (s *Server) claimTelegramPlayerAuthChallenge(ctx context.Context, token, chatID string) (knownPlayer bool, returnURL string, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback(ctx)
	var challengeID, storedReturnURL string
	err = tx.QueryRow(ctx, `
		UPDATE player_auth_challenges
		SET chat_id = $2, status = 'awaiting_contact', started_at = now(), updated_at = now()
		WHERE token_hash = $1 AND status = 'active' AND expires_at > now()
		  AND (chat_id IS NULL OR chat_id = $2)
		RETURNING id, COALESCE(return_url, '')
	`, hashToken(token), chatID).Scan(&challengeID, &storedReturnURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", fmt.Errorf("authorization link not found or expired")
	}
	if err != nil {
		return false, "", err
	}
	var playerID string
	err = tx.QueryRow(ctx, `SELECT id FROM players WHERE telegram_chat_id = $1 AND status = 'active'`, chatID).Scan(&playerID)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE player_auth_challenges SET player_id = $2, status = 'verified', verified_at = now(), updated_at = now() WHERE id = $1`, challengeID, playerID)
		if err != nil {
			return false, "", err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, "", err
		}
		return true, storedReturnURL, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", err
	}
	return false, storedReturnURL, nil
}

func (s *Server) completeTelegramPlayerAuth(ctx context.Context, chatID, phone, username, firstName string) (completed bool, returnURL string, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback(ctx)
	var challengeID, storedReturnURL string
	err = tx.QueryRow(ctx, `
		SELECT id, COALESCE(return_url, '') FROM player_auth_challenges
		WHERE chat_id = $1 AND status = 'awaiting_contact' AND expires_at > now()
		ORDER BY created_at DESC LIMIT 1 FOR UPDATE
	`, chatID).Scan(&challengeID, &storedReturnURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	var playerID string
	err = tx.QueryRow(ctx, `
		INSERT INTO players (phone, telegram_chat_id, telegram_username, first_name, phone_verified_at, telegram_consent_at)
		VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), now(), now())
		ON CONFLICT (phone) DO UPDATE SET
		  telegram_chat_id = EXCLUDED.telegram_chat_id,
		  telegram_username = EXCLUDED.telegram_username,
		  first_name = COALESCE(EXCLUDED.first_name, players.first_name),
		  status = 'active', phone_verified_at = now(), telegram_consent_at = now(), updated_at = now()
		RETURNING id
	`, phone, chatID, username, firstName).Scan(&playerID)
	if err != nil {
		return false, "", err
	}
	_, err = tx.Exec(ctx, `
		UPDATE player_auth_challenges
		SET player_id = $2, status = 'verified', verified_at = now(), updated_at = now()
		WHERE id = $1
	`, challengeID, playerID)
	if err != nil {
		return false, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, "", err
	}
	return true, storedReturnURL, nil
}

func (s *Server) handleRedeemPlayerBalance(w http.ResponseWriter, r *http.Request) {
	var req redeemPlayerBalanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.HasPrefix(req.PlayerAuthToken, "mob_") && mobileBearer(r) == "" {
		writeError(w, 401, "mobile_auth_required")
		return
	}
	if token := mobileBearer(r); token != "" {
		req.PlayerAuthToken = token
	}
	if strings.TrimSpace(req.QRToken) == "" || strings.TrimSpace(req.PlayerAuthToken) == "" {
		writeError(w, http.StatusBadRequest, "qr_token and player_auth_token are required")
		return
	}
	result, err := s.redeemPlayerBalanceToPC(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) redeemPlayerBalanceToPC(ctx context.Context, req redeemPlayerBalanceRequest) (map[string]any, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var pcID, clubID, externalPCID, pcStatus, qrType string
	err = tx.QueryRow(ctx, `
		SELECT p.id, p.club_id, p.external_pc_id, q.type,
		       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE state.status END
		FROM qr_codes q JOIN pc_refs p ON p.id = q.pc_ref_id JOIN zones z ON z.id = p.zone_id
		CROSS JOIN LATERAL pc_operational_state(p, $3, $4) state
		WHERE q.public_token = $1 AND q.status = 'active' AND z.status <> 'deleted' AND p.status_cache <> 'deleted'
        AND (NOT $2::boolean OR (
          EXISTS (SELECT 1 FROM clubs c WHERE c.id=p.club_id AND c.status='active')
          AND (q.type='static_pc' OR (q.type='session_extend' AND q.expires_at>now()
            AND EXISTS(SELECT 1 FROM game_access_grants g WHERE g.id=q.session_grant_id
              AND g.pc_ref_id=p.id AND g.status='accepted'
              AND COALESCE(g.grace_ends_at,g.planned_ends_at)>now())))
        ))
	`, req.QRToken, strings.HasPrefix(req.PlayerAuthToken, "mob_a_"), s.pcPresenceMode(), s.pcWakeScope()).Scan(&pcID, &clubID, &externalPCID, &qrType, &pcStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("QR token not found")
	}
	if err != nil {
		return nil, err
	}
	player, err := s.verifiedPlayerForAuthToken(ctx, tx, req.PlayerAuthToken, clubID)
	if err != nil {
		return nil, fmt.Errorf("Telegram authorization is no longer valid. Sign in again")
	}
	allowed, err := reservationAllowsPlayerSession(ctx, tx, pcID, player.ID)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, fmt.Errorf("start the reservation in ClubPay before starting this PC")
	}
	if !canUseQRForSession(pcStatus, qrType) {
		if isSessionExtensionState(pcStatus) && qrType != "session_extend" {
			return nil, fmt.Errorf("PC is occupied. Use session QR to extend")
		}
		return nil, fmt.Errorf("PC is not available")
	}
	seconds, err := s.balanceSecondsForPC(ctx, tx, player.ID, clubID, pcID)
	if err != nil {
		return nil, err
	}
	if seconds <= 0 {
		return nil, fmt.Errorf("there is no available time balance")
	}
	minutes := secondsToMinutesCeil(seconds)
	var parent activeGrantRow
	extending := isSessionExtensionState(pcStatus)
	if extending {
		var ok bool
		parent, ok, err = activeGrantForPC(ctx, tx, pcID)
		if err != nil || !ok || parent.CoreSessionID == "" {
			return nil, fmt.Errorf("active session for extension not found")
		}
		var ownerID *string
		if err := tx.QueryRow(ctx, `SELECT player_id FROM game_access_grants WHERE id = $1 FOR UPDATE`, parent.ID).Scan(&ownerID); err != nil {
			return nil, err
		}
		if ownerID != nil && *ownerID != player.ID {
			return nil, fmt.Errorf("the active session belongs to another player")
		}
		if ownerID == nil {
			_, err = tx.Exec(ctx, `UPDATE game_access_grants SET player_id = $1 WHERE id = $2`, player.ID, parent.ID)
			if err != nil {
				return nil, err
			}
		}
	}
	var grantID string
	if extending {
		err = tx.QueryRow(ctx, `
			INSERT INTO game_access_grants (club_id, pc_ref_id, player_id, parent_grant_id, duration_minutes, duration_seconds, status, core_session_id, source)
			VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7, 'player_balance') RETURNING id
		`, clubID, pcID, player.ID, parent.ID, minutes, seconds, parent.CoreSessionID).Scan(&grantID)
	} else {
		err = tx.QueryRow(ctx, `
			INSERT INTO game_access_grants (club_id, pc_ref_id, player_id, duration_minutes, duration_seconds, status, source)
			VALUES ($1, $2, $3, $4, $5, 'pending', 'player_balance') RETURNING id
		`, clubID, pcID, player.ID, minutes, seconds).Scan(&grantID)
	}
	if err != nil {
		return nil, err
	}
	if err := linkMobileOperation(ctx, tx, "", grantID); err != nil {
		return nil, err
	}
	if err := s.recordPlayerTime(ctx, tx, player.ID, clubID, -seconds, "session_start", grantID, "", "session-start:"+grantID); err != nil {
		return nil, err
	}
	// Starting access from the reservation owner's mobile app is the check-in.
	// Do this in the same transaction as the grant and balance debit: a failed
	// start must leave the reservation visible, whereas a durable grant must not
	// be rendered as a still-pending booking by either the mobile app or Agent.
	if _, err := tx.Exec(ctx, `
		UPDATE mobile_reservations
		SET status='started', updated_at=now()
		WHERE pc_ref_id=$1::uuid AND player_id=$2::uuid
		  AND status IN ('confirmed','checked_in')
		  AND starts_at-interval '15 minutes'<=now()
		  AND starts_at+interval '15 minutes'>=now()
	`, pcID, player.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// Cloud owns the mobile balance and grant, but it never owns the LAN Agent
	// WebSocket. Leave root and extension grants pending for the primary
	// Controller's durable pull instead of issuing a direct core command.
	if s.cloudNodeMode() {
		return map[string]any{"success": true, "status": "queued", "grant_id": grantID, "seconds_used": seconds, "minutes_used": minutes, "extended": extending}, nil
	}

	if extending {
		if err := s.extendGrantSession(ctx, grantID, parent.ID, parent.CoreSessionID, clubID, pcID, externalPCID, seconds, "player_balance", "", ""); err != nil {
			// extend_session, like start_session, can time out after delivery. Keep
			// the debit and let its resulting session_extended event or durable
			// retry settle the child grant instead of minting a duplicate balance.
			_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET last_error=$1 WHERE id=$2 AND status IN ('pending','applying')`, err.Error(), grantID)
			return nil, err
		}
		return map[string]any{"success": true, "grant_id": grantID, "seconds_used": seconds, "minutes_used": minutes, "extended": true}, nil
	}
	extendURL, err := s.createSessionExtendURL(ctx, clubID, pcID, grantID, time.Now().UTC().Add(time.Duration(seconds)*time.Second+s.sessionGraceDuration()))
	if err != nil {
		s.refundPlayerBalance(ctx, player.ID, clubID, seconds, grantID, err.Error())
		return nil, err
	}
	if !extending {
		// In the rare direct-Controller mobile path, apply the same one-player /
		// one-PC rule as the normal Cloud → primary Controller flow.
		if err := s.handoffPlayerSession(ctx, player.ID, pcID); err != nil {
			s.deactivateSessionExtendQR(ctx, grantID)
			s.refundPlayerBalance(ctx, player.ID, clubID, seconds, grantID, err.Error())
			return nil, err
		}
	}
	start, err := s.core.StartSession(ctx, core.StartSessionCommand{RequestID: "start_" + grantID, GrantID: grantID, ClubID: clubID, PCID: pcID, PCExternalID: externalPCID, DurationSeconds: seconds, DurationMinutes: minutes, GraceSeconds: s.cfg.SessionGraceSeconds, Source: "player_balance", ExtendURL: extendURL, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		// The command can time out after the Agent has already received it. A
		// refund here races the later session_started event: the player gets the
		// debit back and then receives the remaining session time as well. Keep
		// the grant pending so the durable Controller retry/event path decides
		// whether it started; only failures before a command is sent are refunded.
		_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET last_error=$1 WHERE id=$2 AND status='pending'`, err.Error(), grantID)
		return nil, err
	}
	coreSessionID := start.CoreSessionID
	if coreSessionID == "" {
		coreSessionID = "core-session-" + grantID
	}
	endsAt := time.Now().UTC().Add(time.Duration(seconds) * time.Second)
	if start.EndsAt != nil {
		endsAt = *start.EndsAt
	}
	_, err = s.db.Exec(ctx, `UPDATE game_access_grants SET status = 'accepted', core_session_id = $1, accepted_at = now(), planned_ends_at = $2, grace_ends_at = $3, last_error = NULL WHERE id = $4`, coreSessionID, endsAt, endsAt.Add(s.sessionGraceDuration()), grantID)
	if err != nil {
		return nil, err
	}
	s.updateSessionExtendQRExpiry(ctx, grantID, endsAt.Add(s.sessionGraceDuration()))
	_, _ = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = 'occupied' WHERE id = $1`, pcID)
	return map[string]any{"success": true, "grant_id": grantID, "core_session_id": coreSessionID, "seconds_used": seconds, "minutes_used": minutes}, nil
}

func (s *Server) refundPlayerBalance(ctx context.Context, playerID, clubID string, seconds int, grantID, cause string) bool {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback(ctx)
	// A refund is valid only before a session can become active. If a late Agent
	// acknowledgement already moved this grant forward, leave its debit intact;
	// session_started/session_ended will settle that one authoritative session.
	var marked string
	err = tx.QueryRow(ctx, `
		UPDATE game_access_grants
		SET status='start_failed', last_error=$1
		WHERE id=$2 AND status='pending' AND core_session_id IS NULL
		RETURNING id::text
	`, cause, grantID).Scan(&marked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		return false
	}
	if err := s.recordPlayerTime(ctx, tx, playerID, clubID, seconds, "session_start_refund", grantID, "", "session-refund:"+grantID); err != nil {
		return false
	}
	return tx.Commit(ctx) == nil
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
