package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"clubpay/internal/config"
	"clubpay/internal/core"
	clubdb "clubpay/internal/db"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPCPresenceUsesAgentEvidence(t *testing.T) {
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
	schema := "pc_presence_test_" + randomHex(6)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := clubdb.RunMigrations(ctx, pool, "../../migrations"); err != nil {
		t.Fatal(err)
	}

	const edgeToken = "test-edge-token"
	s := NewServer(config.Config{
		CoreMode: "ws", NodeMode: "cloud", EdgeSyncToken: edgeToken, DefaultPaymentProvider: "mock",
	}, pool, core.NewWSController("test-agent-token", time.Second))
	relay := core.NewEdgeWOLRelay("test-wake-token", time.Second)
	s.SetEdgeWOLRelay(relay)
	s.SetWakePCHandler(func(context.Context, string) error { return nil })
	router := s.Routes()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var club, pcID, externalID, qr string
	if err := pool.QueryRow(ctx, `
		SELECT p.club_id, p.id, p.external_pc_id, q.public_token
		FROM pc_refs p JOIN clubs c ON c.id=p.club_id JOIN zones z ON z.id=p.zone_id
		JOIN qr_codes q ON q.pc_ref_id=p.id AND q.type='static_pc'
		WHERE c.status='active' AND z.status='active' ORDER BY p.id LIMIT 1
	`).Scan(&club, &pcID, &externalID, &qr); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE pc_refs SET status_cache='available', mac_address='02:00:00:00:00:01' WHERE id=$1", pcID)
	exec("INSERT INTO controller_nodes(club_id, node_id, node_mode, sync_token_hash) VALUES($1, 'presence-node', 'edge', 'test-hash')", club)
	const mobileToken = "mob_a_presence_fixture"
	exec(`
		WITH player AS (
			INSERT INTO players(phone) VALUES('+998900000097') RETURNING id
		), session AS (
			INSERT INTO mobile_sessions(player_id, device_hash, expires_at)
			SELECT id, 'presence-test', now()+interval '1 hour' FROM player RETURNING id
		)
		INSERT INTO mobile_tokens(token_hash, session_id, kind, expires_at)
		SELECT $1, id, 'access', now()+interval '1 hour' FROM session
	`, hashToken(mobileToken))
	call := func(method, path string, payload any, token string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-Edge-Node-ID", "presence-node")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	send := func(kind, status string, at time.Time) {
		t.Helper()
		event := edgeEvent{EventID: randomHex(12), Type: kind, ExternalPCID: externalID, OccurredAt: at.Format(time.RFC3339Nano)}
		event.Payload = map[string]any{"status": status}
		w := call(http.MethodPost, "/api/edge/events", edgeEventBatch{ClubID: club, Events: []edgeEvent{event}}, edgeToken)
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", kind, w.Code, w.Body)
		}
	}
	checkMobile := func(want string, wake bool) {
		t.Helper()
		response := call(http.MethodGet, "/api/mobile/clubs/"+club, nil, mobileToken)
		var payload struct {
			Club struct {
				Zones []struct {
					PCs []struct {
						ID      string `json:"id"`
						Status  string `json:"status"`
						CanWake bool   `json:"can_wake"`
						Token   string `json:"qr_token"`
					} `json:"pcs"`
				} `json:"zones"`
			} `json:"club"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &payload) != nil {
			t.Fatalf("mobile catalog returned %d: %s", response.Code, response.Body)
		}
		for _, zone := range payload.Club.Zones {
			for _, pc := range zone.PCs {
				if pc.ID == pcID {
					if pc.Status != want || pc.CanWake != wake || (pc.Token != "") != isPayablePCStatus(want) {
						t.Fatalf("mobile expected %s (wake=%v), got %+v", want, wake, pc)
					}
					return
				}
			}
		}
		t.Fatal("PC is missing from the mobile catalog")
	}
	check := func(want string, wake bool) {
		t.Helper()
		rows, err := s.listOperationalPCs(ctx, club)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row["id"] == pcID {
				if row["status"] != want || row["can_wake"] != wake {
					t.Fatalf("want %s (wake=%v), got %#v", want, wake, row)
				}
				response := call(http.MethodGet, "/api/qr/"+qr, nil, "")
				var responseBody struct {
					PC struct{ Status string } `json:"pc"`
				}
				if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &responseBody) != nil || responseBody.PC.Status != want {
					t.Fatalf("QR wants %s, got %d: %s", want, response.Code, response.Body)
				}
				checkMobile(want, wake)
				return
			}
		}
		t.Fatal("PC is missing from the hall")
	}

	check("not_connected", false)
	list := call(http.MethodGet, "/api/mobile/clubs", nil, mobileToken)
	if list.Code != http.StatusOK || bytes.Contains(list.Body.Bytes(), []byte(`"club_online":true`)) {
		t.Fatalf("a club without an Agent should be offline, got %d: %s", list.Code, list.Body)
	}
	checkout := call(http.MethodPost, "/api/checkouts", map[string]any{"qr_token": qr, "amount_uzs": 5000}, "")
	if checkout.Code != http.StatusConflict {
		t.Fatalf("checkout should reject disconnected PC, got %d: %s", checkout.Code, checkout.Body)
	}
	sleepResponse := call(http.MethodPost, "/api/edge/pc-commands",
		edgePCCommand{ClubID: club, PCID: pcID, ExternalPCID: externalID, DesiredStatus: "sleeping"}, edgeToken)
	if sleepResponse.Code != http.StatusConflict {
		t.Fatalf("sleep should reject an unregistered PC, got %d: %s", sleepResponse.Code, sleepResponse.Body)
	}
	wakeResponse := call(http.MethodPost, "/api/mobile/pcs/"+pcID+"/wake", nil, mobileToken)
	if wakeResponse.Code != http.StatusConflict {
		t.Fatalf("wake should reject an unregistered PC, got %d: %s", wakeResponse.Code, wakeResponse.Body)
	}
	send("agent_online", "", time.Now())
	check("unknown", false)
	send("heartbeat", "available", time.Now())
	check("available", false)
	send("heartbeat", "occupied", time.Now())
	check("occupied", false)
	exec("UPDATE controller_nodes SET last_seen_at=now()-interval '16 seconds' WHERE node_id='presence-node'")
	check("offline", false)
	exec("UPDATE controller_nodes SET last_seen_at=now() WHERE node_id='presence-node'")
	exec("UPDATE core_events SET occurred_at=now()-interval '80 seconds' WHERE external_pc_id=$1", externalID)
	check("offline", false)

	web := httptest.NewServer(router)
	defer web.Close()
	relayURL := "ws" + strings.TrimPrefix(web.URL, "http") + "/api/edge/wol/ws?club_id=" + club + "&node_id=test-relay"
	socket, _, err := websocket.DefaultDialer.Dial(relayURL, http.Header{"Authorization": {"Bearer test-wake-token"}})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	for deadline := time.Now().Add(time.Second); len(relay.ConnectedClubs()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("wake relay did not register")
		}
		time.Sleep(time.Millisecond)
	}
	check("offline", true)
	send("pc_status_changed", "sleeping", time.Now())
	send("agent_offline", "", time.Now())
	check("sleeping", true)
	send("heartbeat", "available", time.Now())
	check("available", false)
}
