package httpapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"clubpay/internal/authsecurity"
	"clubpay/internal/bootpower"
	"clubpay/internal/config"
	"clubpay/internal/core"
	"clubpay/internal/payments"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Server struct {
	cfg                  config.Config
	db                   *pgxpool.Pool
	core                 core.Adapter
	bootRecovery         *bootpower.Config
	edgeWOLRelay         http.Handler
	wakePC               core.WakeHandler
	edgeSyncMu           sync.Mutex
	agentUpdateMu        sync.Mutex
	agentUpdate          core.AgentUpdateCommand
	agentUpdateScheduled map[string]string
	agentUpdateLast      string
}

type coreEventSubscriber interface {
	SetEventHandler(core.EventHandler)
}

var paymeSandboxPageTemplate = template.Must(template.New("payme-sandbox").Parse(`<!doctype html>
<html lang="ru">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Payme sandbox</title>
  <style>
    :root { color-scheme: dark; }
    body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: #08111d; color: #f7fbff; font-family: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
    main { width: min(420px, calc(100vw - 32px)); padding: 24px; border: 1px solid #243852; border-radius: 16px; background: #101b2a; box-shadow: 0 18px 50px rgba(0,0,0,.25); }
    small { display: block; margin-bottom: 10px; color: #2fd0c4; font-weight: 900; letter-spacing: .08em; text-transform: uppercase; }
    h1 { margin: 0 0 10px; font-size: 24px; line-height: 1.15; }
    p { margin: 0 0 18px; color: #9fb1c8; line-height: 1.45; }
    dl { display: grid; grid-template-columns: 1fr auto; gap: 8px 16px; margin: 0 0 20px; color: #c8d7ea; }
    dt { color: #7f93ab; }
    dd { margin: 0; font-weight: 800; }
    button, a { display: inline-flex; align-items: center; justify-content: center; width: 100%; min-height: 48px; border-radius: 12px; font: 800 16px system-ui, sans-serif; text-decoration: none; box-sizing: border-box; }
    button { border: 0; background: #2fd0c4; color: #031116; cursor: pointer; }
    a { margin-top: 10px; border: 1px solid #31445e; color: #d9e7f8; background: #162336; }
  </style>
</head>
<body>
  <main>
    <small>Payme sandbox</small>
    <h1>{{if .Paid}}Оплата уже проведена{{else}}Тестовая оплата{{end}}</h1>
    <p>{{if .Paid}}Этот заказ уже оплачен. Можно вернуться на страницу проверки.{{else}}Это внутренняя sandbox-страница Clubpay. Она имитирует успешный Payme callback для проверки полного MVP-флоу.{{end}}</p>
    <dl>
      <dt>Заказ</dt><dd>{{.InvoiceID}}</dd>
      <dt>Сумма</dt><dd>{{.AmountUZS}} сум</dd>
    </dl>
    {{if .Paid}}
      <a href="{{.ReturnURL}}">Вернуться в Clubpay</a>
    {{else}}
      <form method="post" action="{{.PayURL}}">
        <button type="submit">Оплатить тестово</button>
      </form>
      <a href="{{.ReturnURL}}">Вернуться без оплаты</a>
    {{end}}
  </main>
</body>
</html>`))

var paymeCheckoutPageTemplate = template.Must(template.New("payme-checkout").Parse(`<!doctype html>
<html lang="ru">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>Переход в Payme</title>
  <style>
    :root { color-scheme: dark; }
    body { margin: 0; min-height: 100vh; display: grid; place-items: center; background: #08111d; color: #f7fbff; font-family: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
    main { width: min(420px, calc(100vw - 32px)); padding: 24px; border: 1px solid #243852; border-radius: 16px; background: #101b2a; box-shadow: 0 18px 50px rgba(0,0,0,.25); }
    small { display: block; margin-bottom: 10px; color: #2fd0c4; font-weight: 900; letter-spacing: .08em; text-transform: uppercase; }
    h1 { margin: 0 0 10px; font-size: 24px; line-height: 1.15; }
    p { margin: 0 0 18px; color: #9fb1c8; line-height: 1.45; }
    button, a { display: inline-flex; align-items: center; justify-content: center; width: 100%; min-height: 48px; border-radius: 12px; font: 800 16px system-ui, sans-serif; text-decoration: none; box-sizing: border-box; }
    button { border: 0; background: #2fd0c4; color: #031116; cursor: pointer; }
    a { margin-top: 10px; border: 1px solid #31445e; color: #d9e7f8; background: #162336; }
  </style>
</head>
<body>
  <main>
    <small>Payme</small>
    <h1>Открываем оплату</h1>
    <p>Если переход не начался автоматически, нажмите кнопку ниже.</p>
    <form id="payme-form" method="post" action="{{.ActionURL}}">
      <input type="hidden" name="merchant" value="{{.MerchantID}}">
      <input type="hidden" name="amount" value="{{.Amount}}">
      <input type="hidden" name="account[order_id]" value="{{.InvoiceID}}">
      <input type="hidden" name="lang" value="ru">
      <input type="hidden" name="callback" value="{{.ReturnURL}}">
      <input type="hidden" name="callback_timeout" value="1500">
      <input type="hidden" name="description" value="{{.Description}}">
      {{if .Detail}}<input type="hidden" name="detail" value="{{.Detail}}">{{end}}
      <button type="submit">Перейти в Payme</button>
    </form>
    <a href="{{.ReturnURL}}">Вернуться в Clubpay</a>
  </main>
  <script>
    document.getElementById('payme-form').submit();
  </script>
</body>
</html>`))

func NewServer(cfg config.Config, db *pgxpool.Pool, coreAdapter core.Adapter) *Server {
	server := &Server{cfg: cfg, db: db, core: coreAdapter, agentUpdateScheduled: make(map[string]string)}
	if cfg.BootRecoveryObserverConfig != "" {
		// An unreadable/invalid optional observer never relaxes the default guard.
		data, err := os.ReadFile(cfg.BootRecoveryObserverConfig)
		var power bootpower.Config
		if err == nil && json.Unmarshal(data, &power) == nil && power.Validate() == nil {
			server.bootRecovery = &power
		}
	}
	if subscriber, ok := coreAdapter.(coreEventSubscriber); ok {
		subscriber.SetEventHandler(server.handleCoreWSEvent)
	}
	if gate, ok := coreAdapter.(interface {
		SetCommandGate(func(context.Context, string, string) (func(), error))
	}); ok && cfg.BootGuardToken != "" {
		gate.SetCommandGate(server.bootCommandGate)
	}
	return server
}

// SetAgentUpdateRelease is called by the primary Controller's release watcher.
// A new version clears only the in-memory dispatch markers; Agents still make
// the final free/busy decision themselves before their process is restarted.
func (s *Server) SetAgentUpdateRelease(update core.AgentUpdateCommand) {
	if strings.TrimSpace(update.Version) == "" || strings.TrimSpace(update.DownloadURL) == "" || strings.TrimSpace(update.ChecksumURL) == "" {
		return
	}
	s.agentUpdateMu.Lock()
	defer s.agentUpdateMu.Unlock()
	if s.agentUpdate.Version != update.Version {
		s.agentUpdateScheduled = make(map[string]string)
	}
	s.agentUpdate = update
}

// SetEdgeWOLRelay exposes a narrowly scoped, outbound-connected LAN relay.
// Agents still talk directly to Cloud; the relay is used only to send a magic
// packet to a sleeping PC from inside the club network.
func (s *Server) SetEdgeWOLRelay(relay http.Handler) {
	s.edgeWOLRelay = relay
}

// SetWakePCHandler exposes the already configured, tightly scoped LAN wake
// path to manager actions. It is deliberately separate from Adapter.Wake:
// Adapter.Wake waits for a reconnect in order to continue a paid start-session
// flow, while an explicit manager wake must return as soon as the magic packet
// is accepted by the relay.
func (s *Server) SetWakePCHandler(handler core.WakeHandler) {
	s.wakePC = handler
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	s.mobileRoutes(mux)
	mux.HandleFunc("POST /api/cpb/v1/stations", s.handleBootStation)
	mux.HandleFunc("POST /api/cpb/v1/guard", s.handleBootGuard)
	mux.HandleFunc("POST /api/cpb/v1/leases/{action}", s.handleBootLease)
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/node/status", s.handleNodeStatus)
	mux.HandleFunc("POST /api/node/sync", s.handleNodeSync)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("GET /api/auth/me", s.handleMe)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/qr/{token}", s.handleQR)
	mux.HandleFunc("POST /api/player-auth/start", s.handleStartPlayerAuth)
	mux.HandleFunc("POST /api/player-auth/miniapp", s.handleMiniAppPlayerAuth)
	mux.HandleFunc("GET /api/player-auth/{token}", s.handlePlayerAuthStatus)
	mux.HandleFunc("POST /api/player-balance/redeem", s.mobileMutation(s.handleRedeemPlayerBalance))
	mux.HandleFunc("GET /api/orders/{invoice_id}", s.handleOrder)
	mux.HandleFunc("POST /api/checkouts", s.mobileMutation(s.handleCreateCheckout))
	mux.HandleFunc("POST /api/payments/click/prepare", s.handleClickPrepare)
	mux.HandleFunc("POST /api/payments/click/complete", s.handleClickComplete)
	mux.HandleFunc("POST /api/payments/click/callback", s.handleClickCallback)
	mux.HandleFunc("GET /api/payments/payme/checkout/{invoice_id}", s.handlePaymeCheckoutPage)
	mux.HandleFunc("GET /api/payments/payme/sandbox/{invoice_id}", s.handlePaymeSandboxPage)
	mux.HandleFunc("POST /api/payments/payme/sandbox/{invoice_id}/pay", s.handlePaymeSandboxPay)
	mux.HandleFunc("POST /api/payments/payme/callback", s.handlePaymeCallback)
	mux.HandleFunc("POST /api/payments/sync/{invoice_id}", s.handlePaymentSync)
	mux.HandleFunc("POST /api/payments/mock/success/{invoice_id}", s.handleMockPaymentSuccess)
	mux.HandleFunc("POST /api/core/events", s.handleCoreEvent)
	mux.HandleFunc("GET /api/core/bootstrap", s.handleCoreBootstrap)
	mux.HandleFunc("POST /api/core/launcher/catalog", s.handleCoreLauncherCatalog)
	// Called only by an authenticated Agent when a player ends their own session from the kiosk UI.
	// It deliberately uses the same voucher/Telegram delivery flow as the admin endpoint below.
	mux.HandleFunc("POST /api/core/agent/session/end", s.handleAgentEndSession)
	if coreWS, ok := s.core.(http.Handler); ok {
		mux.Handle("GET /api/core/ws", coreWS)
	}
	if s.edgeWOLRelay != nil {
		mux.Handle("GET /api/edge/wol/ws", s.edgeWOLRelay)
	}
	mux.HandleFunc("GET /api/edge/snapshot", s.handleEdgeSnapshot)
	mux.HandleFunc("POST /api/edge/events", s.handleEdgeEvents)
	mux.HandleFunc("POST /api/edge/pc-commands", s.handleEdgePCCommandEnqueue)
	mux.HandleFunc("GET /api/edge/pc-commands", s.handleEdgePCCommandList)
	mux.HandleFunc("POST /api/edge/pc-commands/{command_id}/complete", s.handleEdgePCCommandComplete)
	mux.HandleFunc("POST /api/edge/agent-updates", s.handleEdgeAgentUpdate)
	mux.HandleFunc("GET /api/admin/catalog", s.handleAdminCatalog)
	mux.HandleFunc("GET /api/admin/pcs", s.handleAdminPCs)
	mux.HandleFunc("POST /api/admin/pcs/{pc_id}/wake", s.handleAdminPCWake)
	mux.HandleFunc("POST /api/admin/pcs/{pc_id}/status", s.handleAdminPCStatus)
	mux.HandleFunc("GET /api/admin/failover-status", s.handleAdminFailoverStatus)
	mux.HandleFunc("GET /api/admin/orders", s.handleAdminOrders)
	mux.HandleFunc("GET /api/admin/grants", s.handleAdminGrants)
	mux.HandleFunc("POST /api/admin/grants/{grant_id}/end", s.handleAdminEndGrant)
	mux.HandleFunc("POST /api/admin/grants/{grant_id}/reconcile-player-balance", s.handleAdminGrantBalanceReconcile)
	mux.HandleFunc("POST /api/admin/grants/{grant_id}/repair-player-balance", s.handleAdminGrantBalanceRepair)
	mux.HandleFunc("GET /api/admin/grants/{grant_id}/player-ledger", s.handleAdminGrantPlayerLedger)
	mux.HandleFunc("POST /api/admin/cash-sessions", s.handleCashSession)
	mux.HandleFunc("GET /api/owner/summary", s.handleOwnerSummary)
	mux.HandleFunc("POST /api/vouchers", s.handleCreateVoucher)
	mux.HandleFunc("POST /api/vouchers/check", s.handleCheckVoucher)
	mux.HandleFunc("POST /api/vouchers/redeem", s.handleRedeemVoucher)
	mux.HandleFunc("POST /api/telegram/webhook", s.handleTelegramWebhook)
	mux.HandleFunc("GET /api/backoffice/clubs", s.handleBackofficeClubs)
	mux.HandleFunc("POST /api/backoffice/clubs", s.handleBackofficeCreateClub)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}/controller-activations", s.handleCreateControllerActivation)
	// This endpoint intentionally has no normal user session: its input is a
	// short-lived, one-time enrollment secret created by a club owner.
	mux.HandleFunc("POST /api/controller/activate", s.handleControllerActivation)
	mux.HandleFunc("GET /api/backoffice/networks", s.handleBackofficeNetworks)
	mux.HandleFunc("POST /api/backoffice/networks", s.handleBackofficeCreateNetwork)
	mux.HandleFunc("POST /api/backoffice/networks/{network_id}", s.handleBackofficeUpdateNetwork)
	mux.HandleFunc("GET /api/backoffice/clubs/{club_id}/settings", s.handleBackofficeClubSettings)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}/agent-controller-routes", s.handleBackofficeSaveAgentControllerRoutes)
	mux.HandleFunc("GET /api/backoffice/clubs/{club_id}/launcher-apps", s.handleBackofficeLauncherApps)
	mux.HandleFunc("POST /api/backoffice/launcher-apps/{app_id}/category", s.handleBackofficeLauncherAppCategory)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}", s.handleBackofficeUpdateClub)
	mux.HandleFunc("DELETE /api/backoffice/clubs/{club_id}", s.handleBackofficeDeleteClub)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}/zones", s.handleBackofficeCreateZone)
	mux.HandleFunc("POST /api/backoffice/zones/{zone_id}", s.handleBackofficeUpdateZone)
	mux.HandleFunc("DELETE /api/backoffice/zones/{zone_id}", s.handleBackofficeDeleteZone)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}/tariffs", s.handleBackofficeCreateTariff)
	mux.HandleFunc("POST /api/backoffice/tariffs/{tariff_id}", s.handleBackofficeUpdateTariff)
	mux.HandleFunc("DELETE /api/backoffice/tariffs/{tariff_id}", s.handleBackofficeDeleteTariff)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}/pcs", s.handleBackofficeCreatePC)
	mux.HandleFunc("POST /api/backoffice/pcs/{pc_id}", s.handleBackofficeUpdatePC)
	mux.HandleFunc("POST /api/backoffice/pcs/{pc_id}/agent-enrollment", s.handleBackofficeAgentEnrollment)
	mux.HandleFunc("POST /api/backoffice/pcs/{pc_id}/qr/rotate", s.handleBackofficeRotatePCQR)
	mux.HandleFunc("DELETE /api/backoffice/pcs/{pc_id}", s.handleBackofficeDeletePC)
	mux.HandleFunc("POST /api/backoffice/clubs/{club_id}/users", s.handleBackofficeCreateUser)
	mux.HandleFunc("POST /api/backoffice/users/{user_id}/clubs/{club_id}", s.handleBackofficeUpdateUserRole)
	mux.HandleFunc("DELETE /api/backoffice/users/{user_id}/clubs/{club_id}", s.handleBackofficeDeleteUserRole)
	if strings.TrimSpace(s.cfg.WebDir) != "" {
		mux.Handle("/", s.localWebHandler())
	}
	return withCORS(mux)
}

// localWebHandler lets a Controller Node serve the exact same PWA locally.
// API routes are registered above it; all other routes fall back to index.html
// so /admin and a QR navigation keep working after a browser reload.
func (s *Server) localWebHandler() http.Handler {
	root := filepath.Clean(s.cfg.WebDir)
	index := filepath.Join(root, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relative := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		filePath := filepath.Join(root, relative)
		if relative == "" || (filePath != root && !strings.HasPrefix(filePath, root+string(os.PathSeparator))) {
			http.ServeFile(w, r, index)
			return
		}
		info, err := os.Stat(filePath)
		if err != nil || info.IsDir() {
			http.ServeFile(w, r, index)
			return
		}
		http.ServeFile(w, r, filePath)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.nodeStatusPayload())
}

func (s *Server) handleNodeStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.nodeStatusPayload())
}

// handleNodeSync lets a freshly installed Agent ask the primary Controller for
// an immediate cloud reconciliation before its bootstrap check. A Manager has
// a local cache too, but must never become an authority for PC presence.
func (s *Server) handleNodeSync(w http.ResponseWriter, r *http.Request) {
	if !s.edgeNodeMode() {
		writeError(w, http.StatusNotFound, "local synchronization is unavailable on this node")
		return
	}
	if !s.requireCore(w, r) {
		return
	}
	if err := s.syncEdgeOnce(r.Context()); err != nil {
		// The Agent installer asks for a best-effort reconciliation immediately
		// before its bootstrap request. A Controller that already holds the
		// requested club snapshot can still bootstrap the Agent safely when its
		// subsequent Cloud push/pull is temporarily unavailable. Do not turn a
		// recoverable Cloud outage into a failed local Agent installation. A
		// genuinely fresh Controller has no PC records and continues to return a
		// hard error below, so we never install an Agent against an empty cache.
		var hasLocalPC bool
		cacheErr := s.db.QueryRow(r.Context(), `
			SELECT EXISTS(
				SELECT 1 FROM pc_refs
				WHERE club_id = $1 AND status_cache <> 'deleted'
			)
		`, s.cfg.EdgeClubID).Scan(&hasLocalPC)
		if cacheErr == nil && hasLocalPC {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"success":       true,
				"sync_deferred": true,
				"warning":       "Cloud synchronization is temporarily unavailable; using the verified local club snapshot",
			})
			return
		}
		writeError(w, http.StatusBadGateway, "initial cloud synchronization failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) nodeStatusPayload() map[string]any {
	mode := strings.ToLower(strings.TrimSpace(s.cfg.NodeMode))
	if mode == "" {
		mode = "cloud"
	}
	nodeID := ""
	clubID := ""
	if s.localNodeMode() {
		nodeID = s.edgeNodeID()
		clubID = strings.TrimSpace(s.cfg.EdgeClubID)
	}
	syncEnabled := s.localNodeMode() && strings.TrimSpace(s.cfg.CloudBaseURL) != "" && strings.TrimSpace(s.cfg.EdgeClubID) != ""
	activeSessionCount := 0
	if s.localNodeMode() {
		// Expose only a readiness bit/count, never a player or PC identity. The
		// local Windows updater uses it to defer package replacement until every
		// root session has finished.
		_ = s.db.QueryRow(context.Background(), `SELECT COUNT(*) FROM game_access_grants WHERE status='accepted' AND parent_grant_id IS NULL`).Scan(&activeSessionCount)
	}
	s.agentUpdateMu.Lock()
	lastAgentUpdate := s.agentUpdateLast
	s.agentUpdateMu.Unlock()
	return map[string]any{
		"ok":                              true,
		"service":                         "clubpay-api",
		"node_mode":                       mode,
		"node_id":                         nodeID,
		"club_id":                         clubID,
		"local_authority":                 s.localNodeMode(),
		"sync_enabled":                    syncEnabled,
		"cloud_base_url_configured":       strings.TrimSpace(s.cfg.CloudBaseURL) != "",
		"manager_online_payments_enabled": s.cfg.ManagerOnlinePayments,
		"online_payments_enabled":         !s.onlinePaymentsDisabledForNode(),
		"split_payments_enabled":          s.cfg.SplitPaymentsEnabled,
		// Expose configuration readiness, never credential values. This lets
		// deployment monitoring distinguish a missing secret from a provider
		// delivery failure without leaking SMS credentials.
		"sms_configured":       strings.TrimSpace(s.cfg.SMSUsername) != "" && strings.TrimSpace(s.cfg.SMSSecretKey) != "" && s.cfg.SMSService > 0,
		"capabilities":         s.nodeCapabilities(),
		"last_agent_update":    lastAgentUpdate,
		"active_session_count": activeSessionCount,
	}
}

func (s *Server) nodeCapabilities() []string {
	if s.managerNodeMode() {
		capabilities := []string{"manager_panel", "cash_sessions", "vouchers", "core_commands", "local_database", "cloud_sync"}
		if s.cfg.ManagerOnlinePayments {
			capabilities = append(capabilities, "online_checkout")
		}
		return capabilities
	}
	if s.edgeNodeMode() {
		return []string{"qr_checkout", "manager_panel", "cash_sessions", "vouchers", "core_commands", "local_database", "provider_callbacks", "cloud_sync"}
	}
	return []string{"qr_checkout", "manager_panel", "owner_dashboard", "settings", "provider_callbacks", "edge_snapshot_server"}
}

func (s *Server) localNodeMode() bool {
	return s.edgeNodeMode() || s.managerNodeMode()
}

func (s *Server) edgeNodeMode() bool {
	return strings.EqualFold(s.cfg.NodeMode, "edge")
}

func (s *Server) managerNodeMode() bool {
	return strings.EqualFold(s.cfg.NodeMode, "manager")
}

func (s *Server) cloudNodeMode() bool {
	return strings.EqualFold(s.cfg.NodeMode, "cloud")
}

func (s *Server) onlinePaymentsDisabledForNode() bool {
	return s.managerNodeMode() && !s.cfg.ManagerOnlinePayments
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Login = strings.TrimSpace(req.Login)
	if req.Login == "" || req.Password == "" {
		writeError(w, http.StatusBadRequest, "Введите логин и пароль")
		return
	}

	var auth authContext
	var storedHash *string
	err := s.db.QueryRow(r.Context(), `
		SELECT id, name, COALESCE(email, ''), COALESCE(phone, ''), COALESCE(global_role, ''), password_hash
		FROM users
		WHERE status = 'active'
		  AND (
			lower(COALESCE(email, '')) = lower($1)
			OR COALESCE(phone, '') = $1
		  )
		LIMIT 1
	`, req.Login).Scan(&auth.UserID, &auth.Name, &auth.Email, &auth.Phone, &auth.GlobalRole, &storedHash)
	if errors.Is(err, pgx.ErrNoRows) || storedHash == nil || *storedHash != hashPassword(req.Password) ||
		(strings.EqualFold(s.cfg.AppEnv, "production") && authsecurity.IsPublicDemoHash(*storedHash)) {
		writeError(w, http.StatusUnauthorized, "Неверный логин или пароль")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	token := randomHex(32)
	expiresAt := time.Now().Add(30 * 24 * time.Hour)
	_, err = s.db.Exec(r.Context(), `
		INSERT INTO auth_sessions (user_id, token_hash, expires_at)
		VALUES ($1, $2, $3)
	`, auth.UserID, hashToken(token), expiresAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	payload, err := s.authPayload(r.Context(), auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	payload["token"] = token
	payload["expires_at"] = expiresAt
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	payload, err := s.authPayload(r.Context(), auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r.Header.Get("Authorization"))
	if token != "" {
		_, _ = s.db.Exec(r.Context(), `DELETE FROM auth_sessions WHERE token_hash = $1`, hashToken(token))
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeClubs(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubs, err := s.clubsForAuth(r.Context(), auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clubs": clubs})
}

func (s *Server) handleBackofficeNetworks(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	networks, err := s.networksForAuth(r.Context(), auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"networks": networks})
}

func (s *Server) handleBackofficeCreateNetwork(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !auth.IsSuperAdmin() {
		writeError(w, http.StatusForbidden, "super_admin role required")
		return
	}
	var req networkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "network name is required")
		return
	}
	var id string
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO club_networks (name, slug, status)
		VALUES ($1, $2, COALESCE(NULLIF($3, ''), 'active'))
		RETURNING id
	`, req.Name, slugify(req.Name), req.Status).Scan(&id)
	if err != nil {
		if writeConflictIfUnique(w, err, "network name or slug already exists") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *Server) handleBackofficeUpdateNetwork(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !auth.IsSuperAdmin() {
		writeError(w, http.StatusForbidden, "super_admin role required")
		return
	}
	var req networkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "network name is required")
		return
	}
	result, err := s.db.Exec(r.Context(), `
		UPDATE club_networks
		SET name = $2, slug = $3, status = COALESCE(NULLIF($4, ''), 'active'), updated_at = now()
		WHERE id = $1
	`, r.PathValue("network_id"), req.Name, slugify(req.Name), req.Status)
	if err != nil {
		if writeConflictIfUnique(w, err, "network name or slug already exists") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "network not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeCreateClub(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !auth.IsSuperAdmin() {
		writeError(w, http.StatusForbidden, "super_admin role required")
		return
	}
	var req clubSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "club name is required")
		return
	}
	if err := s.ensureActiveNetwork(r.Context(), req.NetworkID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	slug := slugify(req.Name)
	var id string
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO clubs (
			network_id, name, slug, legal_name, tin, address, timezone, status,
			click_merchant_id, click_service_id, click_merchant_user_id, click_secret_key,
			click_club_cntrg_id, click_platform_cntrg_id,
			payme_merchant_id, payme_secret_key, payme_club_receiver_id, payme_platform_receiver_id,
			platform_fee_bps, ofd_mxik, ofd_package_code, ofd_service_name, ofd_unit_code, ofd_vat_percent
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, COALESCE(NULLIF($8, ''), 'active'), $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24)
		RETURNING id
	`, req.NetworkID, req.Name, slug, req.LegalName, req.TIN, req.Address, defaultString(req.Timezone, "Asia/Tashkent"),
		req.Status, req.ClickMerchantID, req.ClickServiceID, req.ClickMerchantUserID, req.ClickSecretKey, req.ClickClubCntrgID, req.ClickPlatformCntrgID,
		req.PaymeMerchantID, req.PaymeSecretKey, req.PaymeClubReceiverID, req.PaymePlatformReceiverID,
		req.PlatformFeeBPS, req.OFDMXIK, req.OFDPackageCode, req.OFDServiceName, req.OFDUnitCode, req.OFDVATPercent).Scan(&id)
	if err != nil {
		if writeConflictIfUnique(w, err, "club name or slug already exists") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *Server) handleCreateControllerActivation(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := strings.TrimSpace(r.PathValue("club_id"))
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req controllerActivationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	nodeMode := strings.ToLower(strings.TrimSpace(req.NodeMode))
	if nodeMode == "" {
		nodeMode = "edge"
	}
	if nodeMode != "edge" && nodeMode != "manager" {
		writeError(w, http.StatusBadRequest, "node_mode must be edge or manager")
		return
	}
	code := "CP-" + strings.ToUpper(randomHex(3)) + "-" + strings.ToUpper(randomHex(3)) + "-" + strings.ToUpper(randomHex(3))
	expiresAt := time.Now().UTC().Add(30 * time.Minute)
	var createdBy any
	if strings.TrimSpace(auth.UserID) != "" {
		createdBy = auth.UserID
	}
	_, err := s.db.Exec(r.Context(), `
		INSERT INTO controller_activation_codes (club_id, code_hash, node_mode, expires_at, created_by)
		VALUES ($1, $2, $3, $4, $5)
	`, clubID, hashToken(code), nodeMode, expiresAt, createdBy)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"activation_code": code,
		"node_mode":       nodeMode,
		"expires_at":      expiresAt.Format(time.RFC3339),
	})
}

func (s *Server) handleControllerActivation(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(s.cfg.NodeMode, "cloud") {
		writeError(w, http.StatusNotFound, "controller enrollment is available only on ClubPay cloud")
		return
	}
	var req controllerEnrollmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	// Activation codes are shown in uppercase, but accepting their case
	// independently prevents a keyboard layout or Caps Lock state from making
	// a one-time enrollment impossible.
	code := strings.ToUpper(strings.TrimSpace(req.Code))
	nodeID := sanitizeNodeID(req.NodeID)
	if code == "" || nodeID == "" {
		writeError(w, http.StatusBadRequest, "code and node_id are required")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(r.Context())
	var clubID, nodeMode string
	err = tx.QueryRow(r.Context(), `
		SELECT club_id::text, node_mode
		FROM controller_activation_codes g
		WHERE code_hash = $1 AND consumed_at IS NULL AND expires_at > now()
		FOR UPDATE OF g
	`, hashToken(code)).Scan(&clubID, &nodeMode)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusUnauthorized, "activation code is invalid or expired")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	syncToken := "edge_" + randomHex(32)
	_, err = tx.Exec(r.Context(), `
		INSERT INTO controller_nodes (club_id, node_id, node_name, node_mode, sync_token_hash)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (node_id) DO UPDATE
		SET club_id = EXCLUDED.club_id, node_name = EXCLUDED.node_name, node_mode = EXCLUDED.node_mode,
			sync_token_hash = EXCLUDED.sync_token_hash, status = 'active', last_activated_at = now()
	`, clubID, nodeID, strings.TrimSpace(req.NodeName), nodeMode, hashToken(syncToken))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, err = tx.Exec(r.Context(), `
		UPDATE controller_activation_codes
		SET consumed_at = now(), consumed_node_id = $2
		WHERE code_hash = $1
	`, hashToken(code), nodeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"node_mode":         nodeMode,
		"club_id":           clubID,
		"node_id":           nodeID,
		"sync_token":        syncToken,
		"cloud_base_url":    s.cfg.PublicBaseURL,
		"frontend_base_url": s.cfg.FrontendBaseURL,
		"core_token":        s.cfg.CoreToken,
	})
}

func (s *Server) handleBackofficeClubSettings(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := r.PathValue("club_id")
	actorRole, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager")
	if !ok {
		return
	}
	payload, err := s.clubSettings(r.Context(), clubID, actorRole == "super_admin")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleBackofficeUpdateClub(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := r.PathValue("club_id")
	actorRole, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager")
	if !ok {
		return
	}
	var req clubSettingsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "club name is required")
		return
	}
	var err error
	if actorRole == "super_admin" {
		networkID := strings.TrimSpace(req.NetworkID)
		if networkID == "" {
			err = s.db.QueryRow(r.Context(), `SELECT COALESCE(network_id::text, '') FROM clubs WHERE id = $1`, clubID).Scan(&networkID)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if err := s.ensureActiveNetwork(r.Context(), networkID); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		_, err = s.db.Exec(r.Context(), `
			UPDATE clubs
			SET network_id = $2,
			    name = $3,
			    slug = $4,
			    legal_name = $5,
			    tin = $6,
			    address = $7,
			    timezone = $8,
			    status = $9,
			    click_merchant_id = $10,
			    click_service_id = $11,
			    click_merchant_user_id = $12,
			    click_secret_key = $13,
			    click_club_cntrg_id = $14,
			    click_platform_cntrg_id = $15,
			    payme_merchant_id = $16,
			    payme_secret_key = $17,
			    payme_club_receiver_id = $18,
			    payme_platform_receiver_id = $19,
			    platform_fee_bps = $20,
			    ofd_mxik = $21,
			    ofd_package_code = $22,
			    ofd_service_name = $23,
			    ofd_unit_code = $24,
			    ofd_vat_percent = $25
			WHERE id = $1
		`, clubID, networkID, strings.TrimSpace(req.Name), slugify(req.Name), req.LegalName, req.TIN,
			req.Address, defaultString(req.Timezone, "Asia/Tashkent"), defaultString(req.Status, "active"),
			req.ClickMerchantID, req.ClickServiceID, req.ClickMerchantUserID, req.ClickSecretKey, req.ClickClubCntrgID, req.ClickPlatformCntrgID,
			req.PaymeMerchantID, req.PaymeSecretKey, req.PaymeClubReceiverID, req.PaymePlatformReceiverID,
			req.PlatformFeeBPS, req.OFDMXIK, req.OFDPackageCode, req.OFDServiceName, req.OFDUnitCode, req.OFDVATPercent)
	} else {
		_, err = s.db.Exec(r.Context(), `
			UPDATE clubs
			SET name = $2,
			    slug = $3,
			    legal_name = $4,
			    tin = $5,
			    address = $6,
			    timezone = $7
			WHERE id = $1
		`, clubID, strings.TrimSpace(req.Name), slugify(req.Name), req.LegalName, req.TIN,
			req.Address, defaultString(req.Timezone, "Asia/Tashkent"))
	}
	if err != nil {
		if writeConflictIfUnique(w, err, "club name or slug already exists") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A manager/owner may set the map point through the same club form. Keep an
	// existing point when an older client does not send coordinates.
	if req.Latitude != nil || req.Longitude != nil {
		if req.Latitude == nil || req.Longitude == nil || *req.Latitude < -90 || *req.Latitude > 90 || *req.Longitude < -180 || *req.Longitude > 180 {
			writeError(w, http.StatusBadRequest, "both valid latitude and longitude are required")
			return
		}
		if _, err = s.db.Exec(r.Context(), `UPDATE clubs SET latitude=$2,longitude=$3 WHERE id=$1`, clubID, *req.Latitude, *req.Longitude); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeDeleteClub(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !auth.IsSuperAdmin() {
		writeError(w, http.StatusForbidden, "super_admin role required")
		return
	}
	clubID := r.PathValue("club_id")
	if err := s.ensureNoAcceptedGrants(r.Context(), `
		SELECT EXISTS(SELECT 1 FROM game_access_grants WHERE club_id = $1 AND status = 'accepted')
	`, clubID, "club has active sessions"); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(r.Context())
	result, err := tx.Exec(r.Context(), `UPDATE clubs SET status = 'deleted' WHERE id = $1 AND status <> 'deleted'`, clubID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "club not found")
		return
	}
	_, _ = tx.Exec(r.Context(), `UPDATE user_club_roles SET status = 'deleted', updated_at = now() WHERE club_id = $1`, clubID)
	_, _ = tx.Exec(r.Context(), `UPDATE zones SET status = 'deleted' WHERE club_id = $1`, clubID)
	_, _ = tx.Exec(r.Context(), `UPDATE tariff_blocks SET status = 'deleted' WHERE club_id = $1`, clubID)
	_, _ = tx.Exec(r.Context(), `UPDATE pc_refs SET status_cache = 'deleted' WHERE club_id = $1`, clubID)
	_, _ = tx.Exec(r.Context(), `UPDATE qr_codes SET status = 'inactive' WHERE club_id = $1`, clubID)
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeCreateZone(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := r.PathValue("club_id")
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req zoneRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "zone name is required")
		return
	}
	hourlyPriceTiyin := priceTiyinFromUZS(req.HourlyPriceTiyin, req.HourlyPriceUZS)
	if hourlyPriceTiyin <= 0 {
		writeError(w, http.StatusBadRequest, "hourly price is required")
		return
	}
	sortOrder := req.SortOrder
	if sortOrder <= 0 {
		_ = s.db.QueryRow(r.Context(), `
			SELECT COALESCE(MAX(sort_order), 0) + 10
			FROM zones
			WHERE club_id = $1 AND status <> 'deleted'
		`, clubID).Scan(&sortOrder)
	}
	var id string
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO zones (club_id, name, hourly_price_tiyin, sort_order, status)
		VALUES ($1, $2, $3, $4, COALESCE(NULLIF($5, ''), 'active'))
		RETURNING id
	`, clubID, strings.TrimSpace(req.Name), hourlyPriceTiyin, sortOrder, req.Status).Scan(&id)
	if err != nil {
		if writeConflictIfUnique(w, err, "zone with this name already exists") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *Server) handleBackofficeUpdateZone(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	zoneID := r.PathValue("zone_id")
	clubID, err := s.clubIDForEntity(r.Context(), "zones", zoneID)
	if err != nil {
		writeError(w, http.StatusNotFound, "zone not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req zoneRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "zone name is required")
		return
	}
	hourlyPriceTiyin := priceTiyinFromUZS(req.HourlyPriceTiyin, req.HourlyPriceUZS)
	if hourlyPriceTiyin <= 0 {
		writeError(w, http.StatusBadRequest, "hourly price is required")
		return
	}
	_, err = s.db.Exec(r.Context(), `
		UPDATE zones
		SET name = $2,
		    hourly_price_tiyin = $3,
		    sort_order = CASE WHEN $4 > 0 THEN $4 ELSE sort_order END,
		    status = $5
		WHERE id = $1
	`, zoneID, strings.TrimSpace(req.Name), hourlyPriceTiyin, req.SortOrder, defaultString(req.Status, "active"))
	if err != nil {
		if writeConflictIfUnique(w, err, "zone with this name already exists") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeDeleteZone(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	zoneID := r.PathValue("zone_id")
	clubID, err := s.clubIDForEntity(r.Context(), "zones", zoneID)
	if err != nil {
		writeError(w, http.StatusNotFound, "zone not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	if err := s.ensureNoAcceptedGrants(r.Context(), `
		SELECT EXISTS(
			SELECT 1 FROM game_access_grants g
			JOIN pc_refs p ON p.id = g.pc_ref_id
			WHERE p.zone_id = $1 AND g.status = 'accepted'
		)
	`, zoneID, "zone has active sessions"); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(r.Context())
	result, err := tx.Exec(r.Context(), `UPDATE zones SET status = 'deleted' WHERE id = $1`, zoneID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "zone not found")
		return
	}
	_, _ = tx.Exec(r.Context(), `UPDATE tariff_blocks SET status = 'deleted' WHERE zone_id = $1`, zoneID)
	_, _ = tx.Exec(r.Context(), `UPDATE pc_refs SET status_cache = 'deleted' WHERE zone_id = $1`, zoneID)
	_, _ = tx.Exec(r.Context(), `
		UPDATE qr_codes SET status = 'inactive'
		WHERE pc_ref_id IN (SELECT id FROM pc_refs WHERE zone_id = $1)
	`, zoneID)
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeCreateTariff(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := r.PathValue("club_id")
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req tariffRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	priceTiyin := req.PriceTiyin
	if priceTiyin == 0 && req.PriceUZS > 0 {
		priceTiyin = req.PriceUZS * 100
	}
	if strings.TrimSpace(req.Name) == "" || req.ZoneID == "" || req.DurationMinutes <= 0 || priceTiyin <= 0 {
		writeError(w, http.StatusBadRequest, "name, zone_id, duration_minutes and price are required")
		return
	}
	if !s.zoneBelongsToClub(r.Context(), req.ZoneID, clubID) {
		writeError(w, http.StatusBadRequest, "zone does not belong to club")
		return
	}
	sortOrder := req.SortOrder
	if sortOrder <= 0 {
		_ = s.db.QueryRow(r.Context(), `
			SELECT COALESCE(MAX(sort_order), 0) + 10
			FROM tariff_blocks
			WHERE club_id = $1 AND zone_id = $2 AND status <> 'deleted'
		`, clubID, req.ZoneID).Scan(&sortOrder)
	}
	var id string
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO tariff_blocks (club_id, zone_id, name, duration_minutes, price_tiyin, sort_order, status)
		VALUES ($1, $2, $3, $4, $5, $6, COALESCE(NULLIF($7, ''), 'active'))
		RETURNING id
	`, clubID, req.ZoneID, strings.TrimSpace(req.Name), req.DurationMinutes, priceTiyin, sortOrder, req.Status).Scan(&id)
	if err != nil {
		if writeConflictIfUnique(w, err, "tariff with this duration already exists in selected zone") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id})
}

func (s *Server) handleBackofficeUpdateTariff(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	tariffID := r.PathValue("tariff_id")
	clubID, err := s.clubIDForEntity(r.Context(), "tariff_blocks", tariffID)
	if err != nil {
		writeError(w, http.StatusNotFound, "tariff not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req tariffRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	priceTiyin := req.PriceTiyin
	if priceTiyin == 0 && req.PriceUZS > 0 {
		priceTiyin = req.PriceUZS * 100
	}
	if strings.TrimSpace(req.Name) == "" || req.ZoneID == "" || req.DurationMinutes <= 0 || priceTiyin <= 0 {
		writeError(w, http.StatusBadRequest, "name, zone_id, duration_minutes and price are required")
		return
	}
	if !s.zoneBelongsToClub(r.Context(), req.ZoneID, clubID) {
		writeError(w, http.StatusBadRequest, "zone does not belong to club")
		return
	}
	_, err = s.db.Exec(r.Context(), `
		UPDATE tariff_blocks
		SET zone_id = $2,
		    name = $3,
		    duration_minutes = $4,
		    price_tiyin = $5,
		    sort_order = CASE WHEN $6 > 0 THEN $6 ELSE sort_order END,
		    status = $7
		WHERE id = $1
	`, tariffID, req.ZoneID, strings.TrimSpace(req.Name), req.DurationMinutes, priceTiyin, req.SortOrder, defaultString(req.Status, "active"))
	if err != nil {
		if writeConflictIfUnique(w, err, "tariff with this duration already exists in selected zone") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeDeleteTariff(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	tariffID := r.PathValue("tariff_id")
	clubID, err := s.clubIDForEntity(r.Context(), "tariff_blocks", tariffID)
	if err != nil {
		writeError(w, http.StatusNotFound, "tariff not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	result, err := s.db.Exec(r.Context(), `UPDATE tariff_blocks SET status = 'deleted' WHERE id = $1`, tariffID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "tariff not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeCreatePC(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := r.PathValue("club_id")
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req pcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ZoneID == "" || req.Number <= 0 {
		writeError(w, http.StatusBadRequest, "zone_id and number are required")
		return
	}
	if !s.zoneBelongsToClub(r.Context(), req.ZoneID, clubID) {
		writeError(w, http.StatusBadRequest, "zone does not belong to club")
		return
	}
	label := defaultString(req.Label, fmt.Sprintf("PC #%02d", req.Number))
	macAddress, err := normalizeMACAddress(req.MACAddress)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	externalPCID := strings.TrimSpace(req.ExternalPCID)
	if externalPCID == "" {
		externalPCID = s.uniqueExternalPCID(r.Context(), clubID, label, "")
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() {
		_ = tx.Rollback(r.Context())
	}()
	var id string
	err = tx.QueryRow(r.Context(), `
		INSERT INTO pc_refs (club_id, zone_id, external_pc_id, number, label, mac_address, status_cache)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), COALESCE(NULLIF($7, ''), 'available'))
		RETURNING id
	`, clubID, req.ZoneID, externalPCID, req.Number, label, macAddress, req.Status).Scan(&id)
	if err != nil {
		if writeConflictIfUnique(w, err, "pc number or Core external_pc_id already exists in this club") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	token, err := insertStaticQRCode(r.Context(), tx, clubID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "qr_token": token, "qr_url": s.staticPCQRCodeURL(token)})
}

func (s *Server) handleBackofficeUpdatePC(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	pcID := r.PathValue("pc_id")
	clubID, err := s.clubIDForEntity(r.Context(), "pc_refs", pcID)
	if err != nil {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	var req pcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ZoneID == "" || req.Number <= 0 {
		writeError(w, http.StatusBadRequest, "zone_id and number are required")
		return
	}
	if !s.zoneBelongsToClub(r.Context(), req.ZoneID, clubID) {
		writeError(w, http.StatusBadRequest, "zone does not belong to club")
		return
	}
	label := defaultString(req.Label, fmt.Sprintf("PC #%02d", req.Number))
	macAddress, err := normalizeMACAddress(req.MACAddress)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	externalPCID := strings.TrimSpace(req.ExternalPCID)
	if externalPCID == "" {
		externalPCID = s.uniqueExternalPCID(r.Context(), clubID, label, pcID)
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() {
		_ = tx.Rollback(r.Context())
	}()
	_, err = tx.Exec(r.Context(), `
		UPDATE pc_refs
		SET zone_id = $2, external_pc_id = $3, number = $4, label = $5, mac_address = NULLIF($6, ''), status_cache = $7
		WHERE id = $1
	`, pcID, req.ZoneID, externalPCID, req.Number, label, macAddress, defaultString(req.Status, "available"))
	if err != nil {
		if writeConflictIfUnique(w, err, "pc number or Core external_pc_id already exists in this club") {
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleBackofficeAgentEnrollment returns the private per-PC configuration
// consumed by the Windows Agent package. It is intentionally available only
// to a club owner: the file contains the Controller's Agent credential and
// must be treated like a deployment secret, not a player-facing download.
func (s *Server) handleBackofficeAgentEnrollment(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	pcID := r.PathValue("pc_id")
	clubID, err := s.clubIDForEntity(r.Context(), "pc_refs", pcID)
	if err != nil {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner"); !ok {
		return
	}
	if strings.TrimSpace(s.cfg.CoreToken) == "" {
		writeError(w, http.StatusServiceUnavailable, "Controller core token is not configured")
		return
	}

	var req agentEnrollmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	// A fresh browser can request an installer without knowing the LAN pair.
	// Explicit addresses remain supported for older deployment clients.
	if strings.TrimSpace(req.ControllerURL) == "" && strings.TrimSpace(req.FallbackControllerURL) == "" {
		req, err = s.agentControllerRoutes(r.Context(), clubID)
		if err != nil {
			writeAgentRoutesReadError(w, err)
			return
		}
	}
	routes, err := normalizeAgentControllerRoutes(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	controllerURL, fallbackControllerURL := routes.ControllerURL, routes.FallbackControllerURL

	var externalPCID string
	err = s.db.QueryRow(r.Context(), `
		UPDATE pc_refs
		SET agent_primary_controller_url = $3,
		    agent_fallback_controller_url = NULLIF($4, '')
		WHERE id = $1 AND club_id = $2 AND status_cache <> 'deleted'
		RETURNING external_pc_id
	`, pcID, clubID, controllerURL, fallbackControllerURL).Scan(&externalPCID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"filename": "clubpay-agent-enrollment.json",
		"enrollment": map[string]any{
			"external_pc_id":          externalPCID,
			"controller_url":          controllerURL,
			"fallback_controller_url": fallbackControllerURL,
			"core_token":              s.cfg.CoreToken,
		},
	})
}

func normalizeAgentControllerURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("controller_url is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.ParseRequestURI(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
		return "", fmt.Errorf("controller_url must be an http or https address")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("controller_url must not contain a path, query, or fragment")
	}
	parsed.Path = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

// handleBackofficeRotatePCQR invalidates the old physical QR and issues a new,
// opaque URL. QR tokens are deliberately server-generated: a label or external
// PC id must never become a public payment URL.
func (s *Server) handleBackofficeRotatePCQR(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	pcID := r.PathValue("pc_id")
	clubID, err := s.clubIDForEntity(r.Context(), "pc_refs", pcID)
	if err != nil {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	if _, err := tx.Exec(r.Context(), `
		UPDATE qr_codes
		SET status = 'inactive'
		WHERE pc_ref_id = $1 AND type = 'static_pc' AND status = 'active'
	`, pcID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	token, err := insertStaticQRCode(r.Context(), tx, clubID, pcID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"qr_token": token, "qr_url": s.staticPCQRCodeURL(token)})
}

func (s *Server) handleBackofficeDeletePC(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	pcID := r.PathValue("pc_id")
	clubID, err := s.clubIDForEntity(r.Context(), "pc_refs", pcID)
	if err != nil {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager"); !ok {
		return
	}
	if err := s.ensureNoAcceptedGrants(r.Context(), `
		SELECT EXISTS(SELECT 1 FROM game_access_grants WHERE pc_ref_id = $1 AND status = 'accepted')
	`, pcID, "pc has an active session"); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(r.Context())
	result, err := tx.Exec(r.Context(), `UPDATE pc_refs SET status_cache = 'deleted' WHERE id = $1`, pcID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	_, _ = tx.Exec(r.Context(), `UPDATE qr_codes SET status = 'inactive' WHERE pc_ref_id = $1`, pcID)
	if err := tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeCreateUser(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID := r.PathValue("club_id")
	actorRole, ok := s.requireClubRole(w, r, auth, clubID, "owner")
	if !ok {
		return
	}
	var req userRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Email = strings.TrimSpace(req.Email)
	req.Phone = strings.TrimSpace(req.Phone)
	req.Role = defaultString(req.Role, "admin")
	if req.Name == "" || (req.Email == "" && req.Phone == "") {
		writeError(w, http.StatusBadRequest, "name and email or phone are required")
		return
	}
	if !canAssignClubRole(actorRole, req.Role) {
		writeError(w, http.StatusForbidden, "role is not allowed")
		return
	}
	passwordHash := ""
	if req.Password != "" {
		passwordHash = hashPassword(req.Password)
	}
	var userID string
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO users (name, email, phone, role, password_hash, status)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4, NULLIF($5, ''), COALESCE(NULLIF($6, ''), 'active'))
		ON CONFLICT DO NOTHING
		RETURNING id
	`, req.Name, req.Email, req.Phone, req.Role, passwordHash, req.Status).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.db.QueryRow(r.Context(), `
			SELECT id FROM users
			WHERE lower(COALESCE(email, '')) = lower($1) OR COALESCE(phone, '') = $2
			LIMIT 1
		`, req.Email, req.Phone).Scan(&userID)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if passwordHash != "" {
		_, _ = s.db.Exec(r.Context(), `UPDATE users SET name = $2, password_hash = $3, updated_at = now() WHERE id = $1`, userID, req.Name, passwordHash)
	}
	if req.Role == "owner" {
		err = s.upsertNetworkOwner(r.Context(), userID, clubID, req.Status)
	} else {
		err = s.upsertClubRole(r.Context(), userID, clubID, req.Role, req.Status)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user_id": userID})
}

func (s *Server) handleBackofficeUpdateUserRole(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	userID := r.PathValue("user_id")
	clubID := r.PathValue("club_id")
	actorRole, ok := s.requireClubRole(w, r, auth, clubID, "owner")
	if !ok {
		return
	}
	var req userRoleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Role = defaultString(req.Role, "admin")
	if !canAssignClubRole(actorRole, req.Role) {
		writeError(w, http.StatusForbidden, "role is not allowed")
		return
	}
	if actorRole != "super_admin" {
		var currentRole string
		err := s.db.QueryRow(r.Context(), `
			SELECT role FROM user_club_roles
			WHERE user_id = $1 AND club_id = $2 AND status <> 'deleted'
		`, userID, clubID).Scan(&currentRole)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "user access not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if currentRole != "admin" {
			writeError(w, http.StatusForbidden, "only admin access can be changed")
			return
		}
	}
	if req.Name != "" || req.Email != "" || req.Phone != "" || req.Password != "" {
		passwordSQL := ""
		args := []any{userID, strings.TrimSpace(req.Name), strings.TrimSpace(req.Email), strings.TrimSpace(req.Phone)}
		if req.Password != "" {
			passwordSQL = ", password_hash = $5"
			args = append(args, hashPassword(req.Password))
		}
		_, _ = s.db.Exec(r.Context(), `
			UPDATE users
			SET name = COALESCE(NULLIF($2, ''), name),
			    email = COALESCE(NULLIF($3, ''), email),
			    phone = COALESCE(NULLIF($4, ''), phone),
			    updated_at = now()`+passwordSQL+`
			WHERE id = $1
		`, args...)
	}
	var err error
	if req.Role == "owner" {
		err = s.upsertNetworkOwner(r.Context(), userID, clubID, req.Status)
		if err == nil {
			_, err = s.db.Exec(r.Context(), `
				UPDATE user_club_roles SET status = 'deleted', updated_at = now()
				WHERE user_id = $1 AND club_id = $2
			`, userID, clubID)
		}
	} else {
		if err = s.deactivateNetworkOwner(r.Context(), userID, clubID); err == nil {
			err = s.upsertClubRole(r.Context(), userID, clubID, req.Role, req.Status)
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBackofficeDeleteUserRole(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	userID := r.PathValue("user_id")
	clubID := r.PathValue("club_id")
	actorRole, ok := s.requireClubRole(w, r, auth, clubID, "owner")
	if !ok {
		return
	}
	if actorRole != "super_admin" {
		var currentRole string
		err := s.db.QueryRow(r.Context(), `
			SELECT role FROM user_club_roles
			WHERE user_id = $1 AND club_id = $2 AND status <> 'deleted'
		`, userID, clubID).Scan(&currentRole)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "user access not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if currentRole != "admin" {
			writeError(w, http.StatusForbidden, "only admin access can be deleted")
			return
		}
	}
	networkOwner, err := s.hasNetworkOwner(r.Context(), userID, clubID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var result pgconn.CommandTag
	if networkOwner {
		result, err = s.db.Exec(r.Context(), `
			UPDATE user_network_roles
			SET status = 'deleted', updated_at = now()
			WHERE user_id = $1
			  AND network_id = (SELECT network_id FROM clubs WHERE id = $2)
		`, userID, clubID)
	} else {
		result, err = s.db.Exec(r.Context(), `
			UPDATE user_club_roles SET status = 'deleted', updated_at = now()
			WHERE user_id = $1 AND club_id = $2
		`, userID, clubID)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "user access not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" {
		writeError(w, http.StatusBadRequest, "missing QR token")
		return
	}

	ctx := r.Context()
	if err := s.expireElapsedGrants(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var pc qrPC
	var qrType, zoneStatus string
	err := s.db.QueryRow(ctx, `
		SELECT q.type, COALESCE(q.session_grant_id::text, ''), q.expires_at,
		       c.id, c.name, p.id, p.external_pc_id, p.number, p.label, p.status_cache, z.id, z.name, z.hourly_price_tiyin, z.status,
			       COALESCE(c.click_merchant_id, ''), COALESCE(c.click_service_id, ''), COALESCE(c.click_merchant_user_id, ''), COALESCE(c.click_secret_key, ''),
			       COALESCE(c.payme_merchant_id, ''), COALESCE(c.payme_secret_key, '')
			FROM qr_codes q
		JOIN pc_refs p ON p.id = q.pc_ref_id
		JOIN clubs c ON c.id = q.club_id
		JOIN zones z ON z.id = p.zone_id
			WHERE q.public_token = $1 AND q.status = 'active' AND q.type IN ('static_pc', 'session_extend')
			  AND c.status = 'active' AND z.status <> 'deleted' AND p.status_cache <> 'deleted'
			  AND (q.type <> 'session_extend' OR (
			    q.session_grant_id IS NOT NULL AND q.expires_at > now() AND EXISTS (
			      SELECT 1 FROM game_access_grants g
			      WHERE g.id = q.session_grant_id AND g.pc_ref_id = p.id AND g.status = 'accepted'
			        AND COALESCE(g.grace_ends_at, g.planned_ends_at, g.accepted_at + make_interval(secs => g.duration_seconds), g.accepted_at + make_interval(mins => g.duration_minutes)) > now()
			    )
			  ))
		`, token).Scan(
		&qrType, &pc.SessionGrantID, &pc.SessionQRExpiresAt,
		&pc.ClubID, &pc.ClubName, &pc.PCID, &pc.ExternalPCID, &pc.Number, &pc.Label, &pc.Status, &pc.ZoneID, &pc.ZoneName, &pc.HourlyPriceTiyin,
		&zoneStatus, &pc.ClickMerchantID, &pc.ClickServiceID, &pc.ClickMerchantUserID, &pc.ClickSecretKey, &pc.PaymeMerchantID, &pc.PaymeSecretKey,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "QR token not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if zoneStatus == "maintenance" {
		pc.Status = "maintenance"
	} else {
		pc.Status = s.syncCorePCStatus(ctx, pc.PCID, pc.ExternalPCID, pc.Status)
	}
	if qrType == "session_extend" {
		activeGrant, ok, err := activeGrantForPC(ctx, s.db, pc.PCID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok || !sessionExtendQRActive(pc.SessionGrantID, activeGrant.ID, pc.SessionQRExpiresAt, time.Now()) {
			writeError(w, http.StatusNotFound, "session QR not found or expired")
			return
		}
	}
	var activeSession map[string]any
	if isSessionExtensionState(pc.Status) {
		grant, ok, err := activeGrantForPC(ctx, s.db, pc.PCID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if ok {
			activeSession = map[string]any{"can_extend": qrType == "session_extend"}
			if grant.PlannedEndsAt != nil {
				remaining := int(time.Until(*grant.PlannedEndsAt).Seconds())
				if remaining < 0 {
					remaining = 0
				}
				activeSession["planned_ends_at"] = grant.PlannedEndsAt.UTC()
				activeSession["remaining_seconds"] = remaining
			} else if grant.DurationSeconds > 0 {
				activeSession["remaining_seconds"] = grant.DurationSeconds
			} else if grant.DurationMinutes > 0 {
				activeSession["remaining_seconds"] = grant.DurationMinutes * 60
			}
		}
	}

	rows, err := s.db.Query(ctx, `
		SELECT id, name, duration_minutes, price_tiyin
		FROM tariff_blocks
		WHERE club_id = $1 AND zone_id = $2 AND status = 'active'
		ORDER BY sort_order, duration_minutes
	`, pc.ClubID, pc.ZoneID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	var tariffs []tariffDTO
	for rows.Next() {
		var t tariffDTO
		if err := rows.Scan(&t.ID, &t.Name, &t.DurationMinutes, &t.PriceTiyin); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		t.PriceUZS = t.PriceTiyin / 100
		tariffs = append(tariffs, t)
	}

	providers := s.paymentProviderOptions(pc.ClickMerchantID, pc.ClickServiceID, pc.ClickMerchantUserID, pc.ClickSecretKey, pc.PaymeMerchantID, pc.PaymeSecretKey)
	if s.mobileTestPaymentAllowedRequest(ctx, r) {
		providers = append(providers, mobileTestPaymentOption())
	}
	telegramLink, telegramUsername := s.telegramBotPublicLink(ctx)
	writeJSON(w, http.StatusOK, map[string]any{
		"club": map[string]any{
			"id":   pc.ClubID,
			"name": pc.ClubName,
		},
		"pc": map[string]any{
			"id":             pc.PCID,
			"external_pc_id": pc.ExternalPCID,
			"number":         pc.Number,
			"label":          pc.Label,
			"status":         pc.Status,
		},
		"zone": map[string]any{
			"id":                 pc.ZoneID,
			"name":               pc.ZoneName,
			"hourly_price_tiyin": pc.HourlyPriceTiyin,
			"hourly_price_uzs":   pc.HourlyPriceTiyin / 100,
		},
		"qr_type":           qrType,
		"active_session":    activeSession,
		"tariffs":           tariffs,
		"payment_providers": providers,
		"telegram": map[string]any{
			"bot_link":     telegramLink,
			"bot_username": telegramUsername,
		},
	})
}

func (s *Server) handleOrder(w http.ResponseWriter, r *http.Request) {
	invoiceID := r.PathValue("invoice_id")
	if invoiceID == "" {
		writeError(w, http.StatusBadRequest, "invoice_id is required")
		return
	}
	order, err := s.orderByInvoiceID(r.Context(), invoiceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"order": order})
}

func (s *Server) handleCreateCheckout(w http.ResponseWriter, r *http.Request) {
	var req createCheckoutRequest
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
	if req.QRToken == "" || (req.TariffBlockID == "" && req.AmountUZS <= 0) {
		writeError(w, http.StatusBadRequest, "qr_token and package or amount_uzs are required")
		return
	}
	if req.AmountUZS < 0 {
		writeError(w, http.StatusBadRequest, "amount_uzs must be positive")
		return
	}

	ctx := r.Context()
	if err := s.expireElapsedGrants(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var orderSeed checkoutSeed
	err := s.db.QueryRow(ctx, `
			SELECT q.type, c.id, c.name, p.id, p.external_pc_id, p.status_cache, z.id, z.hourly_price_tiyin,
			       COALESCE(c.click_merchant_id, ''), COALESCE(c.click_service_id, ''), COALESCE(c.click_merchant_user_id, ''), COALESCE(c.click_secret_key, ''),
			       COALESCE(c.click_club_cntrg_id, ''), COALESCE(c.click_platform_cntrg_id, ''),
			       COALESCE(c.payme_merchant_id, ''), COALESCE(c.payme_secret_key, ''),
		       COALESCE(c.payme_club_receiver_id, ''), COALESCE(c.payme_platform_receiver_id, ''),
		       COALESCE(c.platform_fee_bps, 0), COALESCE(c.legal_name, ''), COALESCE(c.tin, ''),
		       COALESCE(c.ofd_mxik, ''), COALESCE(c.ofd_package_code, ''), COALESCE(c.ofd_service_name, ''), COALESCE(c.ofd_unit_code, ''), COALESCE(c.ofd_vat_percent, 0)
		FROM qr_codes q
		JOIN clubs c ON c.id = q.club_id
		JOIN pc_refs p ON p.id = q.pc_ref_id
		JOIN zones z ON z.id = p.zone_id
		WHERE q.public_token = $1 AND q.status = 'active'
			  AND c.status = 'active' AND z.status = 'active' AND p.status_cache <> 'deleted'
			  AND (q.type <> 'session_extend' OR (
			    q.session_grant_id IS NOT NULL AND q.expires_at > now() AND EXISTS (
			      SELECT 1 FROM game_access_grants g
			      WHERE g.id = q.session_grant_id AND g.pc_ref_id = p.id AND g.status = 'accepted'
			        AND COALESCE(g.grace_ends_at, g.planned_ends_at, g.accepted_at + make_interval(secs => g.duration_seconds), g.accepted_at + make_interval(mins => g.duration_minutes)) > now()
			    )
			  ))
		`, req.QRToken).Scan(
		&orderSeed.QRType,
		&orderSeed.ClubID, &orderSeed.ClubName, &orderSeed.PCID, &orderSeed.ExternalPCID, &orderSeed.PCStatus,
		&orderSeed.ZoneID, &orderSeed.HourlyPriceTiyin,
		&orderSeed.ClickMerchantID, &orderSeed.ClickServiceID, &orderSeed.ClickMerchantUserID, &orderSeed.ClickSecretKey,
		&orderSeed.ClickClubCntrgID, &orderSeed.ClickPlatformCntrgID,
		&orderSeed.PaymeMerchantID, &orderSeed.PaymeSecretKey, &orderSeed.PaymeClubReceiverID, &orderSeed.PaymePlatformReceiverID,
		&orderSeed.PlatformFeeBPS, &orderSeed.LegalName, &orderSeed.TIN,
		&orderSeed.OFDMXIK, &orderSeed.OFDPackageCode, &orderSeed.OFDServiceName, &orderSeed.OFDUnitCode, &orderSeed.OFDVATPercent,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "QR token not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.TariffBlockID != "" && req.AmountUZS <= 0 {
		err = s.db.QueryRow(ctx, `
			SELECT id, name, duration_minutes, price_tiyin
			FROM tariff_blocks
			WHERE id = $1 AND club_id = $2 AND zone_id = $3 AND status = 'active'
		`, req.TariffBlockID, orderSeed.ClubID, orderSeed.ZoneID).Scan(
			&orderSeed.TariffID, &orderSeed.TariffName, &orderSeed.DurationMinutes, &orderSeed.AmountTiyin,
		)
		orderSeed.DurationSeconds = orderSeed.DurationMinutes * 60
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "package not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	orderSeed.PCStatus = s.syncCorePCStatus(ctx, orderSeed.PCID, orderSeed.ExternalPCID, orderSeed.PCStatus)
	if !canUseQRForSession(orderSeed.PCStatus, orderSeed.QRType) {
		if isSessionExtensionState(orderSeed.PCStatus) && orderSeed.QRType != "session_extend" {
			writeError(w, http.StatusConflict, "PC is occupied. Use session QR to extend")
			return
		}
		writeError(w, http.StatusConflict, "PC is not available")
		return
	}
	if isSessionExtensionState(orderSeed.PCStatus) {
		grant, ok, err := activeGrantForPC(ctx, s.db, orderSeed.PCID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok || grant.CoreSessionID == "" {
			writeError(w, http.StatusConflict, "active session for extension not found")
			return
		}
		orderSeed.ExtensionGrantID = grant.ID
	}
	if req.AmountUZS > 0 {
		amountTiyin := req.AmountUZS * 100
		orderSeed.AmountTiyin = amountTiyin
		orderSeed.DurationSeconds = secondsForAmount(amountTiyin, orderSeed.HourlyPriceTiyin)
		orderSeed.DurationMinutes = secondsToMinutesCeil(orderSeed.DurationSeconds)
		orderSeed.TariffID = ""
		orderSeed.TariffName = "Своя сумма"
	}
	if orderSeed.DurationSeconds <= 0 {
		orderSeed.DurationSeconds = orderSeed.DurationMinutes * 60
	}
	if strings.TrimSpace(req.PlayerAuthToken) != "" {
		player, err := s.verifiedPlayerForAuthToken(ctx, s.db, req.PlayerAuthToken, orderSeed.ClubID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "Telegram authorization is no longer valid. Sign in again.")
			return
		}
		orderSeed.PlayerID = player.ID
	}
	if allowed, err := reservationAllowsPlayerSession(ctx, s.db, orderSeed.PCID, orderSeed.PlayerID); err != nil {
		writeError(w, http.StatusServiceUnavailable, "reservation_unavailable")
		return
	} else if !allowed {
		writeError(w, http.StatusConflict, "reservation_checkin_required")
		return
	}
	if strings.TrimSpace(req.VoucherCode) != "" {
		voucherID, voucherSeconds, err := s.validVoucherForPC(ctx, req.VoucherCode, orderSeed.ClubID, orderSeed.PCID, orderSeed.PCStatus, orderSeed.QRType)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		orderSeed.VoucherID = voucherID
		orderSeed.VoucherSeconds = voucherSeconds
	}

	invoiceID := "cp_" + randomHex(12)
	expiresAt := time.Now().Add(15 * time.Minute)
	provider := payments.NormalizeProvider(req.PaymentProvider, s.cfg.DefaultPaymentProvider)
	if provider == "" {
		writeError(w, http.StatusBadRequest, "payment provider must be click or payme")
		return
	}
	if err := s.ensureCheckoutProviderReady(ctx, provider, orderSeed); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	platformSplitAmount, clubSplitAmount := s.splitAmountsForClub(orderSeed.AmountTiyin, orderSeed.PlatformFeeBPS)
	splitPayload := s.providerSplitPayload(provider, splitSeed{
		ClickClubCntrgID:        orderSeed.ClickClubCntrgID,
		ClickPlatformCntrgID:    orderSeed.ClickPlatformCntrgID,
		PaymeClubReceiverID:     orderSeed.PaymeClubReceiverID,
		PaymePlatformReceiverID: orderSeed.PaymePlatformReceiverID,
		PlatformAmountTiyin:     platformSplitAmount,
		ClubAmountTiyin:         clubSplitAmount,
	})
	fiscalPayload := s.orderFiscalPayload(orderSeed)
	splitPayloadJSON, _ := json.Marshal(splitPayload)
	fiscalPayloadJSON, _ := json.Marshal(fiscalPayload)
	providerPrepareID := ""
	if provider == payments.ProviderClick {
		providerPrepareID = randomNumericID()
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	var orderID string
	var tariffIDArg any
	if orderSeed.TariffID != "" {
		tariffIDArg = orderSeed.TariffID
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO payment_orders (
			invoice_id, club_id, pc_ref_id, tariff_block_id, amount_tiyin, duration_minutes, duration_seconds, voucher_id,
			player_id, provider, provider_prepare_id, status, split_platform_amount_tiyin, split_club_amount_tiyin, expires_at,
			extension_grant_id, split_payload, fiscal_payload
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid, NULLIF($9, '')::uuid, $10, NULLIF($11, ''), 'created', $12, $13, $14, NULLIF($15, '')::uuid, $16, $17)
		RETURNING id
	`, invoiceID, orderSeed.ClubID, orderSeed.PCID, tariffIDArg, orderSeed.AmountTiyin, orderSeed.DurationMinutes, orderSeed.DurationSeconds, orderSeed.VoucherID,
		orderSeed.PlayerID, provider, providerPrepareID, platformSplitAmount, clubSplitAmount, expiresAt, orderSeed.ExtensionGrantID, splitPayloadJSON, fiscalPayloadJSON).Scan(&orderID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	returnURL := s.cfg.FrontendBaseURL + "/payment/return?invoice_id=" + invoiceID
	if _, ok := ctx.Value(mobileOperationKey{}).(mobileOperationContext); ok {
		if s.cfg.MobileReturnBaseURL == "" {
			writeError(w, 503, "mobile_return_not_configured")
			return
		}
		returnURL = s.mobileReturnURL(invoiceID)
		if _, err = tx.Exec(ctx, `UPDATE payment_orders SET client_return_url=$2 WHERE id=$1`, orderID, returnURL); err != nil {
			mobileInternal(w)
			return
		}
		if err = linkMobileOperation(ctx, tx, invoiceID, ""); err != nil {
			mobileInternal(w)
			return
		}
	}

	var providerPaymentID, checkoutURL string
	switch provider {
	case payments.ProviderMock:
		providerPaymentID = "mock_" + randomHex(12)
		checkoutURL = s.cfg.FrontendBaseURL + "/payment/mock?invoice_id=" + invoiceID
	case payments.ProviderPayme:
		checkoutURL = strings.TrimRight(s.cfg.PublicBaseURL, "/") + "/api/payments/payme/checkout/" + url.PathEscape(invoiceID)
	case payments.ProviderClick:
		var err error
		checkoutURL, err = payments.BuildClickCheckoutURL(
			s.cfg.ClickCheckoutURL,
			defaultString(orderSeed.ClickMerchantID, s.cfg.ClickMerchantID),
			defaultString(orderSeed.ClickServiceID, s.cfg.ClickServiceID),
			defaultString(orderSeed.ClickMerchantUserID, s.cfg.ClickMerchantUserID),
			invoiceID,
			orderSeed.AmountTiyin,
			returnURL,
		)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE payment_orders
		SET provider_payment_id = NULLIF($1, ''), checkout_url = $2, status = 'payment_pending', updated_at = now()
		WHERE id = $3
	`, providerPaymentID, checkoutURL, orderID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"order": map[string]any{
			"id":                          orderID,
			"invoice_id":                  invoiceID,
			"provider":                    provider,
			"provider_payment_id":         providerPaymentID,
			"amount_tiyin":                orderSeed.AmountTiyin,
			"amount_uzs":                  orderSeed.AmountTiyin / 100,
			"duration_minutes":            orderSeed.DurationMinutes,
			"duration_seconds":            orderSeed.DurationSeconds,
			"voucher_seconds":             orderSeed.VoucherSeconds,
			"is_extension":                orderSeed.ExtensionGrantID != "",
			"split_platform_amount_tiyin": platformSplitAmount,
			"split_club_amount_tiyin":     clubSplitAmount,
			"split_payload":               splitPayload,
			"expires_at":                  expiresAt,
		},
		"checkout_url": checkoutURL,
	})
}

func (s *Server) handleMockPaymentSuccess(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.MockPaymentsEnabled {
		writeError(w, http.StatusForbidden, "mock payments are disabled")
		return
	}
	invoiceID := r.PathValue("invoice_id")
	if invoiceID == "" {
		writeError(w, http.StatusBadRequest, "invoice_id is required")
		return
	}

	grantID, err := s.completeMockPayment(r.Context(), invoiceID, "")
	if errors.Is(err, errMockOrderNotFound) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "grant_id": grantID})
}

var errMockOrderNotFound = errors.New("mock order not found")

func (s *Server) completeMockPayment(ctx context.Context, invoiceID, expectedPlayerID string) (string, error) {
	var amount int64
	var providerPaymentID *string
	var provider, playerID string
	err := s.db.QueryRow(ctx, `
		SELECT amount_tiyin, provider_payment_id, provider, COALESCE(player_id::text, '')
		FROM payment_orders
		WHERE invoice_id = $1
	`, invoiceID).Scan(&amount, &providerPaymentID, &provider, &playerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errMockOrderNotFound
	}
	if err != nil {
		return "", err
	}
	if provider != payments.ProviderMock {
		return "", errors.New("order is not a test payment")
	}
	if expectedPlayerID != "" && playerID != expectedPlayerID {
		return "", errors.New("test payment belongs to another profile")
	}
	paymentUUID := "mock_" + randomHex(12)
	if providerPaymentID != nil && *providerPaymentID != "" {
		paymentUUID = *providerPaymentID
	}
	rawPayload, _ := json.Marshal(map[string]any{
		"invoice_id": invoiceID,
		"uuid":       paymentUUID,
		"amount":     amount,
		"mock":       true,
	})
	return s.applyPaymentSuccess(ctx, paymentSuccess{
		Provider:          payments.ProviderMock,
		AmountTiyin:       amount,
		InvoiceID:         invoiceID,
		ProviderPaymentID: paymentUUID,
		ReceiptURL:        s.cfg.FrontendBaseURL + "/payment/mock-receipt?invoice_id=" + invoiceID,
		PaidAt:            time.Now(),
		PS:                "mock",
		CardPAN:           "mock",
	}, rawPayload)
}

func (s *Server) handleClickPrepare(w http.ResponseWriter, r *http.Request) {
	s.handleClickCallbackAction(w, r, "0")
}

func (s *Server) handleClickComplete(w http.ResponseWriter, r *http.Request) {
	s.handleClickCallbackAction(w, r, "1")
}

func (s *Server) handleClickCallback(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeClickResponse(w, "", "", "", -8, "Invalid form")
		return
	}
	s.handleClickCallbackAction(w, r, r.FormValue("action"))
}

func (s *Server) handleClickCallbackAction(w http.ResponseWriter, r *http.Request, expectedAction string) {
	if isJSONRequest(r) {
		s.handleClickShopSplitCallbackAction(w, r, expectedAction)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeClickResponse(w, "", "", "", -8, "Invalid form")
		return
	}
	payload := formPayload(r)
	rawPayload, _ := json.Marshal(payload)
	clickTransID := firstFormValue(r, "click_trans_id", "click_paydoc_id", "payment_id")
	merchantTransID := firstFormValue(r, "merchant_trans_id", "transaction_param", "order_id")
	merchantPrepareID := r.FormValue("merchant_prepare_id")
	amountText := r.FormValue("amount")
	action := defaultString(r.FormValue("action"), expectedAction)
	eventID, _ := s.insertProviderEvent(r.Context(), payments.ProviderClick, "callback_action_"+action, clickTransID, rawPayload)

	if expectedAction != "" && action != expectedAction {
		s.markProviderEvent(r.Context(), eventID, "invalid_action")
		writeClickResponse(w, clickTransID, merchantTransID, merchantPrepareID, -3, "Action not found")
		return
	}
	order, err := s.clickOrderByInvoice(r.Context(), merchantTransID)
	if errors.Is(err, pgx.ErrNoRows) {
		s.markProviderEvent(r.Context(), eventID, "not_found")
		writeClickResponse(w, clickTransID, merchantTransID, merchantPrepareID, -5, "Order not found")
		return
	}
	if err != nil {
		s.markProviderEvent(r.Context(), eventID, "failed")
		writeClickResponse(w, clickTransID, merchantTransID, merchantPrepareID, -8, err.Error())
		return
	}
	secret := defaultString(order.ClickSecretKey, s.cfg.ClickSecretKey)
	signPrepareID := ""
	if action == "1" {
		signPrepareID = merchantPrepareID
	}
	if !payments.VerifyClickSign(secret, clickTransID, r.FormValue("service_id"), merchantTransID, signPrepareID, amountText, action, r.FormValue("sign_time"), r.FormValue("sign_string")) {
		s.markProviderEvent(r.Context(), eventID, "invalid_sign")
		writeClickResponse(w, clickTransID, merchantTransID, merchantPrepareID, -1, "Sign check failed")
		return
	}
	amountTiyin := clickAmountToTiyin(amountText)
	if amountTiyin != order.AmountTiyin {
		s.markProviderEvent(r.Context(), eventID, "amount_mismatch")
		writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, -2, "Incorrect amount")
		return
	}
	if action == "0" {
		if order.Status == "paid" {
			s.markProviderEvent(r.Context(), eventID, "already_paid")
			writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, -4, "Already paid")
			return
		}
		split := s.clickSplitForOrder(order)
		splitPayload, _ := json.Marshal(split)
		_, err = s.db.Exec(r.Context(), `
			UPDATE payment_orders
			SET provider = 'click',
			    provider_payment_id = COALESCE(NULLIF(provider_payment_id, ''), $1),
			    provider_status = 'prepared',
			    provider_payload = $2,
			    split_payload = $4,
			    updated_at = now()
			WHERE invoice_id = $3
		`, clickTransID, rawPayload, merchantTransID, splitPayload)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, -8, err.Error())
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		extra := []any{}
		if len(split) > 0 {
			extra = append(extra, "split", split)
		}
		writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, 0, "Success", extra...)
		return
	}
	if r.FormValue("error") != "0" && r.FormValue("error") != "" {
		_, _ = s.db.Exec(r.Context(), `
			UPDATE payment_orders
			SET provider_status = $1, status = 'failed', provider_payload = $2, updated_at = now()
			WHERE invoice_id = $3 AND status <> 'paid'
		`, "click_error_"+r.FormValue("error"), rawPayload, merchantTransID)
		s.markProviderEvent(r.Context(), eventID, "provider_error")
		writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, -9, defaultString(r.FormValue("error_note"), "Payment cancelled"))
		return
	}
	if merchantPrepareID != "" && order.ProviderPrepareID != "" && merchantPrepareID != order.ProviderPrepareID {
		s.markProviderEvent(r.Context(), eventID, "prepare_mismatch")
		writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, -6, "Transaction not found")
		return
	}
	paidAt := parseOptionalTime(r.FormValue("sign_time"))
	if paidAt == nil {
		now := time.Now()
		paidAt = &now
	}
	grantID, err := s.applyPaymentSuccess(r.Context(), paymentSuccess{
		Provider:          payments.ProviderClick,
		AmountTiyin:       amountTiyin,
		InvoiceID:         merchantTransID,
		ProviderPaymentID: defaultString(clickTransID, r.FormValue("click_paydoc_id")),
		ReceiptURL:        "",
		PaidAt:            *paidAt,
		PS:                "click",
	}, rawPayload)
	if err != nil {
		s.markProviderEvent(r.Context(), eventID, "failed")
		writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, -8, err.Error())
		return
	}
	s.markProviderEvent(r.Context(), eventID, "processed")
	writeClickResponse(w, clickTransID, merchantTransID, order.ProviderPrepareID, 0, "Success", "merchant_confirm_id", order.ProviderPrepareID, "grant_id", grantID)
}

func (s *Server) handleClickShopSplitCallbackAction(w http.ResponseWriter, r *http.Request, expectedAction string) {
	var req clickShopSplitRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeClickShopSplitResponse(w, "", "", "", -8, "Invalid JSON")
		return
	}
	action := req.actionString()
	clickPaydocID := jsonScalarString(req.ClickPaydocID)
	attemptTransID := jsonScalarString(req.AttemptTransID)
	merchantPrepareID := jsonScalarString(req.MerchantPrepareID)
	serviceID := jsonScalarString(req.ServiceID)
	params := decodeJSONParamStrings(req.Params)
	rawPayload, _ := json.Marshal(req)
	eventID, _ := s.insertProviderEvent(r.Context(), payments.ProviderClick, "shop_split_action_"+action, clickPaydocID, rawPayload)

	expectedJSONAction := expectedClickShopSplitAction(expectedAction)
	if expectedJSONAction != "" && action != expectedJSONAction {
		s.markProviderEvent(r.Context(), eventID, "invalid_action")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, merchantPrepareID, -3, "Action not found")
		return
	}
	merchantTransID := firstNonEmpty(params["order_id"], params["transaction_param"], params["merchant_trans_id"], params["invoice_id"])
	if merchantTransID == "" {
		s.markProviderEvent(r.Context(), eventID, "missing_order_id")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, merchantPrepareID, -5, "Order not found")
		return
	}
	order, err := s.clickOrderByInvoice(r.Context(), merchantTransID)
	if errors.Is(err, pgx.ErrNoRows) {
		s.markProviderEvent(r.Context(), eventID, "not_found")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, merchantPrepareID, -5, "Order not found")
		return
	}
	if err != nil {
		s.markProviderEvent(r.Context(), eventID, "failed")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, merchantPrepareID, -8, err.Error())
		return
	}
	secret := defaultString(order.ClickSecretKey, s.cfg.ClickSecretKey)
	paramsValues := orderedJSONParamValues(req.Params)
	if !verifyClickShopSplitSign(secret, clickPaydocID, attemptTransID, serviceID, paramsValues, action, req.SignTime, req.SignString) {
		s.markProviderEvent(r.Context(), eventID, "invalid_sign")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, merchantPrepareID, -1, "Sign check failed")
		return
	}
	amountText := firstNonEmpty(params["amount"], params["amount_uzs"])
	amountTiyin := clickAmountToTiyin(amountText)
	if amountTiyin != order.AmountTiyin {
		s.markProviderEvent(r.Context(), eventID, "amount_mismatch")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, order.ProviderPrepareID, -2, "Incorrect amount")
		return
	}
	switch action {
	case "1":
		if order.Status == "paid" {
			s.markProviderEvent(r.Context(), eventID, "already_paid")
			writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, order.ProviderPrepareID, -4, "Already paid")
			return
		}
		split := s.clickSplitForOrder(order)
		splitPayload, _ := json.Marshal(split)
		_, err = s.db.Exec(r.Context(), `
			UPDATE payment_orders
			SET provider = 'click',
			    provider_payment_id = COALESCE(NULLIF(provider_payment_id, ''), $1),
			    provider_status = 'prepared',
			    provider_payload = $2,
			    split_payload = $4,
			    updated_at = now()
			WHERE invoice_id = $3
		`, clickPaydocID, rawPayload, merchantTransID, splitPayload)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, order.ProviderPrepareID, -8, err.Error())
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		extra := []any{"params", map[string]any{"order_id": merchantTransID}}
		if len(split) > 0 {
			extra = append(extra, "split", split)
		}
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, order.ProviderPrepareID, 0, "Success", extra...)
	case "2":
		if merchantPrepareID != "" && order.ProviderPrepareID != "" && merchantPrepareID != order.ProviderPrepareID {
			s.markProviderEvent(r.Context(), eventID, "prepare_mismatch")
			writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, "", -6, "Transaction not found")
			return
		}
		paidAt := parseOptionalTime(req.SignTime)
		if paidAt == nil {
			now := time.Now()
			paidAt = &now
		}
		grantID, err := s.applyPaymentSuccess(r.Context(), paymentSuccess{
			Provider:          payments.ProviderClick,
			AmountTiyin:       amountTiyin,
			InvoiceID:         merchantTransID,
			ProviderPaymentID: clickPaydocID,
			ReceiptURL:        "",
			PaidAt:            *paidAt,
			PS:                "click",
		}, rawPayload)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, "", -8, err.Error())
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, "", 0, "Success", "merchant_confirm_id", numericResponseValue(order.ProviderPrepareID), "grant_id", grantID)
	default:
		s.markProviderEvent(r.Context(), eventID, "invalid_action")
		writeClickShopSplitResponse(w, clickPaydocID, attemptTransID, merchantPrepareID, -3, "Action not found")
	}
}

func (s *Server) handlePaymeCheckoutPage(w http.ResponseWriter, r *http.Request) {
	invoiceID := strings.TrimSpace(r.PathValue("invoice_id"))
	if invoiceID == "" {
		writeError(w, http.StatusBadRequest, "invoice_id is required")
		return
	}
	if s.isPaymeSandbox() {
		http.Redirect(w, r, strings.TrimRight(s.cfg.PublicBaseURL, "/")+"/api/payments/payme/sandbox/"+url.PathEscape(invoiceID), http.StatusSeeOther)
		return
	}
	order, err := s.providerOrderByInvoice(r.Context(), invoiceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if order.Provider != payments.ProviderPayme {
		writeError(w, http.StatusBadRequest, "order is not a Payme order")
		return
	}
	returnURL := s.paymentReturnURL(r.Context(), invoiceID)
	if order.Status == "paid" {
		http.Redirect(w, r, returnURL, http.StatusSeeOther)
		return
	}
	if order.Status != "payment_pending" && order.Status != "created" {
		writeError(w, http.StatusConflict, "order is not payable")
		return
	}
	merchantID := defaultString(order.PaymeMerchantID, s.cfg.PaymeMerchantID)
	if !usableProviderCredential(merchantID) {
		writeError(w, http.StatusBadGateway, "Payme не настроен: нет merchant ID")
		return
	}
	detail := paymeDetailBase64(order.FiscalPayload)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = paymeCheckoutPageTemplate.Execute(w, map[string]any{
		"ActionURL":   s.cfg.PaymeCheckoutURL,
		"MerchantID":  merchantID,
		"InvoiceID":   invoiceID,
		"Amount":      order.AmountTiyin,
		"ReturnURL":   returnURL,
		"Description": "Компьютерное время Clubpay",
		"Detail":      detail,
	})
}

func (s *Server) handlePaymeSandboxPage(w http.ResponseWriter, r *http.Request) {
	if !s.isPaymeSandbox() {
		writeError(w, http.StatusNotFound, "Payme sandbox is disabled")
		return
	}
	invoiceID := strings.TrimSpace(r.PathValue("invoice_id"))
	order, err := s.providerOrderByInvoice(r.Context(), invoiceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if order.Provider != payments.ProviderPayme {
		writeError(w, http.StatusBadRequest, "order is not a Payme order")
		return
	}
	returnURL := s.paymentReturnURL(r.Context(), invoiceID)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = paymeSandboxPageTemplate.Execute(w, map[string]any{
		"InvoiceID": invoiceID,
		"AmountUZS": order.AmountTiyin / 100,
		"Paid":      order.Status == "paid",
		"PayURL":    strings.TrimRight(s.cfg.PublicBaseURL, "/") + "/api/payments/payme/sandbox/" + url.PathEscape(invoiceID) + "/pay",
		"ReturnURL": returnURL,
	})
}

func (s *Server) handlePaymeSandboxPay(w http.ResponseWriter, r *http.Request) {
	if !s.isPaymeSandbox() {
		writeError(w, http.StatusNotFound, "Payme sandbox is disabled")
		return
	}
	invoiceID := strings.TrimSpace(r.PathValue("invoice_id"))
	order, err := s.providerOrderByInvoice(r.Context(), invoiceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if order.Provider != payments.ProviderPayme {
		writeError(w, http.StatusBadRequest, "order is not a Payme order")
		return
	}
	returnURL := s.paymentReturnURL(r.Context(), invoiceID)
	if order.Status == "paid" {
		http.Redirect(w, r, returnURL, http.StatusSeeOther)
		return
	}
	if order.Status != "payment_pending" && order.Status != "created" {
		writeError(w, http.StatusConflict, "order is not payable")
		return
	}

	now := time.Now()
	providerPaymentID := "payme_sandbox_" + randomHex(12)
	rawPayload, _ := json.Marshal(map[string]any{
		"id":     providerPaymentID,
		"method": "SandboxPerformTransaction",
		"params": map[string]any{
			"amount":  order.AmountTiyin,
			"account": map[string]string{"order_id": invoiceID},
		},
	})
	_, err = s.applyPaymentSuccess(r.Context(), paymentSuccess{
		Provider:          payments.ProviderPayme,
		AmountTiyin:       order.AmountTiyin,
		InvoiceID:         invoiceID,
		ProviderPaymentID: providerPaymentID,
		PaidAt:            now,
		PS:                "payme",
	}, rawPayload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	http.Redirect(w, r, returnURL, http.StatusSeeOther)
}

func (s *Server) handlePaymeCallback(w http.ResponseWriter, r *http.Request) {
	var rpc paymeRPCRequest
	if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
		writePaymeError(w, nil, -32700, "Неверный JSON")
		return
	}
	rawPayload, _ := json.Marshal(rpc)
	orderRef := paymeOrderRef(rpc)
	credentials, _ := s.paymeCredentialsForRequest(r.Context(), rpc, orderRef)
	if !s.verifyPaymeAuth(r.Context(), r, credentials) {
		writePaymeError(w, rpc.ID, -32504, "Недостаточно прав для выполнения метода")
		return
	}
	eventID, _ := s.insertProviderEvent(r.Context(), payments.ProviderPayme, rpc.Method, paymeEventExternalID(rpc, orderRef), rawPayload)

	switch rpc.Method {
	case "CheckPerformTransaction":
		result, err := s.paymeCheckPerform(r.Context(), rpc.Params)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writePaymeError(w, rpc.ID, paymeErrorCode(err), err.Error(), paymeErrorData(err))
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writePaymeResult(w, rpc.ID, result)
	case "CreateTransaction":
		result, err := s.paymeCreateTransaction(r.Context(), rpc.Params, rawPayload)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writePaymeError(w, rpc.ID, paymeErrorCode(err), err.Error(), paymeErrorData(err))
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writePaymeResult(w, rpc.ID, result)
	case "PerformTransaction":
		result, err := s.paymePerformTransaction(r.Context(), rpc.Params, rawPayload)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writePaymeError(w, rpc.ID, paymeErrorCode(err), err.Error(), paymeErrorData(err))
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writePaymeResult(w, rpc.ID, result)
	case "CancelTransaction":
		result, err := s.paymeCancelTransaction(r.Context(), rpc.Params, rawPayload)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writePaymeError(w, rpc.ID, paymeErrorCode(err), err.Error(), paymeErrorData(err))
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writePaymeResult(w, rpc.ID, result)
	case "CheckTransaction":
		result, err := s.paymeCheckTransaction(r.Context(), rpc.Params)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writePaymeError(w, rpc.ID, paymeErrorCode(err), err.Error(), paymeErrorData(err))
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writePaymeResult(w, rpc.ID, result)
	case "GetStatement":
		result, err := s.paymeGetStatement(r.Context(), rpc.Params)
		if err != nil {
			s.markProviderEvent(r.Context(), eventID, "failed")
			writePaymeError(w, rpc.ID, paymeErrorCode(err), err.Error(), paymeErrorData(err))
			return
		}
		s.markProviderEvent(r.Context(), eventID, "processed")
		writePaymeResult(w, rpc.ID, result)
	default:
		s.markProviderEvent(r.Context(), eventID, "unknown_method")
		writePaymeError(w, rpc.ID, -32601, "Метод не найден")
	}
}

func (s *Server) handlePaymentSync(w http.ResponseWriter, r *http.Request) {
	invoiceID := r.PathValue("invoice_id")
	order, err := s.orderByInvoiceID(r.Context(), invoiceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "order not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "order": order})
}

func (s *Server) clickOrderByInvoice(ctx context.Context, invoiceID string) (providerOrder, error) {
	return s.providerOrderByInvoice(ctx, invoiceID)
}

func (s *Server) paymeCheckPerform(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var params paymeOrderParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, paymeErr(-32700, "Неверные параметры")
	}
	orderID, accountField := paymeAccountOrderID(params.Account)
	if strings.TrimSpace(orderID) == "" {
		return nil, paymeErr(-31050, "Заказ не найден", accountField)
	}
	order, err := s.providerOrderByInvoice(ctx, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, paymeErr(-31050, "Заказ не найден", accountField)
	}
	if err != nil {
		return nil, err
	}
	if order.AmountTiyin != params.Amount {
		return nil, paymeErr(-31001, "Сумма платежа не совпадает")
	}
	if order.Status == "paid" {
		return nil, paymeErr(-31050, "Заказ уже оплачен", accountField)
	}
	if order.Status != "payment_pending" && order.Status != "created" {
		return nil, paymeErr(-31050, "Заказ недоступен для оплаты", accountField)
	}
	return map[string]any{"allow": true}, nil
}

func (s *Server) paymeCreateTransaction(ctx context.Context, raw json.RawMessage, rawPayload []byte) (map[string]any, error) {
	var params paymeOrderParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, paymeErr(-32700, "Неверные параметры")
	}
	orderID, accountField := paymeAccountOrderID(params.Account)
	if strings.TrimSpace(orderID) == "" {
		return nil, paymeErr(-31050, "Заказ не найден", accountField)
	}
	order, err := s.providerOrderByInvoice(ctx, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, paymeErr(-31050, "Заказ не найден", accountField)
	}
	if err != nil {
		return nil, err
	}
	if order.AmountTiyin != params.Amount {
		return nil, paymeErr(-31001, "Сумма платежа не совпадает")
	}
	if order.ProviderPaymentID != "" && order.ProviderPaymentID != params.ID {
		return nil, paymeErr(-31099, "Платеж по заказу уже обрабатывается", accountField)
	}
	if order.Status != "payment_pending" && order.Status != "created" {
		return nil, paymeErr(-31099, "Заказ недоступен для оплаты", accountField)
	}
	createTime := params.Time
	if order.ProviderPaymentID == params.ID && order.ProviderTimeMS > 0 {
		createTime = order.ProviderTimeMS
	}
	if createTime == 0 {
		createTime = unixMilli(time.Now())
	}
	receivers := s.paymeReceiversForOrder(order)
	receiversPayload, _ := json.Marshal(receivers)
	_, err = s.db.Exec(ctx, `
		UPDATE payment_orders
		SET provider = 'payme',
		    provider_payment_id = $1,
		    provider_time_ms = $2,
		    provider_status = 'created',
		    provider_payload = $3,
		    split_payload = $5,
		    updated_at = now()
		WHERE invoice_id = $4
	`, params.ID, createTime, rawPayload, orderID, receiversPayload)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"create_time": createTime, "transaction": order.ID, "state": 1}
	if len(receivers) > 0 {
		result["receivers"] = receivers
	}
	return result, nil
}

func (s *Server) paymePerformTransaction(ctx context.Context, raw json.RawMessage, rawPayload []byte) (map[string]any, error) {
	var params paymeTransactionParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, paymeErr(-32700, "Неверные параметры")
	}
	order, err := s.providerOrderByPaymentID(ctx, payments.ProviderPayme, params.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, paymeErr(-31003, "Транзакция не найдена")
	}
	if err != nil {
		return nil, err
	}
	if order.Status == "paid" {
		return map[string]any{"transaction": order.ID, "perform_time": unixMilli(order.PaidAt), "state": 2}, nil
	}
	if order.Status != "payment_pending" && order.Status != "created" {
		return nil, paymeErr(-31008, "Невозможно выполнить операцию")
	}
	now := time.Now()
	_, err = s.applyPaymentSuccess(ctx, paymentSuccess{
		Provider:          payments.ProviderPayme,
		AmountTiyin:       order.AmountTiyin,
		InvoiceID:         order.InvoiceID,
		ProviderPaymentID: params.ID,
		PaidAt:            now,
		PS:                "payme",
	}, rawPayload)
	if err != nil {
		return nil, err
	}
	return map[string]any{"transaction": order.ID, "perform_time": unixMilli(now), "state": 2}, nil
}

func (s *Server) paymeCancelTransaction(ctx context.Context, raw json.RawMessage, rawPayload []byte) (map[string]any, error) {
	var params paymeCancelParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, paymeErr(-32700, "Неверные параметры")
	}
	order, err := s.providerOrderByPaymentID(ctx, payments.ProviderPayme, params.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, paymeErr(-31003, "Транзакция не найдена")
	}
	if err != nil {
		return nil, err
	}
	if order.Status == "failed" || order.Status == "refunded" {
		return map[string]any{"transaction": order.ID, "cancel_time": unixMilli(order.UpdatedAt), "state": paymeState(order.Status)}, nil
	}
	if order.Status != "payment_pending" && order.Status != "created" && order.Status != "paid" {
		return nil, paymeErr(-31008, "Невозможно выполнить операцию")
	}
	cancelledAt := time.Now()
	cancelTime := unixMilli(cancelledAt)
	state := -1
	nextStatus := "failed"
	if order.Status == "paid" {
		state = -2
		nextStatus = "refunded"
	}
	_, err = s.db.Exec(ctx, `
		UPDATE payment_orders
		SET status = $1, provider_status = 'cancelled', provider_payload = $2, updated_at = $4
		WHERE id = $3 AND status <> 'refunded'
	`, nextStatus, rawPayload, order.ID, cancelledAt)
	if err != nil {
		return nil, err
	}
	return map[string]any{"transaction": order.ID, "cancel_time": cancelTime, "state": state}, nil
}

func (s *Server) paymeCheckTransaction(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var params paymeTransactionParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, paymeErr(-32700, "Неверные параметры")
	}
	order, err := s.providerOrderByPaymentID(ctx, payments.ProviderPayme, params.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, paymeErr(-31003, "Транзакция не найдена")
	}
	if err != nil {
		return nil, err
	}
	cancelTime := int64(0)
	if order.Status == "failed" || order.Status == "refunded" {
		cancelTime = unixMilli(order.UpdatedAt)
	}
	return map[string]any{
		"create_time":  order.ProviderTimeMS,
		"perform_time": unixMilli(order.PaidAt),
		"cancel_time":  cancelTime,
		"transaction":  order.ID,
		"state":        paymeState(order.Status),
		"reason":       paymeCancelReason(order.Status, order.ProviderPayload),
	}, nil
}

func (s *Server) paymeGetStatement(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var params paymeStatementParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, paymeErr(-32700, "Неверные параметры")
	}
	if params.From <= 0 || params.To <= 0 || params.From > params.To {
		return nil, paymeErr(-32602, "Неверный период")
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, invoice_id, COALESCE(provider_payment_id, ''), COALESCE(provider_time_ms, 0),
		       amount_tiyin, status, paid_at, updated_at, provider_payload
		FROM payment_orders
		WHERE provider = 'payme'
		  AND provider_payment_id IS NOT NULL
		  AND provider_payment_id <> ''
		  AND provider_time_ms BETWEEN $1 AND $2
		ORDER BY provider_time_ms ASC
	`, params.From, params.To)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	transactions := make([]map[string]any, 0)
	for rows.Next() {
		var id, invoiceID, providerPaymentID, status string
		var createTime, amountTiyin int64
		var paidAt *time.Time
		var updatedAt time.Time
		var providerPayload []byte
		if err := rows.Scan(&id, &invoiceID, &providerPaymentID, &createTime, &amountTiyin, &status, &paidAt, &updatedAt, &providerPayload); err != nil {
			return nil, err
		}
		cancelTime := int64(0)
		if status == "failed" || status == "refunded" {
			cancelTime = unixMilli(&updatedAt)
		}
		transactions = append(transactions, map[string]any{
			"id":           providerPaymentID,
			"time":         createTime,
			"amount":       amountTiyin,
			"account":      map[string]string{"order_id": invoiceID},
			"create_time":  createTime,
			"perform_time": unixMilli(paidAt),
			"cancel_time":  cancelTime,
			"transaction":  id,
			"state":        paymeState(status),
			"reason":       paymeCancelReason(status, providerPayload),
		})
	}
	return map[string]any{"transactions": transactions}, rows.Err()
}

func (s *Server) providerOrderByInvoice(ctx context.Context, invoiceID string) (providerOrder, error) {
	var order providerOrder
	err := s.db.QueryRow(ctx, `
		SELECT po.id, po.invoice_id, po.provider, COALESCE(po.provider_payment_id, ''), COALESCE(po.provider_prepare_id, ''),
		       COALESCE(po.provider_time_ms, 0), po.amount_tiyin, po.status, po.paid_at, po.updated_at, po.provider_payload,
		       po.split_platform_amount_tiyin, po.split_club_amount_tiyin, po.fiscal_payload,
		       COALESCE(c.click_secret_key, ''), COALESCE(c.click_service_id, ''),
		       COALESCE(c.click_club_cntrg_id, ''), COALESCE(c.click_platform_cntrg_id, ''),
		       COALESCE(c.payme_club_receiver_id, ''), COALESCE(c.payme_platform_receiver_id, ''),
		       COALESCE(c.payme_merchant_id, '')
		FROM payment_orders po
		JOIN clubs c ON c.id = po.club_id
		WHERE invoice_id = $1
	`, invoiceID).Scan(
		&order.ID, &order.InvoiceID, &order.Provider, &order.ProviderPaymentID, &order.ProviderPrepareID, &order.ProviderTimeMS,
		&order.AmountTiyin, &order.Status, &order.PaidAt, &order.UpdatedAt, &order.ProviderPayload,
		&order.SplitPlatformAmountTiyin, &order.SplitClubAmountTiyin, &order.FiscalPayload, &order.ClickSecretKey, &order.ClickServiceID,
		&order.ClickClubCntrgID, &order.ClickPlatformCntrgID, &order.PaymeClubReceiverID, &order.PaymePlatformReceiverID,
		&order.PaymeMerchantID,
	)
	return order, err
}

func (s *Server) providerOrderByPaymentID(ctx context.Context, provider, paymentID string) (providerOrder, error) {
	var order providerOrder
	err := s.db.QueryRow(ctx, `
		SELECT po.id, po.invoice_id, po.provider, COALESCE(po.provider_payment_id, ''), COALESCE(po.provider_prepare_id, ''),
		       COALESCE(po.provider_time_ms, 0), po.amount_tiyin, po.status, po.paid_at, po.updated_at, po.provider_payload,
		       po.split_platform_amount_tiyin, po.split_club_amount_tiyin, po.fiscal_payload,
		       COALESCE(c.click_secret_key, ''), COALESCE(c.click_service_id, ''),
		       COALESCE(c.click_club_cntrg_id, ''), COALESCE(c.click_platform_cntrg_id, ''),
		       COALESCE(c.payme_club_receiver_id, ''), COALESCE(c.payme_platform_receiver_id, ''),
		       COALESCE(c.payme_merchant_id, '')
		FROM payment_orders po
		JOIN clubs c ON c.id = po.club_id
		WHERE provider = $1 AND provider_payment_id = $2
	`, provider, paymentID).Scan(
		&order.ID, &order.InvoiceID, &order.Provider, &order.ProviderPaymentID, &order.ProviderPrepareID, &order.ProviderTimeMS,
		&order.AmountTiyin, &order.Status, &order.PaidAt, &order.UpdatedAt, &order.ProviderPayload,
		&order.SplitPlatformAmountTiyin, &order.SplitClubAmountTiyin, &order.FiscalPayload, &order.ClickSecretKey, &order.ClickServiceID,
		&order.ClickClubCntrgID, &order.ClickPlatformCntrgID, &order.PaymeClubReceiverID, &order.PaymePlatformReceiverID,
		&order.PaymeMerchantID,
	)
	return order, err
}

func (s *Server) paymeCredentialsForRequest(ctx context.Context, rpc paymeRPCRequest, orderRef string) (paymeAuthCredentials, error) {
	if orderRef != "" {
		var credentials paymeAuthCredentials
		err := s.db.QueryRow(ctx, `
			SELECT COALESCE(c.payme_merchant_id, ''), COALESCE(c.payme_secret_key, '')
			FROM payment_orders po
			JOIN clubs c ON c.id = po.club_id
			WHERE po.invoice_id = $1
		`, orderRef).Scan(&credentials.MerchantID, &credentials.SecretKey)
		if err == nil {
			credentials.MerchantID = defaultString(credentials.MerchantID, s.cfg.PaymeMerchantID)
			credentials.SecretKey = defaultString(credentials.SecretKey, s.cfg.PaymeSecretKey)
			return credentials, nil
		}
	}
	if rpc.Method == "PerformTransaction" || rpc.Method == "CancelTransaction" || rpc.Method == "CheckTransaction" {
		var params paymeTransactionParams
		if json.Unmarshal(rpc.Params, &params) == nil && params.ID != "" {
			var credentials paymeAuthCredentials
			err := s.db.QueryRow(ctx, `
				SELECT COALESCE(c.payme_merchant_id, ''), COALESCE(c.payme_secret_key, '')
				FROM payment_orders po
				JOIN clubs c ON c.id = po.club_id
				WHERE po.provider = 'payme' AND po.provider_payment_id = $1
			`, params.ID).Scan(&credentials.MerchantID, &credentials.SecretKey)
			if err == nil {
				credentials.MerchantID = defaultString(credentials.MerchantID, s.cfg.PaymeMerchantID)
				credentials.SecretKey = defaultString(credentials.SecretKey, s.cfg.PaymeSecretKey)
				return credentials, nil
			}
		}
	}
	return paymeAuthCredentials{MerchantID: s.cfg.PaymeMerchantID, SecretKey: s.cfg.PaymeSecretKey}, nil
}

func (s *Server) verifyPaymeAuth(ctx context.Context, r *http.Request, credentials paymeAuthCredentials) bool {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(strings.ToLower(header), "basic ") {
		return strings.TrimSpace(credentials.SecretKey) == "" && !strings.EqualFold(s.cfg.AppEnv, "production")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[6:]))
	if err != nil {
		return false
	}
	login, password, ok := strings.Cut(string(decoded), ":")
	login = strings.TrimSpace(login)
	if !ok || login == "" {
		return false
	}
	if paymeCredentialMatches(credentials, login, password) {
		return true
	}
	if paymeCredentialMatches(paymeAuthCredentials{MerchantID: s.cfg.PaymeMerchantID, SecretKey: s.cfg.PaymeSecretKey}, login, password) {
		return true
	}

	rows, err := s.db.Query(ctx, `
		SELECT COALESCE(payme_merchant_id, ''), COALESCE(payme_secret_key, '')
		FROM clubs
		WHERE status = 'active' AND COALESCE(payme_secret_key, '') <> ''
	`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var candidate paymeAuthCredentials
		if err := rows.Scan(&candidate.MerchantID, &candidate.SecretKey); err == nil && paymeCredentialMatches(candidate, login, password) {
			return true
		}
	}
	return false
}

func (s *Server) handleCoreEvent(w http.ResponseWriter, r *http.Request) {
	if !s.requireCore(w, r) {
		return
	}
	var req coreEventRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	result, status, err := s.processCoreEvent(r.Context(), req)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	s.syncAfterCoreEvent(req)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleCoreWSEvent(ctx context.Context, event core.EventMessage) error {
	_, _, err := s.processCoreEvent(ctx, coreEventRequest{
		EventID:       event.EventID,
		EventType:     event.Name,
		ClubID:        event.ClubID,
		ExternalPCID:  event.ExternalPCID,
		CoreSessionID: event.CoreSessionID,
		GrantID:       event.GrantID,
		OccurredAt:    event.TS,
		Payload:       event.Payload,
	})
	if err == nil {
		s.syncAfterCoreEvent(coreEventRequest{
			EventID:       event.EventID,
			EventType:     event.Name,
			ClubID:        event.ClubID,
			ExternalPCID:  event.ExternalPCID,
			CoreSessionID: event.CoreSessionID,
			GrantID:       event.GrantID,
			OccurredAt:    event.TS,
			Payload:       event.Payload,
		})
	}
	return err
}

// A newly connected Agent is immediately useful to a player, so waiting for
// the background edge interval leaves the public QR briefly reporting a false
// "offline" state. Push presence-changing events as soon as they are accepted.
// The mutex in syncEdgeOnce keeps this from racing the regular edge loop.
func (s *Server) syncAfterCoreEvent(event coreEventRequest) {
	event.EventType = normalizeCoreEventType(event.EventType)
	switch event.EventType {
	case "agent_online", "agent_offline", "pc_status_changed", "heartbeat", "session_started", "session_extended", "session_ended":
	default:
		return
	}
	// The primary Controller is the only node that publishes a snapshot. The
	// Manager intentionally consumes that snapshot read-only: otherwise its
	// cached "offline" value can race a live Agent and overwrite the Cloud
	// status back to offline.
	if s.managerNodeMode() {
		go s.forwardManagerCoreEvent(event)
		if event.EventType == "agent_online" || event.EventType == "heartbeat" {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_ = s.syncEdgeOnce(ctx)
			}()
		}
		return
	}
	if !s.edgeNodeMode() {
		return
	}
	go s.forwardEdgeCoreEvent(event)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.syncEdgeOnce(ctx)
	}()
}

// forwardEdgeCoreEvent carries the Agent connection identity to Cloud. The
// regular edge snapshot remains useful for configuration reconciliation, but
// cannot prove which Controller currently owns a particular WebSocket.
func (s *Server) forwardEdgeCoreEvent(event coreEventRequest) {
	if !s.edgeNodeMode() || strings.TrimSpace(s.cfg.CloudBaseURL) == "" || strings.TrimSpace(s.cfg.EdgeClubID) == "" {
		return
	}
	if event.EventID == "" {
		event.EventID = "edge_" + randomHex(12)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = s.postCloudJSON(ctx, "/api/edge/events", edgeEventBatch{
		ClubID: strings.TrimSpace(s.cfg.EdgeClubID),
		Events: []edgeEvent{{
			EventID:       "edge_" + event.EventID,
			Type:          event.EventType,
			ExternalPCID:  event.ExternalPCID,
			CoreSessionID: event.CoreSessionID,
			GrantID:       event.GrantID,
			OccurredAt:    defaultString(event.OccurredAt, time.Now().UTC().Format(time.RFC3339)),
			Payload:       event.Payload,
		}},
	}, nil)
}

// forwardManagerCoreEvent sends only state changes made by the LAN Agent. A
// Manager never publishes its full cached snapshot, because that cache can be
// stale; event forwarding lets Cloud reflect the actual command outcome.
func (s *Server) forwardManagerCoreEvent(event coreEventRequest) {
	if !s.managerNodeMode() || strings.TrimSpace(s.cfg.CloudBaseURL) == "" || strings.TrimSpace(s.cfg.EdgeClubID) == "" {
		return
	}
	payload := make(map[string]any, len(event.Payload)+1)
	for key, value := range event.Payload {
		payload[key] = value
	}
	eventType := event.EventType
	if eventType == "agent_offline" {
		eventType = "pc_status_changed"
		status := normalizeCoreStatus(defaultString(stringFromPayload(payload, "status"), stringFromPayload(payload, "pc_state")))
		if !isKnownPCStatus(status) && event.ExternalPCID != "" {
			_ = s.db.QueryRow(context.Background(), `SELECT status_cache FROM pc_refs WHERE external_pc_id = $1`, event.ExternalPCID).Scan(&status)
		}
		if isKnownPCStatus(status) {
			payload["status"] = status
		}
	}
	if event.EventID == "" {
		event.EventID = "manager_" + randomHex(12)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = s.postCloudJSON(ctx, "/api/edge/events", edgeEventBatch{
		ClubID: strings.TrimSpace(s.cfg.EdgeClubID),
		Events: []edgeEvent{{
			EventID:       "manager_" + event.EventID,
			Type:          eventType,
			ExternalPCID:  event.ExternalPCID,
			CoreSessionID: event.CoreSessionID,
			GrantID:       event.GrantID,
			OccurredAt:    defaultString(event.OccurredAt, time.Now().UTC().Format(time.RFC3339)),
			Payload:       payload,
		}},
	}, nil)
}

func (s *Server) processCoreEvent(ctx context.Context, req coreEventRequest) (map[string]any, int, error) {
	if req.Payload == nil {
		req.Payload = map[string]any{}
	}
	req.EventType = normalizeCoreEventType(req.EventType)
	if req.EventID == "" {
		req.EventID = "core_" + randomHex(12)
	}
	if req.EventType == "" {
		return nil, http.StatusBadRequest, fmt.Errorf("event_type is required")
	}
	req.ExternalPCID = defaultString(req.ExternalPCID, stringFromPayload(req.Payload, "external_pc_id"))
	req.CoreSessionID = defaultString(req.CoreSessionID, stringFromPayload(req.Payload, "core_session_id"))
	req.CoreSessionID = defaultString(req.CoreSessionID, stringFromPayload(req.Payload, "session_id"))
	req.GrantID = defaultString(req.GrantID, stringFromPayload(req.Payload, "grant_id"))

	occurredAt := parseOptionalTime(req.OccurredAt)
	payload, _ := json.Marshal(req.Payload)
	var eventRowID string
	err := s.db.QueryRow(ctx, `
		INSERT INTO core_events (event_id, event_type, club_id, external_pc_id, core_session_id, grant_id, payload, occurred_at)
		VALUES ($1, $2, NULLIF($3, '')::uuid, $4, $5, NULLIF($6, '')::uuid, $7, $8)
		ON CONFLICT (event_id) DO NOTHING
		RETURNING id
	`, req.EventID, req.EventType, req.ClubID, req.ExternalPCID, req.CoreSessionID, req.GrantID, payload, occurredAt).Scan(&eventRowID)
	if errors.Is(err, pgx.ErrNoRows) {
		return map[string]any{"success": true, "duplicate": true}, http.StatusOK, nil
	}
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	result := map[string]any{"success": true, "event_id": req.EventID}
	processStatus := "processed"
	switch req.EventType {
	case "pc_status_changed":
		status := normalizeCoreStatus(defaultString(stringFromPayload(req.Payload, "status"), stringFromPayload(req.Payload, "pc_state")))
		if req.ExternalPCID != "" && isKnownPCStatus(status) {
			_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = $1 WHERE external_pc_id = $2`, status, req.ExternalPCID)
		}
	case "agent_online":
		status := normalizeCoreStatus(defaultString(stringFromPayload(req.Payload, "status"), stringFromPayload(req.Payload, "pc_state")))
		if req.ExternalPCID != "" && isKnownPCStatus(status) {
			_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = $1 WHERE external_pc_id = $2`, status, req.ExternalPCID)
		} else if req.ExternalPCID != "" {
			_, err = s.db.Exec(ctx, `
				UPDATE pc_refs
				SET status_cache = CASE WHEN status_cache IN ('offline', 'unknown') THEN 'available' ELSE status_cache END
				WHERE external_pc_id = $1
			`, req.ExternalPCID)
		}
		// The WebSocket agent_online contract has no state field.  Ask the
		// connected Agent for its real state after this event returns instead of
		// preserving an old "sleeping" cache value from before a reboot.  This
		// must run asynchronously: the WebSocket read loop needs to remain free
		// to receive get_status' command result.
		if req.ExternalPCID != "" {
			go s.refreshConnectedPCStatus(req.ExternalPCID)
		}
	case "agent_offline", "controller_offline":
		if req.ExternalPCID != "" {
			_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = 'offline' WHERE external_pc_id = $1`, req.ExternalPCID)
		}
	case "session_started":
		endsAt := parseOptionalTime(defaultString(stringFromPayload(req.Payload, "ends_at"), stringFromPayload(req.Payload, "planned_ends_at")))
		_, err = s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'accepted',
			    core_session_id = COALESCE(NULLIF($1, ''), core_session_id),
			    accepted_at = COALESCE($2, now()),
			    planned_ends_at = COALESCE($3, planned_ends_at),
			    last_error = NULL
			WHERE id = NULLIF($4, '')::uuid
		`, req.CoreSessionID, occurredAt, endsAt, req.GrantID)
		if err == nil && req.ExternalPCID != "" {
			_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = 'occupied' WHERE external_pc_id = $1`, req.ExternalPCID)
		}
	case "session_extended":
		endsAt := parseOptionalTime(defaultString(stringFromPayload(req.Payload, "new_ends_at"), defaultString(stringFromPayload(req.Payload, "ends_at"), stringFromPayload(req.Payload, "planned_ends_at"))))
		_, err = s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET core_session_id = COALESCE(NULLIF($1, ''), core_session_id),
			    planned_ends_at = COALESCE($2, planned_ends_at),
			    last_error = NULL
			WHERE id = NULLIF($3, '')::uuid OR core_session_id = $4
		`, req.CoreSessionID, endsAt, req.GrantID, req.CoreSessionID)
		if err == nil && req.ExternalPCID != "" {
			_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = 'occupied' WHERE external_pc_id = $1`, req.ExternalPCID)
		}
	case "session_ended":
		grantID := ""
		if req.CoreSessionID != "" {
			_ = s.db.QueryRow(ctx, `
				SELECT id
				FROM game_access_grants
				WHERE core_session_id = $1 AND parent_grant_id IS NULL AND status = 'accepted'
				ORDER BY accepted_at DESC NULLS LAST, created_at DESC
				LIMIT 1
			`, req.CoreSessionID).Scan(&grantID)
		}
		if grantID == "" && req.GrantID != "" {
			_ = s.db.QueryRow(ctx, `
				SELECT COALESCE(parent_grant_id, id)::text
				FROM game_access_grants
				WHERE id = $1
			`, req.GrantID).Scan(&grantID)
		}
		remainingSeconds := intFromPayload(req.Payload, "remaining_seconds")
		if remainingSeconds <= 0 {
			remainingSeconds = intFromPayload(req.Payload, "remaining_minutes") * 60
		}
		reason := defaultString(stringFromPayload(req.Payload, "reason"), "core_event")
		// Older Agent builds can omit remaining_seconds on a manual end event.
		// Do not erase a player's balance in that case: the accepted grant's
		// planned end is the authoritative fallback. A time-expired event keeps
		// its explicit zero remainder.
		if remainingSeconds <= 0 && sessionEndMayHaveRemainder(reason) {
			remainingSeconds = s.remainingSecondsForAcceptedGrant(ctx, grantID)
		}
		result, err = s.finishGrant(ctx, grantID, reason, remainingSeconds)
	case "session_failed", "command_failed":
		message := defaultString(stringFromPayload(req.Payload, "message"), "core command failed")
		_, err = s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'start_failed', last_error = $1
			WHERE id = NULLIF($2, '')::uuid OR core_session_id = $3
		`, message, req.GrantID, req.CoreSessionID)
	case "heartbeat":
		// A heartbeat is not merely diagnostic: it is the authoritative live
		// state sent by a connected Agent. In particular, Windows can reject or
		// immediately resume a sleep request (common on VMs). Without accepting
		// this state, a prior "sleeping" command remained stuck in the Manager
		// even though the Agent was visibly online and available.
		status := normalizeCoreStatus(defaultString(stringFromPayload(req.Payload, "status"), stringFromPayload(req.Payload, "pc_state")))
		if req.ExternalPCID != "" && isKnownPCStatus(status) {
			_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = $1 WHERE external_pc_id = $2`, status, req.ExternalPCID)
		} else {
			processStatus = "ignored"
		}
	case "time_low":
		processStatus = "ignored"
	default:
		processStatus = "ignored"
	}
	if err != nil {
		processStatus = "failed"
		_, _ = s.db.Exec(ctx, `UPDATE core_events SET status = $1, processed_at = now() WHERE id = $2`, processStatus, eventRowID)
		return nil, http.StatusBadRequest, err
	}
	_, _ = s.db.Exec(ctx, `UPDATE core_events SET status = $1, processed_at = now() WHERE id = $2`, processStatus, eventRowID)
	return result, http.StatusOK, nil
}

func (s *Server) handleCoreBootstrap(w http.ResponseWriter, r *http.Request) {
	if !s.requireCore(w, r) {
		return
	}
	externalPCID := strings.TrimSpace(r.URL.Query().Get("external_pc_id"))
	if externalPCID == "" {
		externalPCID = strings.TrimSpace(r.URL.Query().Get("pc_id"))
	}
	// Keep the kiosk view correct even if a periodic cleanup job was delayed.
	// Once the 15 minute arrival window passes the static payment screen is
	// allowed to return immediately.
	_, _ = s.db.Exec(r.Context(), `UPDATE mobile_reservations
SET status='expired',updated_at=now()
WHERE status IN ('confirmed','checked_in','started') AND starts_at + interval '15 minutes' < now()`)
	s.resolveCompletedReservations(r.Context())
	clubIDFilter := strings.TrimSpace(r.URL.Query().Get("club_id"))
	if externalPCID == "" {
		writeError(w, http.StatusBadRequest, "external_pc_id is required")
		return
	}

	var row struct {
		ClubID                string
		ClubName              string
		ClubSlug              *string
		ClubTimezone          string
		PCID                  string
		ExternalPCID          string
		Number                int
		Label                 string
		Status                string
		ZoneID                string
		ZoneName              string
		HourlyPriceTiyin      int64
		ZoneStatus            string
		QRToken               string
		PrimaryControllerURL  string
		FallbackControllerURL string
	}
	err := s.db.QueryRow(r.Context(), `
		SELECT c.id, c.name, c.slug, c.timezone, p.id, p.external_pc_id, p.number, p.label, p.status_cache,
		       z.id, z.name, z.hourly_price_tiyin, z.status, COALESCE(q.public_token, ''),
		       COALESCE(p.agent_primary_controller_url, ''), COALESCE(p.agent_fallback_controller_url, '')
		FROM pc_refs p
		JOIN clubs c ON c.id = p.club_id
		JOIN zones z ON z.id = p.zone_id
		LEFT JOIN qr_codes q ON q.pc_ref_id = p.id AND q.status = 'active' AND q.type = 'static_pc'
		WHERE p.external_pc_id = $1
		  AND p.status_cache <> 'deleted'
		  AND c.status = 'active'
		  AND z.status <> 'deleted'
		  AND (NULLIF($2, '')::uuid IS NULL OR c.id = NULLIF($2, '')::uuid)
		ORDER BY q.created_at DESC NULLS LAST, p.created_at DESC
		LIMIT 1
	`, externalPCID, clubIDFilter).Scan(
		&row.ClubID, &row.ClubName, &row.ClubSlug, &row.ClubTimezone, &row.PCID, &row.ExternalPCID, &row.Number, &row.Label, &row.Status,
		&row.ZoneID, &row.ZoneName, &row.HourlyPriceTiyin, &row.ZoneStatus, &row.QRToken,
		&row.PrimaryControllerURL, &row.FallbackControllerURL,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	tariffRows, err := s.db.Query(r.Context(), `
		SELECT id, name, duration_minutes, price_tiyin
		FROM tariff_blocks
		WHERE club_id = $1 AND zone_id = $2 AND status = 'active'
		ORDER BY sort_order, duration_minutes
	`, row.ClubID, row.ZoneID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tariffRows.Close()
	packages := make([]map[string]any, 0)
	for tariffRows.Next() {
		var id, name string
		var duration int
		var price int64
		if err := tariffRows.Scan(&id, &name, &duration, &price); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		packages = append(packages, map[string]any{
			"id": id, "name": name, "duration_minutes": duration, "duration_seconds": duration * 60,
			"price_tiyin": price, "price_uzs": price / 100,
		})
	}

	qrURL := ""
	if row.QRToken != "" {
		qrURL = s.staticPCQRCodeURL(row.QRToken)
	}
	var reservation struct {
		StartsAt        time.Time
		CheckinDeadline time.Time
	}
	err = s.db.QueryRow(r.Context(), `SELECT starts_at,starts_at + interval '15 minutes'
FROM mobile_reservations
WHERE pc_ref_id=$1::uuid AND status IN ('confirmed','checked_in')
  AND starts_at - interval '15 minutes' <= now()
  AND starts_at + interval '15 minutes' >= now()
  AND NOT EXISTS (
    SELECT 1 FROM game_access_grants g
    WHERE g.pc_ref_id=mobile_reservations.pc_ref_id
      AND g.player_id=mobile_reservations.player_id
      AND g.status='accepted'
  )
ORDER BY starts_at ASC LIMIT 1`, row.PCID).Scan(&reservation.StartsAt, &reservation.CheckinDeadline)
	reservationActive := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server_time":    time.Now().UTC().Format(time.RFC3339),
		"config_version": "mvp-core-agent-v1",
		"club": map[string]any{
			"id": row.ClubID, "name": row.ClubName, "slug": row.ClubSlug, "timezone": row.ClubTimezone,
		},
		"pc": map[string]any{
			"id": row.PCID, "external_pc_id": row.ExternalPCID, "number": row.Number, "label": row.Label, "status": row.Status,
		},
		"zone": map[string]any{
			"id": row.ZoneID, "name": row.ZoneName, "status": row.ZoneStatus,
			"hourly_price_tiyin": row.HourlyPriceTiyin, "hourly_price_uzs": row.HourlyPriceTiyin / 100,
		},
		"packages": packages,
		"qr_url":   qrURL,
		// Route information is never public: this endpoint requires the Agent token
		// and returns the pair only for the authenticated PC. It lets a safe Agent
		// update adopt the primary/Manager pair without a manual reinstallation.
		"controller_routes": map[string]any{
			"primary_controller_url":  row.PrimaryControllerURL,
			"fallback_controller_url": row.FallbackControllerURL,
		},
		"reservation": func() any {
			if !reservationActive {
				return nil
			}
			return map[string]any{
				"starts_at":        reservation.StartsAt.UTC(),
				"checkin_deadline": reservation.CheckinDeadline.UTC(),
			}
		}(),
	})
}

func (s *Server) handleEdgeSnapshot(w http.ResponseWriter, r *http.Request) {
	authorizedClubID, ok := s.requireEdge(w, r)
	if !ok {
		return
	}
	clubID := strings.TrimSpace(r.URL.Query().Get("club_id"))
	if clubID == "" {
		writeError(w, http.StatusBadRequest, "club_id is required")
		return
	}
	if authorizedClubID != "" && authorizedClubID != clubID {
		writeError(w, http.StatusForbidden, "controller is not authorized for this club")
		return
	}
	_ = s.controllerNodeForEdgeRequest(r.Context(), r, clubID)
	if err := s.expireElapsedGrants(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	snapshot, err := s.edgeSnapshotData(r.Context(), clubID, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (s *Server) handleEdgeEvents(w http.ResponseWriter, r *http.Request) {
	authorizedClubID, ok := s.requireEdge(w, r)
	if !ok {
		return
	}
	var req edgeEventBatch
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.ClubID == "" {
		writeError(w, http.StatusBadRequest, "club_id is required")
		return
	}
	if authorizedClubID != "" && authorizedClubID != req.ClubID {
		writeError(w, http.StatusForbidden, "controller is not authorized for this club")
		return
	}
	nodeID := s.controllerNodeForEdgeRequest(r.Context(), r, req.ClubID)
	processed := 0
	for _, event := range req.Events {
		if event.EventID == "" || event.Type == "" {
			continue
		}
		// A new agent_online from an enrolled node is the fencing point for
		// Controller failover. Once it changes the lease, late heartbeats and
		// session events from the former node are ignored instead of resurrecting
		// a stale status or finishing the wrong session.
		accepted, leaseErr := s.acceptControllerAgentEvent(r.Context(), req.ClubID, nodeID, event)
		if leaseErr != nil {
			writeError(w, http.StatusInternalServerError, leaseErr.Error())
			return
		}
		if !accepted {
			continue
		}
		// A snapshot is reconciliation input, not a historical event. Controllers
		// send the entire growing club history with a new ID every sync cycle;
		// archiving those payloads multiplies database size indefinitely. Apply
		// snapshots below without retaining a copy or even a per-cycle journal
		// row. Session, payment and presence events retain their existing journal.
		occurredAt := parseOptionalTime(event.OccurredAt)
		if event.Type != "edge_snapshot" {
			payload, _ := json.Marshal(event.Payload)
			_, err := s.db.Exec(r.Context(), `
				INSERT INTO core_events (event_id, event_type, club_id, external_pc_id, core_session_id, grant_id, payload, occurred_at, status, processed_at)
				VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')::uuid, $7, $8, 'processed', now())
				ON CONFLICT (event_id) DO NOTHING
			`, event.EventID, "edge_"+event.Type, req.ClubID, event.ExternalPCID, event.CoreSessionID, event.GrantID, payload, occurredAt)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		switch event.Type {
		case "edge_snapshot":
			// A returned primary can still hold an old database snapshot. Do not
			// let it overwrite the live state while an Agent lease belongs to a
			// Manager; configuration remains Cloud-owned and will reconcile when
			// the primary regains the Agent connection.
			if nodeID != "" {
				owned, _ := s.controllerOwnsActiveLease(r.Context(), req.ClubID, nodeID)
				if !owned {
					var anotherOwner bool
					_ = s.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM controller_agent_leases WHERE club_id=$1 AND node_id<>$2 AND lease_expires_at>now())`, req.ClubID, nodeID).Scan(&anotherOwner)
					if anotherOwner {
						processed++
						continue
					}
				}
			}
			if err := s.applyEdgeSnapshotData(r.Context(), req.ClubID, event.Payload); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			_, _ = s.db.Exec(r.Context(), `UPDATE clubs SET controller_synced_at=now() WHERE id=$1`, req.ClubID)
		case "voucher_redeemed":
			if event.CodeHash != "" {
				_, _ = s.db.Exec(r.Context(), `
					UPDATE vouchers
					SET status = 'redeemed', redeemed_at = COALESCE($2, now())
					WHERE club_id = $1 AND code_hash = $3 AND status = 'active'
				`, req.ClubID, occurredAt, event.CodeHash)
			}
		case "pc_status_changed":
			status := stringFromPayload(event.Payload, "status")
			if event.ExternalPCID != "" && isKnownPCStatus(status) {
				_, _ = s.db.Exec(r.Context(), `UPDATE pc_refs SET status_cache = $1 WHERE club_id = $2 AND external_pc_id = $3`, status, req.ClubID, event.ExternalPCID)
			}
		case "agent_online", "heartbeat":
			status := normalizeCoreStatus(defaultString(stringFromPayload(event.Payload, "status"), stringFromPayload(event.Payload, "pc_state")))
			if event.ExternalPCID != "" && isKnownPCStatus(status) {
				_, _ = s.db.Exec(r.Context(), `UPDATE pc_refs SET status_cache = $1 WHERE club_id = $2 AND external_pc_id = $3`, status, req.ClubID, event.ExternalPCID)
			} else if event.Type == "agent_online" && event.ExternalPCID != "" {
				_, _ = s.db.Exec(r.Context(), `UPDATE pc_refs SET status_cache = CASE WHEN status_cache IN ('offline','unknown') THEN 'available' ELSE status_cache END WHERE club_id=$1 AND external_pc_id=$2`, req.ClubID, event.ExternalPCID)
			}
		case "session_started", "session_extended", "session_ended":
			// A Manager owns the LAN Agent connection but intentionally does not
			// publish snapshots. Relay session events so Cloud remains the source
			// of truth for mobile and web session state.
			if _, _, err := s.processCoreEvent(r.Context(), coreEventRequest{
				EventID:       "edge_relay_" + event.EventID,
				EventType:     event.Type,
				ClubID:        req.ClubID,
				ExternalPCID:  event.ExternalPCID,
				CoreSessionID: event.CoreSessionID,
				GrantID:       event.GrantID,
				OccurredAt:    event.OccurredAt,
				Payload:       event.Payload,
			}); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		processed++
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "processed": processed})
}

func (s *Server) RunEdgeSync(ctx context.Context) {
	if !s.localNodeMode() {
		return
	}
	if strings.TrimSpace(s.cfg.CloudBaseURL) == "" || strings.TrimSpace(s.cfg.EdgeClubID) == "" {
		return
	}
	interval := time.Duration(s.cfg.EdgeSyncIntervalSeconds) * time.Second
	// The Controller is the only node that can address LAN Agents. Mobile end
	// and extension commands used to wait for the next two-second pull plus a
	// full push/pull round, which was visibly five seconds in practice. Keep
	// the local command loop at one second regardless of stale env files.
	if interval != time.Second {
		interval = time.Second
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			_ = s.syncEdgeOnce(ctx)
			timer.Reset(interval)
		}
	}
}

func (s *Server) syncEdgeOnce(ctx context.Context) error {
	s.edgeSyncMu.Lock()
	defer s.edgeSyncMu.Unlock()

	nodeID := s.edgeNodeID()
	clubID := strings.TrimSpace(s.cfg.EdgeClubID)
	// A brand new Controller has an empty database. Pull before the first push:
	// pushing first would either fail (no club) or risk making an empty node look
	// authoritative. Once the initial snapshot is present, regular outbox-style
	// push/pull reconciliation is safe and idempotent.
	var localClubExists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM clubs WHERE id = $1)`, clubID).Scan(&localClubExists); err != nil {
		return err
	}
	// A Manager is a read-only local cache for the club configuration. It must
	// pull from Cloud but never post its own full snapshot: PC presence belongs
	// to the current Agent owner, and a stale Manager snapshot must not win a
	// last-write-wins race against a live Agent.
	if s.managerNodeMode() {
		pullID, _ := s.startEdgeSyncRun(ctx, nodeID, clubID, "pull")
		var pulled map[string]any
		if err := s.getCloudJSON(ctx, "/api/edge/snapshot?club_id="+url.QueryEscape(clubID), &pulled); err != nil {
			s.finishEdgeSyncRun(ctx, pullID, "failed", "", err)
			return err
		}
		if err := s.applyEdgeSnapshotData(ctx, clubID, pulled); err != nil {
			s.finishEdgeSyncRun(ctx, pullID, "failed", "", err)
			return err
		}
		s.finishEdgeSyncRun(ctx, pullID, "success", "", nil)
		// Pull first so the local mapping is current, then consume only commands
		// targeted to this node. Once an Agent failed over here, the Manager can
		// also deliver an already-paid pending grant with Agent-side idempotency.
		s.processPendingEdgePCCommands(ctx, clubID)
		s.startPendingManagerEdgeGrants(ctx, clubID)
		s.scheduleOneAvailableAgentUpdate(ctx, clubID)
		return nil
	}
	if !localClubExists {
		pullID, _ := s.startEdgeSyncRun(ctx, nodeID, clubID, "initial_pull")
		var pulled map[string]any
		if err := s.getCloudJSON(ctx, "/api/edge/snapshot?club_id="+url.QueryEscape(clubID), &pulled); err != nil {
			s.finishEdgeSyncRun(ctx, pullID, "failed", "", err)
			return err
		}
		if err := s.applyEdgeSnapshotData(ctx, clubID, pulled); err != nil {
			s.finishEdgeSyncRun(ctx, pullID, "failed", "", err)
			return err
		}
		s.finishEdgeSyncRun(ctx, pullID, "success", "", nil)
		return nil
	}
	// A Manager queues PC control actions in Cloud.  Execute them here, on the
	// only Controller that owns the Agent WebSocket, before publishing the next
	// snapshot. This also makes the new state visible to the Manager in this
	// same synchronization pass.
	s.processPendingEdgePCCommands(ctx, clubID)
	runID, _ := s.startEdgeSyncRun(ctx, nodeID, clubID, "push")
	snapshot, err := s.edgeSnapshotData(ctx, clubID, true)
	if err != nil {
		s.finishEdgeSyncRun(ctx, runID, "failed", "", err)
		return err
	}
	eventID := fmt.Sprintf("%s_%s_%d", nodeID, clubID, time.Now().UnixNano())
	event := map[string]any{
		"club_id": clubID,
		"events": []map[string]any{{
			"event_id":    eventID,
			"type":        "edge_snapshot",
			"occurred_at": time.Now().UTC().Format(time.RFC3339),
			"payload":     snapshot,
		}},
	}
	if err := s.postCloudJSON(ctx, "/api/edge/events", event, nil); err != nil {
		s.finishEdgeSyncRun(ctx, runID, "failed", eventID, err)
		return err
	}
	s.finishEdgeSyncRun(ctx, runID, "success", eventID, nil)
	pullID, _ := s.startEdgeSyncRun(ctx, nodeID, clubID, "pull")
	var pulled map[string]any
	if err := s.getCloudJSON(ctx, "/api/edge/snapshot?club_id="+url.QueryEscape(clubID), &pulled); err != nil {
		s.finishEdgeSyncRun(ctx, pullID, "failed", "", err)
		return err
	}
	if err := s.applyEdgeSnapshotData(ctx, clubID, pulled); err != nil {
		s.finishEdgeSyncRun(ctx, pullID, "failed", "", err)
		return err
	}
	s.finishEdgeSyncRun(ctx, pullID, "success", "", nil)
	// Cloud owns payment acceptance, while Agents are reachable only through
	// this primary LAN Controller. Start newly pulled paid grants here rather
	// than making Cloud address an Agent WebSocket it cannot see.
	// A previous Controller build could start two paid grants for one PC while
	// recovering a payment. Reconcile that historical state before processing
	// new grants, preserving both purchases as time on the one real session.
	changed := s.reconcileDuplicateActiveEdgeGrants(ctx, clubID)
	if s.startPendingEdgeGrants(ctx, clubID) {
		changed = true
	}
	if s.startPendingEdgeExtensions(ctx, clubID) {
		changed = true
	}
	if changed {
		go func() {
			syncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = s.syncEdgeOnce(syncCtx)
		}()
	}
	s.scheduleOneAvailableAgentUpdate(ctx, clubID)
	return nil
}

// scheduleOneAvailableAgentUpdate rolls a club forward gently: one idle,
// connected Agent per edge synchronization. Local Controllers can retain
// legacy idle names such as "blocked", "offline" or "sleeping" after a
// restart. The Agent is the final authority and rejects occupied or frozen
// sessions, so every non-busy state is eligible for a safe canary attempt.
func (s *Server) scheduleOneAvailableAgentUpdate(ctx context.Context, clubID string) {
	if (!s.edgeNodeMode() && !s.cloudNodeMode() && !s.managerNodeMode()) || strings.TrimSpace(clubID) == "" {
		return
	}
	s.agentUpdateMu.Lock()
	update := s.agentUpdate
	s.agentUpdateMu.Unlock()
	if strings.TrimSpace(update.Version) == "" {
		return
	}
	rows, err := s.db.Query(ctx, `
		SELECT external_pc_id
		FROM pc_refs
		WHERE club_id = $1
		  AND COALESCE(status_cache, 'unknown') NOT IN ('occupied', 'frozen', 'deleted')
		ORDER BY created_at
	`, clubID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var externalPCID string
		if rows.Scan(&externalPCID) != nil || strings.TrimSpace(externalPCID) == "" {
			continue
		}
		if !s.autoUpdateAllowsAgent(clubID, externalPCID) {
			continue
		}
		s.agentUpdateMu.Lock()
		alreadyScheduled := s.agentUpdateScheduled[externalPCID] == update.Version
		s.agentUpdateMu.Unlock()
		if alreadyScheduled {
			continue
		}
		updateCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = s.dispatchAgentUpdate(updateCtx, externalPCID, update)
		cancel()
		if err != nil {
			// A previously installed Agent can still be connected to Cloud while
			// its local primary Controller route is stale. Ask Cloud to deliver the
			// same signed artifact over that existing authenticated socket. The
			// replacement rehydrates primary/Manager routes before it reconnects,
			// so this is a one-time self-healing bridge, not a second controller.
			if errors.Is(err, core.ErrAgentOffline) && s.edgeNodeMode() {
				relayCtx, relayCancel := context.WithTimeout(ctx, 20*time.Second)
				relayErr := s.requestCloudAgentUpdate(relayCtx, clubID, externalPCID, update)
				relayCancel()
				if relayErr == nil {
					fmt.Printf("update_event component=agent action=scheduled version=%s club_id=%s external_pc_id=%s ring=%s channel=cloud_recovery\n", update.Version, clubID, externalPCID, s.cfg.AutoUpdateRing)
					s.agentUpdateMu.Lock()
					s.agentUpdateScheduled[externalPCID] = update.Version
					s.agentUpdateLast = fmt.Sprintf("scheduled %s through Cloud recovery for %s", update.Version, externalPCID)
					s.agentUpdateMu.Unlock()
					return
				}
				err = fmt.Errorf("local delivery: %w; cloud recovery: %v", err, relayErr)
			}
			fmt.Printf("update_event component=agent action=deferred version=%s club_id=%s external_pc_id=%s reason=%q\n", update.Version, clubID, externalPCID, err.Error())
			s.agentUpdateMu.Lock()
			s.agentUpdateLast = fmt.Sprintf("deferred %s for %s: %s", update.Version, externalPCID, err)
			s.agentUpdateMu.Unlock()
			// Pre-auto-update Agents report an unknown command as invalid_state.
			// Remember that one bootstrap exception instead of sending it the same
			// unsupported command on every two-second edge sync. A manual
			// transition install is required only for that legacy build.
			if strings.HasPrefix(err.Error(), "invalid_state:") {
				s.agentUpdateMu.Lock()
				s.agentUpdateScheduled[externalPCID] = update.Version
				s.agentUpdateMu.Unlock()
			}
			continue
		}
		// This is intentionally structured: it is collected by the existing
		// Controller logs and gives the rollout dashboard a stable event to
		// aggregate by version, club and PC.
		fmt.Printf("update_event component=agent action=scheduled version=%s club_id=%s external_pc_id=%s ring=%s\n", update.Version, clubID, externalPCID, s.cfg.AutoUpdateRing)
		s.agentUpdateMu.Lock()
		s.agentUpdateScheduled[externalPCID] = update.Version
		s.agentUpdateLast = fmt.Sprintf("scheduled %s directly for %s", update.Version, externalPCID)
		s.agentUpdateMu.Unlock()
		return
	}
	// A freshly recovered legacy Controller can have no local PC snapshot yet,
	// while its explicit canary PC is already connected to Cloud. Do not wait
	// for the next cloud pull: use that bounded recovery route directly.
	if s.edgeNodeMode() {
		for _, externalPCID := range s.cfg.AutoUpdateCanaryPCIDs {
			externalPCID = strings.TrimSpace(externalPCID)
			if externalPCID == "" || !s.autoUpdateAllowsAgent(clubID, externalPCID) {
				continue
			}
			relayCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := s.requestCloudAgentUpdate(relayCtx, clubID, externalPCID, update)
			cancel()
			s.agentUpdateMu.Lock()
			if err == nil {
				s.agentUpdateScheduled[externalPCID] = update.Version
				s.agentUpdateLast = fmt.Sprintf("scheduled %s through Cloud recovery for %s", update.Version, externalPCID)
			} else {
				s.agentUpdateLast = fmt.Sprintf("deferred %s for %s: %s", update.Version, externalPCID, err)
			}
			s.agentUpdateMu.Unlock()
			return
		}
	}
}

func (s *Server) autoUpdateAllowsAgent(clubID, externalPCID string) bool {
	switch strings.ToLower(strings.TrimSpace(s.cfg.AutoUpdateRing)) {
	case "all":
		return true
	case "selected":
		return containsUpdateID(s.cfg.AutoUpdateSelectedClubIDs, clubID)
	case "pilot":
		return containsUpdateID(s.cfg.AutoUpdatePilotClubIDs, clubID)
	case "canary":
		// A Controller enrolled into the canary ring is itself an explicit
		// rollout target.  Its idle Agents must follow the same ring; otherwise
		// fresh Controller installs update successfully but can never deliver
		// the first Agent release until somebody adds every PC ID by hand.
		return containsUpdateID(s.cfg.AutoUpdateCanaryPCIDs, externalPCID) ||
			containsUpdateID(s.cfg.AutoUpdateCanaryNodeIDs, s.cfg.EdgeNodeID)
	default:
		return false
	}
}

func containsUpdateID(values []string, value string) bool {
	for _, candidate := range values {
		if strings.EqualFold(strings.TrimSpace(candidate), strings.TrimSpace(value)) {
			return true
		}
	}
	return false
}

// ScheduleAvailableAgentUpdates rolls a direct-cloud club or the active Manager
// forward after a release discovery. A club receives at most one update command
// per check; busy Agents reject the command and are retried on the next check.
// Local edge nodes keep calling scheduleOneAvailableAgentUpdate after sync.
func (s *Server) ScheduleAvailableAgentUpdates(ctx context.Context) {
	if s.managerNodeMode() || s.edgeNodeMode() {
		// A local Controller knows its enrolled club and owns its LAN Agent
		// socket. Schedule immediately after release discovery; Cloud sync is
		// not a prerequisite for an already connected, idle canary.
		s.scheduleOneAvailableAgentUpdate(ctx, s.cfg.EdgeClubID)
		return
	}
	if !s.cloudNodeMode() {
		return
	}
	rows, err := s.db.Query(ctx, `
		SELECT DISTINCT club_id::text
		FROM pc_refs
		WHERE status_cache = 'available'
		ORDER BY club_id
	`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var clubID string
		if rows.Scan(&clubID) == nil {
			s.scheduleOneAvailableAgentUpdate(ctx, clubID)
		}
	}
}

// startPendingEdgeGrants executes Cloud-approved access grants on the one node
// that can actually reach an Agent: the primary Controller in the club LAN.
// Cloud intentionally leaves these grants pending, then the normal pull/push
// reconciliation makes command delivery durable across temporary outages.
func (s *Server) startPendingEdgeGrants(ctx context.Context, clubID string) bool {
	if (!s.edgeNodeMode() && !s.managerNodeMode()) || strings.TrimSpace(clubID) == "" {
		return false
	}
	rows, err := s.db.Query(ctx, `
		SELECT g.id, g.pc_ref_id, p.external_pc_id, g.duration_minutes, g.duration_seconds,
		       COALESCE(g.payment_order_id::text, ''), COALESCE(g.player_id::text, '')
		FROM game_access_grants g
		JOIN pc_refs p ON p.id = g.pc_ref_id
		WHERE g.club_id = $1
		  AND g.parent_grant_id IS NULL
		  AND (
		    g.status = 'pending'
		    OR (g.status = 'start_failed' AND (
		      COALESCE(g.last_error, '') ILIKE '%agent offline%'
		      OR COALESCE(g.last_error, '') ILIKE '%agent_offline%'
		    ))
		  )
		  AND p.status_cache IN ('available', 'sleeping')
		ORDER BY g.created_at
		LIMIT 20
	`, clubID)
	if err != nil {
		return false
	}
	defer rows.Close()

	started := false
	activeByPC := make(map[string]activeGrantRow)
	for rows.Next() {
		var grantID, pcID, externalPCID, paymentOrderID, playerID string
		var durationMinutes, durationSeconds int
		if err := rows.Scan(&grantID, &pcID, &externalPCID, &durationMinutes, &durationSeconds, &paymentOrderID, &playerID); err != nil {
			continue
		}
		if durationSeconds <= 0 {
			durationSeconds = durationMinutes * 60
		}
		if durationSeconds <= 0 {
			_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET status = 'start_failed', last_error = 'invalid access duration' WHERE id = $1`, grantID)
			continue
		}

		// A Cloud payment can arrive while an older offline payment is being
		// recovered. Never send two start_session commands to the same Agent:
		// the later paid grant becomes an extension of the first session.
		active, found := activeByPC[pcID]
		if !found {
			var lookupErr error
			active, found, lookupErr = activeGrantForPC(ctx, s.db, pcID)
			if lookupErr != nil {
				continue
			}
		}
		if found {
			if err := s.mergeGrantIntoActiveSession(ctx, grantID, active, clubID, pcID, externalPCID, durationSeconds, paymentOrderID); err == nil {
				started = true
			}
			continue
		}
		// A player can move to another PC from the mobile app, but must never
		// keep two live sessions. Finish the old Agent session first;
		// finishGrant returns its unused time to the same profile balance.
		if err := s.handoffPlayerSession(ctx, playerID, pcID); err != nil {
			_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET last_error = $1 WHERE id = $2`, err.Error(), grantID)
			continue
		}

		var extendToken string
		_ = s.db.QueryRow(ctx, `
			SELECT public_token
			FROM qr_codes
			WHERE session_grant_id = $1 AND type = 'session_extend' AND status = 'active'
			ORDER BY created_at DESC
			LIMIT 1
		`, grantID).Scan(&extendToken)
		extendURL := ""
		if extendToken != "" {
			extendURL = strings.TrimRight(s.cfg.FrontendBaseURL, "/") + "/qr/" + extendToken
		}

		result, err := s.core.StartSession(ctx, core.StartSessionCommand{
			RequestID:       "start_" + grantID,
			GrantID:         grantID,
			ClubID:          clubID,
			PCID:            pcID,
			PCExternalID:    externalPCID,
			DurationSeconds: durationSeconds,
			DurationMinutes: secondsToMinutesCeil(durationSeconds),
			GraceSeconds:    s.cfg.SessionGraceSeconds,
			Source:          "online_payment",
			PaymentOrderID:  paymentOrderID,
			ExtendURL:       extendURL,
			CreatedAt:       time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET status = 'start_failed', last_error = $1 WHERE id = $2`, err.Error(), grantID)
			continue
		}
		coreSessionID := result.CoreSessionID
		if coreSessionID == "" {
			coreSessionID = "core-session-" + grantID
		}
		plannedEndsAt := result.EndsAt
		if plannedEndsAt == nil {
			endsAt := time.Now().UTC().Add(time.Duration(durationSeconds) * time.Second)
			plannedEndsAt = &endsAt
		}
		graceEndsAt := plannedEndsAt.Add(s.sessionGraceDuration())
		if _, err := s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'accepted', core_session_id = $1, accepted_at = now(), planned_ends_at = $2, grace_ends_at = $3, last_error = NULL
			WHERE id = $4
		`, coreSessionID, plannedEndsAt, graceEndsAt, grantID); err != nil {
			continue
		}
		// Paid checkouts reach this point on the Controller (rather than through
		// redeemPlayerBalanceToPC), so consume the owner's current reservation
		// here too. This is intentionally idempotent for grants that were already
		// marked started by Cloud before they arrived at the LAN Controller.
		if playerID != "" {
			_, _ = s.db.Exec(ctx, `
				UPDATE mobile_reservations
				SET status='started', updated_at=now()
				WHERE pc_ref_id=$1::uuid AND player_id=$2::uuid
				  AND status IN ('confirmed','checked_in')
				  AND starts_at-interval '15 minutes'<=now()
				  AND starts_at+interval '15 minutes'>=now()
			`, pcID, playerID)
		}
		s.updateSessionExtendQRExpiry(ctx, grantID, graceEndsAt)
		_, _ = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = 'occupied' WHERE id = $1`, pcID)
		activeByPC[pcID] = activeGrantRow{ID: grantID, CoreSessionID: coreSessionID, PlannedEndsAt: plannedEndsAt, DurationMinutes: secondsToMinutesCeil(durationSeconds), DurationSeconds: durationSeconds}
		started = true
	}
	return started
}

// A standby Manager must never write start_failed for every pending purchase
// while it has no Agent socket. It only enters the normal idempotent grant
// delivery path after the Agent has actually reconnected to it.
func (s *Server) startPendingManagerEdgeGrants(ctx context.Context, clubID string) bool {
	if !s.managerNodeMode() {
		return false
	}
	inspector, ok := s.core.(core.AgentConnectionInspector)
	if !ok {
		return false
	}
	rows, err := s.db.Query(ctx, `SELECT external_pc_id FROM pc_refs WHERE club_id = $1`, clubID)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var externalPCID string
		if rows.Scan(&externalPCID) == nil && inspector.HasConnectedAgent(externalPCID) {
			started := s.startPendingEdgeGrants(ctx, clubID)
			return s.startPendingEdgeExtensions(ctx, clubID) || started
		}
	}
	return false
}

// startPendingEdgeExtensions completes child grants created by Cloud for a
// paid extension or use of an existing balance. The Controller is the only
// process that can deliver this command to the LAN Agent.
func (s *Server) startPendingEdgeExtensions(ctx context.Context, clubID string) bool {
	if (!s.edgeNodeMode() && !s.managerNodeMode()) || strings.TrimSpace(clubID) == "" {
		return false
	}
	rows, err := s.db.Query(ctx, `
		SELECT child.id::text, parent.id::text, parent.core_session_id, child.pc_ref_id::text,
		       pc.external_pc_id, child.duration_seconds, COALESCE(child.payment_order_id::text, ''), child.source
		FROM game_access_grants child
		JOIN game_access_grants parent ON parent.id=child.parent_grant_id
		JOIN pc_refs pc ON pc.id=child.pc_ref_id
		WHERE child.club_id=$1 AND child.status='pending' AND parent.status='accepted'
		  AND COALESCE(parent.core_session_id, '')<>'' AND child.duration_seconds>0
		ORDER BY child.created_at
		LIMIT 20
	`, clubID)
	if err != nil {
		return false
	}
	defer rows.Close()
	changed := false
	for rows.Next() {
		var childID, parentID, coreSessionID, pcID, externalPCID, paymentOrderID, source string
		var seconds int
		if err := rows.Scan(&childID, &parentID, &coreSessionID, &pcID, &externalPCID, &seconds, &paymentOrderID, &source); err != nil {
			continue
		}
		if err := s.extendGrantSession(ctx, childID, parentID, coreSessionID, clubID, pcID, externalPCID, seconds, defaultString(source, "online_payment"), paymentOrderID, ""); err == nil {
			changed = true
		}
	}
	return changed
}

// handoffPlayerSession closes every other active root session for a player in
// this club before the Controller starts a new one. It is called from the
// primary Controller's serialized edge-sync loop, so two pending purchases
// cannot race each other into separate live Agent sessions.
func (s *Server) handoffPlayerSession(ctx context.Context, playerID, targetPCID string) error {
	if strings.TrimSpace(playerID) == "" {
		return nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT g.id, COALESCE(g.core_session_id, ''), p.external_pc_id
		FROM game_access_grants g
		JOIN pc_refs p ON p.id = g.pc_ref_id
		LEFT JOIN payment_orders po ON po.id = g.payment_order_id
		WHERE COALESCE(g.player_id, po.player_id) = $1
		  AND g.pc_ref_id <> $2
		  AND g.parent_grant_id IS NULL
		  AND g.status = 'accepted'
		  AND COALESCE(
			g.grace_ends_at,
			g.planned_ends_at,
			g.accepted_at + make_interval(secs => g.duration_seconds),
			g.accepted_at + make_interval(mins => g.duration_minutes)
		  ) > now()
		ORDER BY g.accepted_at DESC NULLS LAST, g.created_at DESC
	`, playerID, targetPCID)
	if err != nil {
		return err
	}
	defer rows.Close()

	type activePlayerSession struct{ grantID, coreSessionID, externalPCID string }
	var sessions []activePlayerSession
	for rows.Next() {
		var session activePlayerSession
		if err := rows.Scan(&session.grantID, &session.coreSessionID, &session.externalPCID); err != nil {
			return err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, session := range sessions {
		if session.coreSessionID == "" {
			return fmt.Errorf("active player session is missing core_session_id")
		}
		remaining := s.remainingSecondsForAcceptedGrant(ctx, session.grantID)
		result, err := s.core.EndSession(ctx, session.coreSessionID, core.EndSessionCommand{
			RequestID:    "switch_pc_" + session.grantID + "_" + randomHex(4),
			ExternalPCID: session.externalPCID,
			Reason:       "CLIENT_LEFT",
			EndedBy:      map[string]string{"type": "player", "id": playerID},
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		})
		if err != nil {
			return fmt.Errorf("could not close the previous player session: %w", err)
		}
		remaining = boundedSessionRemainder(remaining, result.RemainingSeconds)
		if _, err := s.finishGrant(ctx, session.grantID, "player_switched_pc", remaining); err != nil {
			return err
		}
	}
	return nil
}

// mergeGrantIntoActiveSession converts another paid root grant into an
// extension. It is used only on the primary Controller, which owns the live
// Agent connection and therefore serializes commands through edgeSyncMu.
func (s *Server) mergeGrantIntoActiveSession(ctx context.Context, grantID string, active activeGrantRow, clubID, pcID, externalPCID string, durationSeconds int, paymentOrderID string) error {
	if active.ID == "" || active.CoreSessionID == "" {
		return fmt.Errorf("active session is missing core_session_id")
	}
	commandTag, err := s.db.Exec(ctx, `
		UPDATE game_access_grants
		SET status = 'pending', parent_grant_id = $2, core_session_id = $3, last_error = NULL
		WHERE id = $1 AND parent_grant_id IS NULL
	`, grantID, active.ID, active.CoreSessionID)
	if err != nil {
		return err
	}
	if commandTag.RowsAffected() == 0 {
		return nil
	}
	if err := s.extendGrantSession(ctx, grantID, active.ID, active.CoreSessionID, clubID, pcID, externalPCID, durationSeconds, "online_payment", paymentOrderID, ""); err != nil {
		// The command did not reach the Agent. Put the grant back into the
		// root pending queue so the next edge pull can retry it instead of
		// stranding a paid purchase as an unstartable child grant.
		_, _ = s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'pending', parent_grant_id = NULL, core_session_id = NULL
			WHERE id = $1 AND status = 'pending'
		`, grantID)
		return err
	}
	return nil
}

// reconcileDuplicateActiveEdgeGrants repairs grants produced by older
// Controllers. The Agent's latest session_started event identifies the session
// that is actually running; every other paid root grant is merged into it.
func (s *Server) reconcileDuplicateActiveEdgeGrants(ctx context.Context, clubID string) bool {
	if !s.edgeNodeMode() || strings.TrimSpace(clubID) == "" {
		return false
	}
	pcs, err := s.db.Query(ctx, `
		SELECT p.id, p.external_pc_id
		FROM pc_refs p
		JOIN game_access_grants g ON g.pc_ref_id = p.id
		WHERE p.club_id = $1
		  AND g.parent_grant_id IS NULL
		  AND g.status = 'accepted'
		  AND COALESCE(g.grace_ends_at, g.planned_ends_at, g.accepted_at + make_interval(secs => g.duration_seconds), now()) > now()
		GROUP BY p.id, p.external_pc_id
		HAVING COUNT(*) > 1
	`, clubID)
	if err != nil {
		return false
	}
	type duplicatePC struct {
		id         string
		externalID string
	}
	var duplicatePCs []duplicatePC
	for pcs.Next() {
		var pc duplicatePC
		if err := pcs.Scan(&pc.id, &pc.externalID); err == nil {
			duplicatePCs = append(duplicatePCs, pc)
		}
	}
	pcs.Close()

	changed := false
	for _, pc := range duplicatePCs {
		pcID, externalPCID := pc.id, pc.externalID
		var liveCoreSessionID string
		_ = s.db.QueryRow(ctx, `
			SELECT COALESCE(core_session_id, '')
			FROM core_events
			WHERE external_pc_id = $1
			  AND event_type = 'session_started'
			  AND COALESCE(core_session_id, '') <> ''
			ORDER BY occurred_at DESC, created_at DESC
			LIMIT 1
		`, externalPCID).Scan(&liveCoreSessionID)

		grants, err := s.db.Query(ctx, `
			SELECT id, COALESCE(core_session_id, ''), duration_minutes, duration_seconds,
			       COALESCE(payment_order_id::text, '')
			FROM game_access_grants
			WHERE pc_ref_id = $1
			  AND parent_grant_id IS NULL
			  AND status = 'accepted'
			  AND COALESCE(grace_ends_at, planned_ends_at, accepted_at + make_interval(secs => duration_seconds), now()) > now()
			ORDER BY CASE WHEN $2 <> '' AND core_session_id = $2 THEN 0 ELSE 1 END,
			         accepted_at DESC NULLS LAST, created_at DESC
		`, pcID, liveCoreSessionID)
		if err != nil {
			continue
		}
		var primary activeGrantRow
		for grants.Next() {
			var grant activeGrantRow
			var paymentOrderID string
			if err := grants.Scan(&grant.ID, &grant.CoreSessionID, &grant.DurationMinutes, &grant.DurationSeconds, &paymentOrderID); err != nil {
				continue
			}
			if grant.DurationSeconds <= 0 {
				grant.DurationSeconds = grant.DurationMinutes * 60
			}
			if primary.ID == "" {
				primary = grant
				continue
			}
			if grant.DurationSeconds <= 0 || primary.CoreSessionID == "" {
				continue
			}
			if err := s.mergeGrantIntoActiveSession(ctx, grant.ID, primary, clubID, pcID, externalPCID, grant.DurationSeconds, paymentOrderID); err == nil {
				primary.DurationSeconds += grant.DurationSeconds
				primary.DurationMinutes = secondsToMinutesCeil(primary.DurationSeconds)
				changed = true
			}
		}
		grants.Close()
	}
	return changed
}

func (s *Server) postCloudJSON(ctx context.Context, path string, body any, result any) error {
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.CloudBaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.EdgeSyncToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.EdgeSyncToken)
		req.Header.Set("X-Edge-Token", s.cfg.EdgeSyncToken)
	}
	if nodeID := s.edgeNodeID(); nodeID != "" {
		req.Header.Set("X-Edge-Node-ID", nodeID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		detail := strings.TrimSpace(string(body))
		if detail != "" {
			return fmt.Errorf("cloud sync failed: HTTP %d: %s", resp.StatusCode, detail)
		}
		return fmt.Errorf("cloud sync failed: HTTP %d", resp.StatusCode)
	}
	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}
	return nil
}

func (s *Server) getCloudJSON(ctx context.Context, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.CloudBaseURL+path, nil)
	if err != nil {
		return err
	}
	if s.cfg.EdgeSyncToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.EdgeSyncToken)
		req.Header.Set("X-Edge-Token", s.cfg.EdgeSyncToken)
	}
	if nodeID := s.edgeNodeID(); nodeID != "" {
		req.Header.Set("X-Edge-Node-ID", nodeID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cloud pull failed: HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

func (s *Server) startEdgeSyncRun(ctx context.Context, nodeID, clubID, direction string) (string, error) {
	var id string
	err := s.db.QueryRow(ctx, `
		INSERT INTO edge_sync_runs (node_id, club_id, direction)
		VALUES ($1, NULLIF($2, '')::uuid, $3)
		RETURNING id
	`, nodeID, clubID, direction).Scan(&id)
	return id, err
}

func (s *Server) finishEdgeSyncRun(ctx context.Context, runID, status, eventID string, syncErr error) {
	if runID == "" {
		return
	}
	errorText := ""
	if syncErr != nil {
		errorText = syncErr.Error()
	}
	_, _ = s.db.Exec(ctx, `
		UPDATE edge_sync_runs
		SET status = $2,
		    event_id = NULLIF($3, ''),
		    error = NULLIF($4, ''),
		    finished_at = now()
		WHERE id = $1
	`, runID, status, eventID, errorText)
}

func (s *Server) edgeNodeID() string {
	if strings.TrimSpace(s.cfg.EdgeNodeID) != "" {
		return strings.TrimSpace(s.cfg.EdgeNodeID)
	}
	if strings.TrimSpace(s.cfg.EdgeClubID) != "" {
		prefix := "edge-"
		if s.managerNodeMode() {
			prefix = "manager-"
		}
		return prefix + strings.TrimSpace(s.cfg.EdgeClubID)
	}
	if s.managerNodeMode() {
		return "manager-local"
	}
	return "edge-local"
}

func (s *Server) edgeSnapshotData(ctx context.Context, clubID string, includeTechnical bool) (map[string]any, error) {
	clubRows, err := s.queryMaps(ctx, `
		SELECT id, name, COALESCE(slug, '') AS slug, COALESCE(legal_name, '') AS legal_name,
		       COALESCE(tin, '') AS tin, COALESCE(address, '') AS address,
		       timezone, status, agent_primary_controller_url, agent_fallback_controller_url,
		       COALESCE(click_merchant_id, '') AS click_merchant_id,
		       COALESCE(click_service_id, '') AS click_service_id,
		       COALESCE(click_merchant_user_id, '') AS click_merchant_user_id,
		       COALESCE(click_secret_key, '') AS click_secret_key,
		       COALESCE(click_club_cntrg_id, '') AS click_club_cntrg_id,
		       COALESCE(click_platform_cntrg_id, '') AS click_platform_cntrg_id,
		       COALESCE(payme_merchant_id, '') AS payme_merchant_id,
		       COALESCE(payme_secret_key, '') AS payme_secret_key,
		       COALESCE(payme_club_receiver_id, '') AS payme_club_receiver_id,
		       COALESCE(payme_platform_receiver_id, '') AS payme_platform_receiver_id,
		       platform_fee_bps, COALESCE(ofd_mxik, '') AS ofd_mxik,
		       COALESCE(ofd_package_code, '') AS ofd_package_code,
		       COALESCE(ofd_service_name, '') AS ofd_service_name,
		       COALESCE(ofd_unit_code, '') AS ofd_unit_code,
		       COALESCE(ofd_vat_percent, 0) AS ofd_vat_percent,
		       created_at
		FROM clubs
		WHERE id = $1
	`, clubID)
	if err != nil {
		return nil, err
	}
	if len(clubRows) == 0 {
		return nil, pgx.ErrNoRows
	}
	club := clubRows[0]
	if !includeTechnical {
		for _, key := range []string{"click_secret_key", "payme_secret_key", "click_club_cntrg_id", "click_platform_cntrg_id", "payme_club_receiver_id", "payme_platform_receiver_id"} {
			club[key] = ""
		}
	}
	zones, err := s.queryMaps(ctx, `
		SELECT id, club_id, name, hourly_price_tiyin, sort_order, status, created_at
		FROM zones
		WHERE club_id = $1 AND status <> 'deleted'
		ORDER BY sort_order, name
	`, clubID)
	if err != nil {
		return nil, err
	}
	tariffs, err := s.queryMaps(ctx, `
		SELECT id, club_id, zone_id, name, duration_minutes, price_tiyin, status, sort_order, created_at
		FROM tariff_blocks
		WHERE club_id = $1 AND status <> 'deleted'
		ORDER BY sort_order, duration_minutes
	`, clubID)
	if err != nil {
		return nil, err
	}
	pcs, err := s.queryMaps(ctx, `
		SELECT id, club_id, zone_id, external_pc_id, number, label, COALESCE(mac_address, '') AS mac_address, status_cache, created_at
		FROM pc_refs
		WHERE club_id = $1 AND status_cache <> 'deleted'
		ORDER BY number
	`, clubID)
	if err != nil {
		return nil, err
	}
	qrs, err := s.queryMaps(ctx, `
		SELECT id, club_id, pc_ref_id, public_token, type, status, session_grant_id, expires_at, created_at
		FROM qr_codes
		WHERE club_id = $1 AND status <> 'deleted'
		ORDER BY created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	users, err := s.queryMaps(ctx, `
		SELECT DISTINCT u.id, u.club_id, u.name, COALESCE(u.email, '') AS email, COALESCE(u.phone, '') AS phone,
		       u.role, COALESCE(u.global_role, '') AS global_role, COALESCE(u.password_hash, '') AS password_hash,
		       u.status, u.created_at, u.updated_at
		FROM users u
		LEFT JOIN user_club_roles ucr ON ucr.user_id = u.id
		WHERE u.club_id = $1 OR ucr.club_id = $1 OR u.global_role = 'super_admin'
		   OR u.id IN (
			   SELECT cp.admin_user_id
			   FROM cash_payments cp
			   WHERE cp.club_id = $1 AND cp.admin_user_id IS NOT NULL
		   )
		ORDER BY u.name
	`, clubID)
	if err != nil {
		return nil, err
	}
	roles, err := s.queryMaps(ctx, `
		SELECT user_id, club_id, role, status, created_at, updated_at
		FROM user_club_roles
		WHERE club_id = $1
	`, clubID)
	if err != nil {
		return nil, err
	}
	players, err := s.queryMaps(ctx, `
		SELECT DISTINCT p.id, p.phone, COALESCE(p.telegram_chat_id, '') AS telegram_chat_id,
		       COALESCE(p.telegram_username, '') AS telegram_username, COALESCE(p.first_name, '') AS first_name,
		       p.status, p.phone_verified_at, p.telegram_consent_at, p.created_at, p.updated_at
		FROM players p
		WHERE EXISTS (SELECT 1 FROM player_club_balances b WHERE b.player_id = p.id AND b.club_id = $1)
		   OR EXISTS (SELECT 1 FROM payment_orders po WHERE po.player_id = p.id AND po.club_id = $1)
		   OR EXISTS (SELECT 1 FROM game_access_grants g WHERE g.player_id = p.id AND g.club_id = $1)
		   OR EXISTS (SELECT 1 FROM mobile_reservations r WHERE r.player_id = p.id AND r.club_id = $1)
		ORDER BY p.created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	playerBalances, err := s.queryMaps(ctx, `
		SELECT player_id, club_id, seconds_balance, updated_at, time_value_units, reference_price_tiyin
		FROM player_club_balances WHERE club_id = $1
	`, clubID)
	if err != nil {
		return nil, err
	}
	playerLedger, err := s.queryMaps(ctx, `
		SELECT id, player_id, club_id, seconds_delta, kind, game_access_grant_id, payment_order_id, idempotency_key, created_at, time_value_delta
		FROM player_time_ledger WHERE club_id = $1 ORDER BY created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	reservations, err := s.queryMaps(ctx, `
		SELECT id, player_id, club_id, pc_ref_id, starts_at, duration_minutes, entry_code,
		       status, cancelled_at, created_at, updated_at
		FROM mobile_reservations
		WHERE club_id = $1
		ORDER BY starts_at, created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	paymentOrders, err := s.queryMaps(ctx, `
		SELECT id, invoice_id, provider, COALESCE(provider_payment_id, '') AS provider_payment_id,
		       COALESCE(provider_prepare_id, '') AS provider_prepare_id,
		       COALESCE(provider_time_ms, 0) AS provider_time_ms,
		       provider_payload, club_id, pc_ref_id, tariff_block_id, player_id, amount_tiyin, duration_minutes, duration_seconds,
		       status, COALESCE(provider_status, '') AS provider_status, COALESCE(checkout_url, '') AS checkout_url,
		       COALESCE(receipt_url, '') AS receipt_url, receipt_kind, fiscal_status,
		       split_platform_amount_tiyin, split_club_amount_tiyin, split_payload, fiscal_payload, COALESCE(fiscal_error, '') AS fiscal_error,
		       expires_at, paid_at, extension_grant_id, voucher_id,
		       created_at, updated_at
		FROM payment_orders
		WHERE club_id = $1
		ORDER BY created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	paymentsRows, err := s.queryMaps(ctx, `
		SELECT p.id, p.payment_order_id, p.provider, p.provider_payment_id, p.amount_tiyin, p.status,
		       COALESCE(p.ps, '') AS ps, COALESCE(p.card_pan, '') AS card_pan,
		       COALESCE(p.receipt_url, '') AS receipt_url, p.paid_at, p.raw_payload, p.created_at
		FROM payments p
		JOIN payment_orders po ON po.id = p.payment_order_id
		WHERE po.club_id = $1
		ORDER BY p.created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	cashPayments, err := s.queryMaps(ctx, `
		SELECT id, club_id, admin_user_id, pc_ref_id, tariff_block_id, amount_tiyin, duration_minutes, duration_seconds,
		       reason, COALESCE(fiscal_reference, '') AS fiscal_reference, created_at
		FROM cash_payments
		WHERE club_id = $1
		ORDER BY created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	grants, err := s.queryMaps(ctx, `
		SELECT id, club_id, pc_ref_id, payment_order_id, cash_payment_id, parent_grant_id, player_id, duration_minutes, duration_seconds, status,
		       COALESCE(core_session_id, '') AS core_session_id, voucher_id, returned_voucher_id, source, accepted_at,
		       planned_ends_at, grace_ends_at, ended_at, COALESCE(end_reason, '') AS end_reason,
		       remaining_minutes, remaining_seconds, COALESCE(last_error, '') AS last_error, created_at, time_value_rate
		FROM game_access_grants
		WHERE club_id = $1
		ORDER BY created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	vouchers, err := s.queryMaps(ctx, `
		SELECT id, club_id, original_payment_order_id, minutes_left, seconds_left, code_hash, status, expires_at,
		       redeemed_grant_id, redeemed_at, recipient_phone, delivery_channel, delivery_status,
		       delivered_at, public_code, recipient_consent_at, recipient_consent_source, created_at
		FROM vouchers
		WHERE club_id = $1
		ORDER BY created_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	telegramUsers, err := s.queryMaps(ctx, `
		SELECT id, phone, chat_id, COALESCE(username, '') AS username, COALESCE(first_name, '') AS first_name,
		       status, created_at, updated_at
		FROM telegram_users
		WHERE phone IN (SELECT DISTINCT recipient_phone FROM vouchers WHERE club_id = $1 AND recipient_phone IS NOT NULL)
		ORDER BY updated_at
	`, clubID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"node_id":               s.edgeNodeID(),
		"club_id":               clubID,
		"server_time":           time.Now().UTC(),
		"sync_interval_seconds": s.cfg.EdgeSyncIntervalSeconds,
		"club":                  club,
		"zones":                 zones,
		"tariffs":               tariffs,
		"pcs":                   pcs,
		"qr_codes":              qrs,
		"users":                 users,
		"user_club_roles":       roles,
		"players":               players,
		"mobile_reservations":   reservations,
		"player_club_balances":  playerBalances,
		"player_time_ledger":    playerLedger,
		"payment_orders":        paymentOrders,
		"payments":              paymentsRows,
		"cash_payments":         cashPayments,
		"game_access_grants":    grants,
		"vouchers":              vouchers,
		"telegram_users":        telegramUsers,
	}, nil
}

func (s *Server) queryMaps(ctx context.Context, sql string, args ...any) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fields := rows.FieldDescriptions()
	result := make([]map[string]any, 0)
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := make(map[string]any, len(values))
		for index, field := range fields {
			row[string(field.Name)] = snapshotValue(field.DataTypeOID, values[index])
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func snapshotValue(typeOID uint32, value any) any {
	if value == nil {
		return nil
	}
	if uuid, ok := value.([16]byte); ok {
		return uuidBytesToString(uuid[:])
	}
	bytes, ok := value.([]byte)
	if !ok {
		return value
	}
	switch typeOID {
	case 2950:
		return uuidBytesToString(bytes)
	case 114, 3802:
		var decoded any
		if json.Unmarshal(bytes, &decoded) == nil {
			return decoded
		}
		return string(bytes)
	default:
		return value
	}
}

func uuidBytesToString(bytes []byte) string {
	if len(bytes) != 16 {
		return string(bytes)
	}
	encoded := hex.EncodeToString(bytes)
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
}

func (s *Server) applyEdgeSnapshotData(ctx context.Context, clubID string, payload map[string]any) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Cloud owns catalog names and visibility. A Controller can still carry an
	// older snapshot immediately after a manager edits the catalog; only local
	// caches should accept those fields from an incoming Cloud snapshot.
	acceptCatalogSettings := s.localNodeMode()
	if club := payload["club"]; club != nil {
		if err := execJSON(ctx, tx, `
			WITH input AS (
				SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
					id uuid, name text, slug text, legal_name text, tin text, address text,
					timezone text, status text, agent_primary_controller_url text, agent_fallback_controller_url text, click_merchant_id text, click_service_id text,
					click_merchant_user_id text, click_secret_key text, click_club_cntrg_id text, click_platform_cntrg_id text,
					payme_merchant_id text, payme_secret_key text, payme_club_receiver_id text, payme_platform_receiver_id text,
					platform_fee_bps int, ofd_mxik text, ofd_package_code text, ofd_service_name text, ofd_unit_code text,
					ofd_vat_percent int, created_at timestamptz
				)
			)
			INSERT INTO clubs (id, name, slug, legal_name, tin, address, timezone, status, agent_primary_controller_url, agent_fallback_controller_url, click_merchant_id, click_service_id, click_merchant_user_id, click_secret_key, click_club_cntrg_id, click_platform_cntrg_id, payme_merchant_id, payme_secret_key, payme_club_receiver_id, payme_platform_receiver_id, platform_fee_bps, ofd_mxik, ofd_package_code, ofd_service_name, ofd_unit_code, ofd_vat_percent, created_at)
			SELECT id, name, slug, legal_name, tin, address, COALESCE(NULLIF(timezone, ''), 'Asia/Tashkent'), COALESCE(NULLIF(status, ''), 'active'), agent_primary_controller_url, agent_fallback_controller_url, click_merchant_id, click_service_id, click_merchant_user_id, click_secret_key, click_club_cntrg_id, click_platform_cntrg_id, payme_merchant_id, payme_secret_key, payme_club_receiver_id, payme_platform_receiver_id, COALESCE(platform_fee_bps, 0), ofd_mxik, ofd_package_code, ofd_service_name, ofd_unit_code, COALESCE(ofd_vat_percent, 0), COALESCE(created_at, now())
			FROM input
			ON CONFLICT (id) DO UPDATE SET
			  name = CASE WHEN $2::boolean THEN EXCLUDED.name ELSE clubs.name END,
			  slug = CASE WHEN $2::boolean THEN EXCLUDED.slug ELSE clubs.slug END,
			  legal_name = EXCLUDED.legal_name, tin = EXCLUDED.tin,
			  address = EXCLUDED.address, timezone = EXCLUDED.timezone,
			  status = CASE WHEN $2::boolean THEN EXCLUDED.status ELSE clubs.status END,
			  agent_primary_controller_url = COALESCE(EXCLUDED.agent_primary_controller_url, clubs.agent_primary_controller_url),
			  agent_fallback_controller_url = CASE WHEN EXCLUDED.agent_primary_controller_url IS NOT NULL
			    THEN EXCLUDED.agent_fallback_controller_url ELSE clubs.agent_fallback_controller_url END,
			  click_merchant_id = EXCLUDED.click_merchant_id, click_service_id = EXCLUDED.click_service_id,
			  click_merchant_user_id = EXCLUDED.click_merchant_user_id,
			  click_secret_key = EXCLUDED.click_secret_key,
			  click_club_cntrg_id = EXCLUDED.click_club_cntrg_id, click_platform_cntrg_id = EXCLUDED.click_platform_cntrg_id,
			  payme_merchant_id = EXCLUDED.payme_merchant_id, payme_secret_key = EXCLUDED.payme_secret_key,
			  payme_club_receiver_id = EXCLUDED.payme_club_receiver_id, payme_platform_receiver_id = EXCLUDED.payme_platform_receiver_id,
			  platform_fee_bps = EXCLUDED.platform_fee_bps,
			  ofd_mxik = EXCLUDED.ofd_mxik, ofd_package_code = EXCLUDED.ofd_package_code,
			  ofd_service_name = EXCLUDED.ofd_service_name, ofd_unit_code = EXCLUDED.ofd_unit_code, ofd_vat_percent = EXCLUDED.ofd_vat_percent
		`, []any{club}, acceptCatalogSettings); err != nil {
			return err
		}
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, club_id uuid, name text, hourly_price_tiyin bigint, sort_order int, status text, created_at timestamptz
			)
		)
		INSERT INTO zones (id, club_id, name, hourly_price_tiyin, sort_order, status, created_at)
		SELECT id, club_id, name, COALESCE(hourly_price_tiyin, 1500000), COALESCE(sort_order, 0), COALESCE(NULLIF(status, ''), 'active'), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, hourly_price_tiyin = EXCLUDED.hourly_price_tiyin, sort_order = EXCLUDED.sort_order, status = EXCLUDED.status
	`, payload["zones"]); err != nil {
		return err
	}
	// A fresh local Controller runs the same schema migrations as Cloud, which
	// seed demo accounts. Their IDs differ from the real club accounts but their
	// e-mail or phone can be the same (for example admin@clubpay.local). Remove
	// only those conflicting local rows before importing Cloud's canonical IDs;
	// user_club_roles cascades with the user row. Without this, the unique email
	// index rolls back the entire first snapshot import.
	if s.localNodeMode() {
		if err := removeLocalUserSyncConflicts(ctx, tx, payload["users"]); err != nil {
			return err
		}
	}
	// Cloud owns global administrator identity. A stale or forged local
	// snapshot must never reverse password rotation, disable the account, or
	// introduce global privileges. Local nodes still import canonical Cloud
	// credentials in the normal downward synchronization direction.
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, club_id uuid, name text, email text, phone text, role text, global_role text, password_hash text, status text, created_at timestamptz, updated_at timestamptz
			)
		)
		INSERT INTO users (id, club_id, name, email, phone, role, global_role, password_hash, status, created_at, updated_at)
		SELECT id, club_id, name, NULLIF(email, ''), NULLIF(phone, ''), COALESCE(NULLIF(role, ''), 'admin'), COALESCE(global_role, ''), NULLIF(password_hash, ''), COALESCE(NULLIF(status, ''), 'active'), COALESCE(created_at, now()), COALESCE(updated_at, now())
		FROM input
		WHERE $2 OR (
		  lower(trim(COALESCE(input.global_role, ''))) <> 'super_admin'
		  AND NOT EXISTS (
		    SELECT 1 FROM users protected
		    WHERE protected.global_role = 'super_admin'
		      AND (protected.id = input.id
		        OR lower(protected.email) = lower(NULLIF(input.email, ''))
		        OR protected.phone = NULLIF(input.phone, ''))
		  )
		)
		ON CONFLICT (id) DO UPDATE SET club_id = EXCLUDED.club_id, name = EXCLUDED.name, email = EXCLUDED.email, phone = EXCLUDED.phone, role = EXCLUDED.role, global_role = EXCLUDED.global_role, password_hash = COALESCE(EXCLUDED.password_hash, users.password_hash), status = EXCLUDED.status, updated_at = EXCLUDED.updated_at
		WHERE $2 OR COALESCE(users.global_role, '') <> 'super_admin'
	`, payload["users"], s.localNodeMode()); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(user_id uuid, club_id uuid, role text, status text, created_at timestamptz, updated_at timestamptz)
		)
		INSERT INTO user_club_roles (user_id, club_id, role, status, created_at, updated_at)
		SELECT user_id, club_id, COALESCE(NULLIF(role, ''), 'admin'), COALESCE(NULLIF(status, ''), 'active'), COALESCE(created_at, now()), COALESCE(updated_at, now())
		FROM input
		WHERE $2 OR EXISTS (
		  SELECT 1 FROM users account
		  WHERE account.id = input.user_id AND COALESCE(account.global_role, '') <> 'super_admin'
		)
		ON CONFLICT (user_id, club_id) DO UPDATE SET role = EXCLUDED.role, status = EXCLUDED.status, updated_at = EXCLUDED.updated_at
	`, payload["user_club_roles"], s.localNodeMode()); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, club_id uuid, zone_id uuid, external_pc_id text, number int, label text, mac_address text, status_cache text, created_at timestamptz
			)
		)
		INSERT INTO pc_refs (id, club_id, zone_id, external_pc_id, number, label, mac_address, status_cache, created_at)
		SELECT id, club_id, zone_id, external_pc_id, number, label, NULLIF(mac_address, ''), COALESCE(NULLIF(status_cache, ''), 'available'), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET zone_id = EXCLUDED.zone_id, external_pc_id = EXCLUDED.external_pc_id,
		  number = CASE WHEN $2::boolean THEN EXCLUDED.number ELSE pc_refs.number END,
		  label = CASE WHEN $2::boolean THEN EXCLUDED.label ELSE pc_refs.label END,
		  mac_address = EXCLUDED.mac_address, status_cache = EXCLUDED.status_cache
	`, payload["pcs"], acceptCatalogSettings); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, club_id uuid, zone_id uuid, name text, duration_minutes int, price_tiyin bigint, status text, sort_order int, created_at timestamptz
			)
		)
		INSERT INTO tariff_blocks (id, club_id, zone_id, name, duration_minutes, price_tiyin, status, sort_order, created_at)
		SELECT id, club_id, zone_id, name, duration_minutes, price_tiyin, COALESCE(NULLIF(status, ''), 'active'), COALESCE(sort_order, 0), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET zone_id = EXCLUDED.zone_id, name = EXCLUDED.name, duration_minutes = EXCLUDED.duration_minutes, price_tiyin = EXCLUDED.price_tiyin, status = EXCLUDED.status, sort_order = EXCLUDED.sort_order
	`, payload["tariffs"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, club_id uuid, pc_ref_id uuid, public_token text, type text, status text, session_grant_id uuid, expires_at timestamptz, created_at timestamptz)
		)
		INSERT INTO qr_codes (id, club_id, pc_ref_id, public_token, type, status, created_at)
		SELECT id, club_id, pc_ref_id, public_token, COALESCE(NULLIF(type, ''), 'static_pc'), COALESCE(NULLIF(status, ''), 'active'), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (public_token) DO UPDATE SET club_id = EXCLUDED.club_id, pc_ref_id = EXCLUDED.pc_ref_id, type = EXCLUDED.type, status = EXCLUDED.status, session_grant_id = NULL, expires_at = NULL
	`, payload["qr_codes"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, phone text, telegram_chat_id text, telegram_username text, first_name text, status text,
				phone_verified_at timestamptz, telegram_consent_at timestamptz, created_at timestamptz, updated_at timestamptz
			)
		)
		INSERT INTO players (id, phone, telegram_chat_id, telegram_username, first_name, status, phone_verified_at, telegram_consent_at, created_at, updated_at)
		SELECT id, phone, NULLIF(telegram_chat_id, ''), NULLIF(telegram_username, ''), NULLIF(first_name, ''), COALESCE(NULLIF(status, ''), 'active'), COALESCE(phone_verified_at, now()), COALESCE(telegram_consent_at, now()), COALESCE(created_at, now()), COALESCE(updated_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET phone = EXCLUDED.phone, telegram_chat_id = EXCLUDED.telegram_chat_id, telegram_username = EXCLUDED.telegram_username, first_name = EXCLUDED.first_name, status = EXCLUDED.status, phone_verified_at = EXCLUDED.phone_verified_at, telegram_consent_at = EXCLUDED.telegram_consent_at, updated_at = EXCLUDED.updated_at
	`, payload["players"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, player_id uuid, club_id uuid, pc_ref_id uuid, starts_at timestamptz,
				duration_minutes int, entry_code text, status text, cancelled_at timestamptz,
				created_at timestamptz, updated_at timestamptz
			)
		)
		INSERT INTO mobile_reservations (
			id, player_id, club_id, pc_ref_id, starts_at, duration_minutes, entry_code,
			status, cancelled_at, created_at, updated_at
		)
		SELECT id, player_id, club_id, pc_ref_id, starts_at, duration_minutes, entry_code,
		       COALESCE(NULLIF(status, ''), 'confirmed'), cancelled_at,
		       COALESCE(created_at, now()), COALESCE(updated_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET
			player_id = EXCLUDED.player_id, club_id = EXCLUDED.club_id, pc_ref_id = EXCLUDED.pc_ref_id,
			starts_at = EXCLUDED.starts_at, duration_minutes = EXCLUDED.duration_minutes,
			entry_code = EXCLUDED.entry_code, status = EXCLUDED.status,
			cancelled_at = EXCLUDED.cancelled_at, updated_at = EXCLUDED.updated_at
		WHERE EXCLUDED.updated_at >= mobile_reservations.updated_at
	`, payload["mobile_reservations"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(
				id uuid, invoice_id text, provider text, provider_payment_id text, provider_prepare_id text, provider_time_ms bigint,
				provider_payload jsonb, club_id uuid, pc_ref_id uuid, tariff_block_id uuid, player_id uuid, amount_tiyin bigint,
				duration_minutes int, duration_seconds int, status text, provider_status text, checkout_url text, receipt_url text,
				receipt_kind text, fiscal_status text, split_platform_amount_tiyin bigint, split_club_amount_tiyin bigint,
				split_payload jsonb, fiscal_payload jsonb, fiscal_error text,
				expires_at timestamptz, paid_at timestamptz, extension_grant_id uuid, voucher_id uuid, created_at timestamptz, updated_at timestamptz
			)
		)
		INSERT INTO payment_orders (id, invoice_id, provider, provider_payment_id, provider_prepare_id, provider_time_ms, provider_payload, club_id, pc_ref_id, tariff_block_id, player_id, amount_tiyin, duration_minutes, duration_seconds, status, provider_status, checkout_url, receipt_url, receipt_kind, fiscal_status, split_platform_amount_tiyin, split_club_amount_tiyin, split_payload, fiscal_payload, fiscal_error, expires_at, paid_at, extension_grant_id, voucher_id, created_at, updated_at)
		SELECT id, invoice_id, COALESCE(NULLIF(provider, ''), 'mock'), NULLIF(provider_payment_id, ''), NULLIF(provider_prepare_id, ''), provider_time_ms, COALESCE(provider_payload, '{}'::jsonb), club_id, pc_ref_id, tariff_block_id, player_id, amount_tiyin, duration_minutes, COALESCE(NULLIF(duration_seconds, 0), duration_minutes * 60), COALESCE(NULLIF(status, ''), 'created'), NULLIF(provider_status, ''), NULLIF(checkout_url, ''), NULLIF(receipt_url, ''), COALESCE(NULLIF(receipt_kind, ''), 'provider_receipt'), COALESCE(NULLIF(fiscal_status, ''), 'not_requested'), COALESCE(split_platform_amount_tiyin, 0), COALESCE(split_club_amount_tiyin, 0), COALESCE(split_payload, '[]'::jsonb), COALESCE(fiscal_payload, '{}'::jsonb), NULLIF(fiscal_error, ''), expires_at, paid_at, extension_grant_id, voucher_id, COALESCE(created_at, now()), COALESCE(updated_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET provider_payment_id = EXCLUDED.provider_payment_id, provider_prepare_id = EXCLUDED.provider_prepare_id, provider_time_ms = EXCLUDED.provider_time_ms, provider_payload = EXCLUDED.provider_payload, player_id = EXCLUDED.player_id, amount_tiyin = EXCLUDED.amount_tiyin, duration_minutes = EXCLUDED.duration_minutes, duration_seconds = EXCLUDED.duration_seconds, status = EXCLUDED.status, provider_status = EXCLUDED.provider_status, checkout_url = EXCLUDED.checkout_url, receipt_url = EXCLUDED.receipt_url, receipt_kind = EXCLUDED.receipt_kind, fiscal_status = EXCLUDED.fiscal_status, split_platform_amount_tiyin = EXCLUDED.split_platform_amount_tiyin, split_club_amount_tiyin = EXCLUDED.split_club_amount_tiyin, split_payload = EXCLUDED.split_payload, fiscal_payload = EXCLUDED.fiscal_payload, fiscal_error = EXCLUDED.fiscal_error, expires_at = EXCLUDED.expires_at, paid_at = EXCLUDED.paid_at, extension_grant_id = EXCLUDED.extension_grant_id, voucher_id = EXCLUDED.voucher_id, updated_at = EXCLUDED.updated_at
	`, payload["payment_orders"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, club_id uuid, admin_user_id uuid, pc_ref_id uuid, tariff_block_id uuid, amount_tiyin bigint, duration_minutes int, duration_seconds int, reason text, fiscal_reference text, created_at timestamptz)
		)
		INSERT INTO cash_payments (id, club_id, admin_user_id, pc_ref_id, tariff_block_id, amount_tiyin, duration_minutes, duration_seconds, reason, fiscal_reference, created_at)
		SELECT id, club_id, admin_user_id, pc_ref_id, tariff_block_id, amount_tiyin, duration_minutes, COALESCE(NULLIF(duration_seconds, 0), duration_minutes * 60), COALESCE(NULLIF(reason, ''), 'cash'), NULLIF(fiscal_reference, ''), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (id) DO UPDATE SET amount_tiyin = EXCLUDED.amount_tiyin, duration_minutes = EXCLUDED.duration_minutes, duration_seconds = EXCLUDED.duration_seconds, reason = EXCLUDED.reason, fiscal_reference = EXCLUDED.fiscal_reference
	`, payload["cash_payments"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, club_id uuid, original_payment_order_id uuid, minutes_left int, seconds_left int, code_hash text, status text, expires_at timestamptz, redeemed_grant_id uuid, redeemed_at timestamptz, recipient_phone text, delivery_channel text, delivery_status text, delivered_at timestamptz, public_code text, recipient_consent_at timestamptz, recipient_consent_source text, created_at timestamptz)
		)
		INSERT INTO vouchers (id, club_id, original_payment_order_id, minutes_left, seconds_left, code_hash, status, expires_at, redeemed_grant_id, redeemed_at, recipient_phone, delivery_channel, delivery_status, delivered_at, public_code, recipient_consent_at, recipient_consent_source, created_at)
		SELECT id, club_id, original_payment_order_id, minutes_left, COALESCE(NULLIF(seconds_left, 0), minutes_left * 60), code_hash, COALESCE(NULLIF(status, ''), 'active'), expires_at, redeemed_grant_id, redeemed_at, NULLIF(recipient_phone, ''), NULLIF(delivery_channel, ''), COALESCE(NULLIF(delivery_status, ''), 'not_requested'), delivered_at, NULLIF(public_code, ''), recipient_consent_at, NULLIF(recipient_consent_source, ''), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (code_hash) DO UPDATE SET minutes_left = EXCLUDED.minutes_left, seconds_left = EXCLUDED.seconds_left, status = EXCLUDED.status, redeemed_grant_id = EXCLUDED.redeemed_grant_id, redeemed_at = EXCLUDED.redeemed_at, recipient_phone = EXCLUDED.recipient_phone, delivery_channel = EXCLUDED.delivery_channel, delivery_status = EXCLUDED.delivery_status, delivered_at = EXCLUDED.delivered_at, public_code = EXCLUDED.public_code, recipient_consent_at = EXCLUDED.recipient_consent_at, recipient_consent_source = EXCLUDED.recipient_consent_source
	`, payload["vouchers"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, club_id uuid, pc_ref_id uuid, payment_order_id uuid, cash_payment_id uuid, parent_grant_id uuid, player_id uuid, duration_minutes int, duration_seconds int, status text, core_session_id text, voucher_id uuid, returned_voucher_id uuid, source text, accepted_at timestamptz, planned_ends_at timestamptz, grace_ends_at timestamptz, ended_at timestamptz, end_reason text, remaining_minutes int, remaining_seconds int, last_error text, created_at timestamptz, time_value_rate bigint)
		)
		INSERT INTO game_access_grants (id, club_id, pc_ref_id, payment_order_id, cash_payment_id, parent_grant_id, player_id, duration_minutes, duration_seconds, status, core_session_id, voucher_id, returned_voucher_id, source, accepted_at, planned_ends_at, grace_ends_at, ended_at, end_reason, remaining_minutes, remaining_seconds, last_error, created_at, time_value_rate)
		SELECT id, club_id, pc_ref_id, payment_order_id, cash_payment_id, parent_grant_id, player_id, duration_minutes, COALESCE(NULLIF(duration_seconds, 0), duration_minutes * 60), COALESCE(NULLIF(status, ''), 'pending'), NULLIF(core_session_id, ''), voucher_id, returned_voucher_id, COALESCE(NULLIF(source, ''), 'online_payment'), accepted_at, planned_ends_at, grace_ends_at, ended_at, NULLIF(end_reason, ''), COALESCE(remaining_minutes, 0), COALESCE(NULLIF(remaining_seconds, 0), remaining_minutes * 60, 0), NULLIF(last_error, ''), COALESCE(created_at, now()), time_value_rate
		FROM input
		ON CONFLICT (id) DO UPDATE SET parent_grant_id = EXCLUDED.parent_grant_id, player_id = EXCLUDED.player_id, duration_minutes = EXCLUDED.duration_minutes, duration_seconds = EXCLUDED.duration_seconds, status = EXCLUDED.status, core_session_id = EXCLUDED.core_session_id, voucher_id = EXCLUDED.voucher_id, returned_voucher_id = EXCLUDED.returned_voucher_id, accepted_at = EXCLUDED.accepted_at, planned_ends_at = EXCLUDED.planned_ends_at, grace_ends_at = EXCLUDED.grace_ends_at, ended_at = EXCLUDED.ended_at, end_reason = EXCLUDED.end_reason, remaining_minutes = EXCLUDED.remaining_minutes, remaining_seconds = EXCLUDED.remaining_seconds, last_error = EXCLUDED.last_error, time_value_rate = COALESCE(game_access_grants.time_value_rate, EXCLUDED.time_value_rate)
		WHERE game_access_grants.status <> 'ended' OR EXCLUDED.status = 'ended'
	`, payload["game_access_grants"]); err != nil {
		return err
	}
	// Import the immutable ledger before its fast balance projection. The balance
	// upsert below intentionally refuses to overwrite a row once ledger history
	// exists; doing this in the opposite order allowed a first delayed edge
	// snapshot to resurrect a spent (and sometimes doubled) balance.
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, player_id uuid, club_id uuid, seconds_delta int, kind text, game_access_grant_id uuid, payment_order_id uuid, idempotency_key text, created_at timestamptz, time_value_delta bigint)
		)
		INSERT INTO player_time_ledger (id, player_id, club_id, seconds_delta, kind, game_access_grant_id, payment_order_id, idempotency_key, created_at, time_value_delta)
		SELECT id, player_id, club_id, seconds_delta, kind, game_access_grant_id, payment_order_id, idempotency_key, COALESCE(created_at, now()), time_value_delta FROM input
		ON CONFLICT DO NOTHING
	`, payload["player_time_ledger"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(player_id uuid, club_id uuid, seconds_balance int, updated_at timestamptz, time_value_units bigint, reference_price_tiyin bigint)
		)
		INSERT INTO player_club_balances (player_id, club_id, seconds_balance, updated_at, time_value_units, reference_price_tiyin)
		SELECT player_id, club_id, GREATEST(seconds_balance, 0), COALESCE(updated_at, now()), time_value_units, reference_price_tiyin FROM input
		ON CONFLICT (player_id, club_id) DO UPDATE SET seconds_balance = EXCLUDED.seconds_balance, updated_at = EXCLUDED.updated_at, time_value_units=EXCLUDED.time_value_units, reference_price_tiyin=EXCLUDED.reference_price_tiyin
		-- A snapshot balance is a cache, not a transaction. Once Cloud has any
		-- immutable time ledger entry for this player/club, accepting an edge
		-- value here can restore a balance that Cloud has already debited. Keep
		-- the snapshot update only as bootstrap for legacy rows with no ledger.
        WHERE EXCLUDED.updated_at >= player_club_balances.updated_at
		  AND (EXCLUDED.time_value_units IS NOT NULL OR player_club_balances.time_value_units IS NULL)
		  AND NOT EXISTS (
			SELECT 1 FROM player_time_ledger l
			WHERE l.player_id=player_club_balances.player_id
			  AND l.club_id=player_club_balances.club_id
		  )
	`, payload["player_club_balances"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, player_id uuid, club_id uuid, seconds_delta int, kind text, game_access_grant_id uuid, payment_order_id uuid, idempotency_key text, created_at timestamptz, time_value_delta bigint)
		)
		INSERT INTO player_time_ledger (id, player_id, club_id, seconds_delta, kind, game_access_grant_id, payment_order_id, idempotency_key, created_at, time_value_delta)
		SELECT id, player_id, club_id, seconds_delta, kind, game_access_grant_id, payment_order_id, idempotency_key, COALESCE(created_at, now()), time_value_delta FROM input
		ON CONFLICT DO NOTHING
	`, payload["player_time_ledger"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(public_token text, session_grant_id uuid, expires_at timestamptz)
		)
		UPDATE qr_codes q
		SET session_grant_id = input.session_grant_id,
		    expires_at = input.expires_at
		FROM input
		WHERE q.public_token = input.public_token
	`, payload["qr_codes"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, payment_order_id uuid, provider text, provider_payment_id text, amount_tiyin bigint, status text, ps text, card_pan text, receipt_url text, paid_at timestamptz, raw_payload jsonb, created_at timestamptz)
		)
		INSERT INTO payments (id, payment_order_id, provider, provider_payment_id, amount_tiyin, status, ps, card_pan, receipt_url, paid_at, raw_payload, created_at)
		SELECT id, payment_order_id, COALESCE(NULLIF(provider, ''), 'mock'), provider_payment_id, amount_tiyin, status, NULLIF(ps, ''), NULLIF(card_pan, ''), NULLIF(receipt_url, ''), paid_at, COALESCE(raw_payload, '{}'::jsonb), COALESCE(created_at, now())
		FROM input
		ON CONFLICT (provider, provider_payment_id) DO UPDATE SET status = EXCLUDED.status, receipt_url = EXCLUDED.receipt_url, paid_at = EXCLUDED.paid_at, raw_payload = EXCLUDED.raw_payload
	`, payload["payments"]); err != nil {
		return err
	}
	if err := execJSON(ctx, tx, `
		WITH input AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, phone text, chat_id text, username text, first_name text, status text, created_at timestamptz, updated_at timestamptz)
		)
		INSERT INTO telegram_users (id, phone, chat_id, username, first_name, status, created_at, updated_at)
		SELECT id, phone, chat_id, NULLIF(username, ''), NULLIF(first_name, ''), COALESCE(NULLIF(status, ''), 'active'), COALESCE(created_at, now()), COALESCE(updated_at, now())
		FROM input
		ON CONFLICT (phone) DO UPDATE SET chat_id = EXCLUDED.chat_id, username = EXCLUDED.username, first_name = EXCLUDED.first_name, status = EXCLUDED.status, updated_at = EXCLUDED.updated_at
	`, payload["telegram_users"]); err != nil {
		return err
	}
	_, _ = tx.Exec(ctx, `
		UPDATE pc_refs p
		SET status_cache = 'available'
		WHERE p.club_id = $1
		  AND p.status_cache = 'occupied'
		  AND NOT EXISTS (
			SELECT 1 FROM game_access_grants g
			WHERE g.pc_ref_id = p.id AND g.status = 'accepted'
		  )
	`, clubID)
	return tx.Commit(ctx)
}

func removeLocalUserSyncConflicts(ctx context.Context, tx pgx.Tx, users any) error {
	payload, err := json.Marshal(jsonArrayValue(users))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		WITH incoming AS (
			SELECT * FROM jsonb_to_recordset($1::jsonb) AS x(id uuid, email text, phone text)
		)
		DELETE FROM users existing
		USING incoming cloud
		WHERE existing.id <> cloud.id
		  AND (
			(lower(COALESCE(existing.email, '')) <> '' AND lower(COALESCE(cloud.email, '')) <> '' AND lower(existing.email) = lower(cloud.email))
			OR (COALESCE(existing.phone, '') <> '' AND COALESCE(cloud.phone, '') <> '' AND existing.phone = cloud.phone)
		  )
	`, payload)
	return err
}

func execJSON(ctx context.Context, tx pgx.Tx, sql string, value any, extraArgs ...any) error {
	payload, err := json.Marshal(jsonArrayValue(value))
	if err != nil {
		return err
	}
	args := append([]any{payload}, extraArgs...)
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

func jsonArrayValue(value any) any {
	if value == nil {
		return []any{}
	}
	switch typed := value.(type) {
	case []any:
		return typed
	case []map[string]any:
		return typed
	case map[string]any:
		return []map[string]any{typed}
	default:
		return value
	}
}

func (s *Server) applyPaymentSuccess(ctx context.Context, success paymentSuccess, rawPayload []byte) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var order paymentOrderForCallback
	err = tx.QueryRow(ctx, `
		SELECT po.id, po.club_id, po.pc_ref_id, po.amount_tiyin, po.duration_minutes, po.duration_seconds, po.status, p.external_pc_id,
		       po.extension_grant_id, po.voucher_id, po.player_id
		FROM payment_orders po
		JOIN pc_refs p ON p.id = po.pc_ref_id
		WHERE po.invoice_id = $1
		FOR UPDATE
	`, success.InvoiceID).Scan(&order.ID, &order.ClubID, &order.PCID, &order.AmountTiyin, &order.DurationMinutes, &order.DurationSeconds, &order.Status, &order.ExternalPCID, &order.ExtensionGrantID, &order.VoucherID, &order.PlayerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("invoice not found")
	}
	if err != nil {
		return "", err
	}
	if order.AmountTiyin != success.AmountTiyin {
		return "", fmt.Errorf("amount mismatch")
	}
	if order.DurationSeconds <= 0 {
		order.DurationSeconds = order.DurationMinutes * 60
	}

	var existingGrantID string
	var existingGrantStatus string
	var existingCoreSessionID *string
	err = tx.QueryRow(ctx, `
		SELECT id, status, core_session_id
		FROM game_access_grants
		WHERE payment_order_id = $1
		ORDER BY created_at DESC
		LIMIT 1
	`, order.ID).Scan(&existingGrantID, &existingGrantStatus, &existingCoreSessionID)
	if err == nil && existingGrantID != "" && (existingGrantStatus == "accepted" || existingGrantStatus == "extended") {
		return existingGrantID, tx.Commit(ctx)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}

	_, err = tx.Exec(ctx, `
		UPDATE payment_orders
		SET provider = $1,
		    provider_payment_id = COALESCE(NULLIF(provider_payment_id, ''), $2),
		    provider_status = 'success',
		    status = 'paid',
		    receipt_url = NULLIF($3, ''),
		    receipt_kind = 'provider_receipt',
		    fiscal_status = CASE WHEN fiscal_payload <> '{}'::jsonb THEN 'pending' ELSE 'not_requested' END,
		    paid_at = $4,
		    updated_at = now()
		WHERE id = $5
	`, success.Provider, success.ProviderPaymentID, success.ReceiptURL, success.PaidAt, order.ID)
	if err != nil {
		return "", err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO payments (payment_order_id, provider, provider_payment_id, amount_tiyin, status, ps, card_pan, receipt_url, paid_at, raw_payload)
		VALUES ($1, $2, $3, $4, 'success', $5, $6, NULLIF($7, ''), $8, $9)
		ON CONFLICT (provider, provider_payment_id) DO NOTHING
	`, order.ID, success.Provider, success.ProviderPaymentID, success.AmountTiyin, success.PS, success.CardPAN, success.ReceiptURL, success.PaidAt, rawPayload)
	if err != nil {
		return "", err
	}

	if order.VoucherID != nil && *order.VoucherID != "" && order.Status != "paid" {
		var voucherMinutes, voucherSecondsValue int
		err = tx.QueryRow(ctx, `
			UPDATE vouchers
			SET status = 'redeemed', redeemed_at = now()
			WHERE id = $1 AND status = 'active' AND expires_at > now()
			RETURNING minutes_left, seconds_left
		`, *order.VoucherID).Scan(&voucherMinutes, &voucherSecondsValue)
		if err == nil {
			order.DurationSeconds += voucherSeconds(voucherSecondsValue, voucherMinutes)
			order.DurationMinutes = secondsToMinutesCeil(order.DurationSeconds)
			_, err = tx.Exec(ctx, `
				UPDATE payment_orders
				SET duration_seconds = $2, duration_minutes = $3, updated_at = now()
				WHERE id = $1
			`, order.ID, order.DurationSeconds, order.DurationMinutes)
			if err != nil {
				return "", err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}

	var orderVoucherID any
	if order.VoucherID != nil && *order.VoucherID != "" {
		orderVoucherID = *order.VoucherID
	}

	if order.ExtensionGrantID != nil && *order.ExtensionGrantID != "" {
		sessionGrant, ok, err := grantByID(ctx, tx, *order.ExtensionGrantID)
		if err != nil {
			return "", err
		}
		if !ok || sessionGrant.CoreSessionID == "" {
			return "", fmt.Errorf("active session for extension not found")
		}
		if order.PlayerID != nil && *order.PlayerID != "" {
			_, err = tx.Exec(ctx, `
				UPDATE game_access_grants
				SET player_id = COALESCE(player_id, $1::uuid)
				WHERE id = $2
			`, *order.PlayerID, sessionGrant.ID)
			if err != nil {
				return "", err
			}
		}
		extensionGrantID := existingGrantID
		if extensionGrantID != "" {
			_, err = tx.Exec(ctx, `
				UPDATE game_access_grants
				SET status = 'pending', parent_grant_id = $2, core_session_id = $3,
				    duration_minutes = $4, duration_seconds = $5, voucher_id = $6, player_id = COALESCE($7::uuid, player_id), last_error = NULL
				WHERE id = $1
			`, extensionGrantID, sessionGrant.ID, sessionGrant.CoreSessionID, order.DurationMinutes, order.DurationSeconds, orderVoucherID, order.PlayerID)
		} else {
			err = tx.QueryRow(ctx, `
				INSERT INTO game_access_grants (
					club_id, pc_ref_id, payment_order_id, voucher_id, parent_grant_id,
					player_id, duration_minutes, duration_seconds, status, core_session_id, source
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, 'session_extend')
				RETURNING id
			`, order.ClubID, order.PCID, order.ID, orderVoucherID, sessionGrant.ID, order.PlayerID,
				order.DurationMinutes, order.DurationSeconds, sessionGrant.CoreSessionID).Scan(&extensionGrantID)
		}
		if err != nil {
			return "", err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", err
		}
		if order.VoucherID != nil && *order.VoucherID != "" {
			_, _ = s.db.Exec(ctx, `
				UPDATE vouchers
				SET redeemed_grant_id = $1
				WHERE id = $2 AND redeemed_grant_id IS NULL
			`, extensionGrantID, *order.VoucherID)
		}
		// The Cloud records a paid extension, but the primary Controller owns the
		// Agent socket. Its edge pull executes this pending child grant.
		if s.cloudNodeMode() {
			return extensionGrantID, nil
		}
		err = s.extendGrantSession(ctx, extensionGrantID, sessionGrant.ID, sessionGrant.CoreSessionID, order.ClubID, order.PCID, order.ExternalPCID, order.DurationSeconds, "online_payment", order.ID, success.InvoiceID)
		if err != nil {
			return "", err
		}
		return extensionGrantID, nil
	}

	// A profile payment starts one continuous session: the time just purchased
	// plus the player's existing club balance. Keep the purchased order intact
	// for payment accounting; only the access grant contains the full session.
	// Session QR links are deliberately excluded: they extend an existing
	// session and must never silently consume a separate balance.
	sessionDurationSeconds := order.DurationSeconds
	profileBalanceSeconds := 0
	profilePlayerID := ""
	if order.PlayerID != nil && *order.PlayerID != "" {
		profilePlayerID = *order.PlayerID
		profileBalanceSeconds, err = s.balanceSecondsForGrant(ctx, tx, profilePlayerID, order.ClubID, order.PCID, existingGrantID)
		if err != nil {
			return "", err
		}

		if profileBalanceSeconds > 0 {
			sessionDurationSeconds += profileBalanceSeconds
		}
	}
	sessionDurationMinutes := secondsToMinutesCeil(sessionDurationSeconds)

	var grantID string
	if existingGrantID != "" {
		grantID = existingGrantID
		_, err = tx.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'pending', duration_minutes = $2, duration_seconds = $3, voucher_id = $4, player_id = COALESCE($5::uuid, player_id), last_error = NULL
			WHERE id = $1
		`, grantID, sessionDurationMinutes, sessionDurationSeconds, orderVoucherID, order.PlayerID)
		if err != nil {
			return "", err
		}
	} else {
		err = tx.QueryRow(ctx, `
			INSERT INTO game_access_grants (club_id, pc_ref_id, payment_order_id, voucher_id, player_id, duration_minutes, duration_seconds, status, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', 'online_payment')
			RETURNING id
		`, order.ClubID, order.PCID, order.ID, orderVoucherID, order.PlayerID, sessionDurationMinutes, sessionDurationSeconds).Scan(&grantID)
		if err != nil {
			return "", err
		}
	}
	if orderVoucherID != nil {
		_, err = tx.Exec(ctx, `
			UPDATE vouchers
			SET redeemed_grant_id = $1
			WHERE id = $2 AND redeemed_grant_id IS NULL
		`, grantID, orderVoucherID)
		if err != nil {
			return "", err
		}
	}
	if profileBalanceSeconds > 0 {
		if err := s.recordPlayerTime(ctx, tx, profilePlayerID, order.ClubID, -profileBalanceSeconds, "session_start", grantID, order.ID, "session-start:"+grantID); err != nil {
			return "", err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return "", err
	}

	extendExpiry := time.Now().UTC().Add(time.Duration(sessionDurationSeconds)*time.Second + s.sessionGraceDuration())
	extendURL, err := s.createSessionExtendURL(ctx, order.ClubID, order.PCID, grantID, extendExpiry)
	if err != nil {
		if profileBalanceSeconds > 0 {
			s.refundPlayerBalance(ctx, profilePlayerID, order.ClubID, profileBalanceSeconds, grantID, err.Error())
		} else {
			_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET status='start_failed',last_error=$1 WHERE id=$2 AND status='pending'`, err.Error(), grantID)
		}
		return "", err
	}
	// Web payments keep the Controller handoff. Mobile test payments use the
	// directly connected Cloud Agent, so a test can start immediately.
	if !s.edgeNodeMode() && ctx.Value(mobileDirectStartKey{}) != true {
		return grantID, nil
	}

	startResult, err := s.core.StartSession(ctx, core.StartSessionCommand{
		RequestID:       "start_" + grantID,
		GrantID:         grantID,
		ClubID:          order.ClubID,
		PCID:            order.PCID,
		PCExternalID:    order.ExternalPCID,
		DurationSeconds: sessionDurationSeconds,
		DurationMinutes: sessionDurationMinutes,
		GraceSeconds:    s.cfg.SessionGraceSeconds,
		Source:          "online_payment",
		PaymentOrderID:  order.ID,
		InvoiceID:       success.InvoiceID,
		ExtendURL:       extendURL,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		// An Agent timeout is ambiguous: it may have accepted the command and
		// emit session_started immediately afterwards. Do not refund a profile
		// balance until a definite pre-dispatch failure; otherwise the late event
		// starts paid time that was already returned to the player.
		_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET last_error=$1 WHERE id=$2 AND status='pending'`, err.Error(), grantID)
		return "", err
	}
	coreSessionID := startResult.CoreSessionID
	if coreSessionID == "" && existingCoreSessionID != nil {
		coreSessionID = *existingCoreSessionID
	}
	if coreSessionID == "" {
		coreSessionID = "core-session-" + grantID
	}
	plannedEndsAt := startResult.EndsAt
	if plannedEndsAt == nil {
		endsAt := time.Now().UTC().Add(time.Duration(sessionDurationSeconds) * time.Second)
		plannedEndsAt = &endsAt
	}
	graceEndsAt := plannedEndsAt.Add(s.sessionGraceDuration())
	_, err = s.db.Exec(ctx, `
		UPDATE game_access_grants
		SET status = 'accepted', core_session_id = $1, accepted_at = now(), planned_ends_at = $2, grace_ends_at = $3, last_error = NULL
		WHERE id = $4
	`, coreSessionID, plannedEndsAt, graceEndsAt, grantID)
	if err != nil {
		return "", err
	}
	s.updateSessionExtendQRExpiry(ctx, grantID, graceEndsAt)
	_, err = s.db.Exec(ctx, `
		UPDATE pc_refs
		SET status_cache = 'occupied'
		WHERE id = $1
	`, order.PCID)
	if err != nil {
		return "", err
	}
	return grantID, nil
}

type queryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type activeGrantRow struct {
	ID              string
	CoreSessionID   string
	PlannedEndsAt   *time.Time
	DurationMinutes int
	DurationSeconds int
}

func activeGrantForPC(ctx context.Context, q queryRower, pcID string) (activeGrantRow, bool, error) {
	var grant activeGrantRow
	err := q.QueryRow(ctx, `
		SELECT id, COALESCE(core_session_id, ''), planned_ends_at, duration_minutes, duration_seconds
		FROM game_access_grants
		WHERE pc_ref_id = $1
		  AND status = 'accepted'
		  AND parent_grant_id IS NULL
		  AND COALESCE(grace_ends_at, planned_ends_at, accepted_at + make_interval(secs => duration_seconds), accepted_at + make_interval(mins => duration_minutes), now() + interval '1 minute') > now()
		ORDER BY accepted_at DESC NULLS LAST, created_at DESC
		LIMIT 1
	`, pcID).Scan(&grant.ID, &grant.CoreSessionID, &grant.PlannedEndsAt, &grant.DurationMinutes, &grant.DurationSeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return activeGrantRow{}, false, nil
	}
	if err != nil {
		return activeGrantRow{}, false, err
	}
	return grant, true, nil
}

func grantByID(ctx context.Context, q queryRower, grantID string) (activeGrantRow, bool, error) {
	var grant activeGrantRow
	err := q.QueryRow(ctx, `
		SELECT id, COALESCE(core_session_id, ''), planned_ends_at, duration_minutes, duration_seconds
		FROM game_access_grants
		WHERE id = $1 AND status = 'accepted' AND parent_grant_id IS NULL
		FOR UPDATE
	`, grantID).Scan(&grant.ID, &grant.CoreSessionID, &grant.PlannedEndsAt, &grant.DurationMinutes, &grant.DurationSeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return activeGrantRow{}, false, nil
	}
	if err != nil {
		return activeGrantRow{}, false, err
	}
	return grant, true, nil
}

// createSessionExtendURL creates a short-lived QR token that can only extend
// the grant that started the current PC session. The Agent displays this URL as
// a QR code; it must never derive an extension link from the static PC QR.
func (s *Server) createSessionExtendURL(ctx context.Context, clubID, pcID, grantID string, expiresAt time.Time) (string, error) {
	token, err := s.ensureSessionExtendToken(ctx, clubID, pcID, grantID, expiresAt)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(s.cfg.FrontendBaseURL, "/") + "/qr/" + token, nil
}

// ensureSessionExtendToken makes the extension flow robust when Cloud learns
// about a just-started LAN session before the Controller's next snapshot.
func (s *Server) ensureSessionExtendToken(ctx context.Context, clubID, pcID, grantID string, expiresAt time.Time) (string, error) {
	var token string
	err := s.db.QueryRow(ctx, `
		SELECT public_token FROM qr_codes
		WHERE session_grant_id=$1 AND type='session_extend' AND status='active' AND expires_at>now()
		ORDER BY created_at DESC LIMIT 1
	`, grantID).Scan(&token)
	if err == nil {
		return token, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	token = "se_" + randomHex(16)
	_, err = s.db.Exec(ctx, `
		INSERT INTO qr_codes (club_id, pc_ref_id, public_token, type, status, session_grant_id, expires_at)
		VALUES ($1, $2, $3, 'session_extend', 'active', $4, $5)
	`, clubID, pcID, token, grantID, expiresAt.UTC())
	if err != nil {
		return "", err
	}
	return token, nil
}

func (s *Server) updateSessionExtendQRExpiry(ctx context.Context, grantID string, expiresAt time.Time) {
	_, _ = s.db.Exec(ctx, `
		UPDATE qr_codes
		SET expires_at = $2
		WHERE session_grant_id = $1 AND type = 'session_extend' AND status = 'active'
	`, grantID, expiresAt.UTC())
}

func (s *Server) deactivateSessionExtendQR(ctx context.Context, grantID string) {
	_, _ = s.db.Exec(ctx, `
		UPDATE qr_codes
		SET status = 'inactive'
		WHERE session_grant_id = $1 AND type = 'session_extend' AND status = 'active'
	`, grantID)
}

func (s *Server) extendGrantSession(ctx context.Context, extensionGrantID, sessionGrantID, coreSessionID, clubID, pcID, externalPCID string, addSeconds int, source, paymentOrderID, invoiceID string) error {
	if addSeconds <= 0 {
		return fmt.Errorf("extension duration is required")
	}
	if coreSessionID == "" {
		return fmt.Errorf("core_session_id is required for extension")
	}

	// The Agent treats extension grant ids as idempotent.  The Controller must
	// do the same for its own parent-grant accounting: a retry after the Agent
	// accepted a command must not add those seconds a second time.
	var childStatus string
	err := s.db.QueryRow(ctx, `
		UPDATE game_access_grants
		SET status='applying', last_error=NULL
		WHERE id=$1 AND status='pending'
		RETURNING status
	`, extensionGrantID).Scan(&childStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		if err = s.db.QueryRow(ctx, `SELECT status FROM game_access_grants WHERE id=$1`, extensionGrantID).Scan(&childStatus); err != nil {
			return err
		}
		if childStatus == "extended" {
			return nil
		}
		if childStatus != "applying" {
			return fmt.Errorf("extension grant is not pending")
		}
	} else if err != nil {
		return err
	}

	// Remember the end that was in force before dispatching the command.  The
	// Agent emits session_extended as part of handling extend_session, so that
	// event can reach this Controller before the command response does.  Never
	// use the row's value after the command as an additive base: doing so adds
	// the same extension twice (once from the event and once below), leaving
	// mobile with a longer countdown than the Agent actually has.
	var previousEndsAt time.Time
	err = s.db.QueryRow(ctx, `
		SELECT GREATEST(
		  COALESCE(
		    planned_ends_at,
		    accepted_at + make_interval(secs => duration_seconds),
		    accepted_at + make_interval(mins => duration_minutes),
		    now()
		  ),
		  now()
		)
		FROM game_access_grants
		WHERE id=$1 AND status='accepted' AND parent_grant_id IS NULL
	`, sessionGrantID).Scan(&previousEndsAt)
	if err != nil {
		return err
	}

	extended, err := s.core.ExtendSession(ctx, coreSessionID, core.ExtendSessionCommand{
		RequestID:      "extend_" + extensionGrantID + "_" + randomHex(4),
		GrantID:        extensionGrantID,
		ClubID:         clubID,
		ExternalPCID:   externalPCID,
		AddSeconds:     addSeconds,
		Source:         source,
		PaymentOrderID: paymentOrderID,
		InvoiceID:      invoiceID,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		_, _ = s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET status='pending', last_error = $1
			WHERE id = $2 AND status='applying'
		`, err.Error(), extensionGrantID)
		return err
	}
	// Prefer the Agent's exact deadline.  HTTP/mock adapters may only return a
	// remaining counter, in which case calculate a fresh deadline from that
	// counter.  The pre-command deadline is a safe last fallback and, crucially,
	// is never read again after the Agent event may have updated the database.
	newEndsAt := previousEndsAt.Add(time.Duration(addSeconds) * time.Second)
	if extended.NewEndsAt != nil {
		newEndsAt = extended.NewEndsAt.UTC()
	} else if extended.RemainingSeconds > 0 {
		newEndsAt = time.Now().UTC().Add(time.Duration(extended.RemainingSeconds) * time.Second)
	}
	newGraceEndsAt := newEndsAt.Add(s.sessionGraceDuration())

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = tx.QueryRow(ctx, `SELECT status FROM game_access_grants WHERE id=$1 FOR UPDATE`, extensionGrantID).Scan(&childStatus); err != nil {
		return err
	}
	if childStatus == "extended" {
		return tx.Commit(ctx)
	}
	if childStatus != "applying" {
		return fmt.Errorf("extension grant changed state before confirmation")
	}

	_, err = tx.Exec(ctx, `
		UPDATE game_access_grants
		SET duration_seconds = duration_seconds + $1,
		    duration_minutes = CEIL((duration_seconds + $1) / 60.0)::int,
		    planned_ends_at = $2,
		    grace_ends_at = $3,
		    last_error = NULL
		WHERE id = $4
	`, addSeconds, newEndsAt, newGraceEndsAt, sessionGrantID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE pc_refs SET status_cache = 'occupied' WHERE id = $1`, pcID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE qr_codes q
		SET expires_at = COALESCE(g.grace_ends_at, g.planned_ends_at, q.expires_at)
		FROM game_access_grants g
		WHERE q.session_grant_id = g.id
		  AND g.id = $1
		  AND q.type = 'session_extend'
		  AND q.status = 'active'
	`, sessionGrantID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE game_access_grants extension_grant
		SET status = 'extended', core_session_id = $1, accepted_at = now(),
		    planned_ends_at = session_grant.planned_ends_at, grace_ends_at = session_grant.grace_ends_at, last_error = NULL
		FROM game_access_grants session_grant
		WHERE extension_grant.id = $2 AND extension_grant.status='applying' AND session_grant.id = $3
	`, coreSessionID, extensionGrantID, sessionGrantID)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Server) handleAdminPCs(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID, ok := s.resolveRequestClub(w, r, auth, "owner", "manager", "admin")
	if !ok {
		return
	}
	if err := s.expireElapsedGrants(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT p.id, p.external_pc_id, p.number, p.label,
		       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE p.status_cache END AS display_status,
		       z.id, z.name,
		       CASE WHEN p.status_cache = 'occupied' AND z.status <> 'maintenance' THEN g.id ELSE NULL END,
		       CASE
		         WHEN p.status_cache = 'occupied' AND z.status <> 'maintenance' THEN COALESCE(GREATEST(FLOOR(EXTRACT(EPOCH FROM (g.effective_ends_at - now())))::int, 0), 0)
		         ELSE 0
		       END
		FROM pc_refs p
		JOIN zones z ON z.id = p.zone_id
		LEFT JOIN LATERAL (
			SELECT id, COALESCE(planned_ends_at, accepted_at + make_interval(secs => duration_seconds), accepted_at + make_interval(mins => duration_minutes)) AS effective_ends_at
			FROM game_access_grants
			WHERE pc_ref_id = p.id AND status = 'accepted'
			ORDER BY accepted_at DESC NULLS LAST, created_at DESC
			LIMIT 1
		) g ON true
		WHERE p.club_id = $1 AND p.status_cache <> 'deleted' AND z.status <> 'deleted'
		ORDER BY p.number
	`, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	pcs := make([]map[string]any, 0)
	for rows.Next() {
		var id, externalID, label, status, zoneID, zone string
		var activeGrantID *string
		var number int
		var remainingSeconds int
		if err := rows.Scan(&id, &externalID, &number, &label, &status, &zoneID, &zone, &activeGrantID, &remainingSeconds); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		pcs = append(pcs, map[string]any{
			"id": id, "external_pc_id": externalID, "number": number, "label": label, "status": status, "zone_id": zoneID, "zone": zone,
			"active_grant_id": activeGrantID, "remaining_seconds": remainingSeconds,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"pcs": pcs})
}

func (s *Server) handleAdminCatalog(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID, ok := s.resolveRequestClub(w, r, auth, "owner", "manager", "admin")
	if !ok {
		return
	}
	if err := s.expireElapsedGrants(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pcRows, err := s.db.Query(r.Context(), `
		SELECT p.id, p.external_pc_id, p.number, p.label,
		       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE p.status_cache END AS display_status,
		       z.id, z.name,
		       CASE WHEN p.status_cache = 'occupied' AND z.status <> 'maintenance' THEN g.id ELSE NULL END,
		       CASE
		         WHEN p.status_cache = 'occupied' AND z.status <> 'maintenance' THEN COALESCE(GREATEST(FLOOR(EXTRACT(EPOCH FROM (g.effective_ends_at - now())))::int, 0), 0)
		         ELSE 0
		       END
		FROM pc_refs p
		JOIN zones z ON z.id = p.zone_id
		LEFT JOIN LATERAL (
			SELECT id, COALESCE(planned_ends_at, accepted_at + make_interval(secs => duration_seconds), accepted_at + make_interval(mins => duration_minutes)) AS effective_ends_at
			FROM game_access_grants
			WHERE pc_ref_id = p.id AND status = 'accepted'
			ORDER BY accepted_at DESC NULLS LAST, created_at DESC
			LIMIT 1
		) g ON true
		WHERE p.club_id = $1 AND p.status_cache <> 'deleted' AND z.status <> 'deleted'
		ORDER BY p.number
	`, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer pcRows.Close()

	pcs := make([]map[string]any, 0)
	for pcRows.Next() {
		var id, externalID, label, status, zoneID, zone string
		var activeGrantID *string
		var number int
		var remainingSeconds int
		if err := pcRows.Scan(&id, &externalID, &number, &label, &status, &zoneID, &zone, &activeGrantID, &remainingSeconds); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		pcs = append(pcs, map[string]any{
			"id": id, "external_pc_id": externalID, "number": number, "label": label, "status": status, "zone_id": zoneID, "zone": zone,
			"active_grant_id": activeGrantID, "remaining_seconds": remainingSeconds,
		})
	}

	tariffRows, err := s.db.Query(r.Context(), `
		SELECT t.id, t.zone_id, t.name, t.duration_minutes, t.price_tiyin
		FROM tariff_blocks t
		JOIN zones z ON z.id = t.zone_id
		WHERE t.status = 'active' AND t.club_id = $1 AND z.status = 'active'
		ORDER BY t.sort_order, t.duration_minutes
	`, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tariffRows.Close()

	tariffs := make([]map[string]any, 0)
	for tariffRows.Next() {
		var id, zoneID, name string
		var duration int
		var price int64
		if err := tariffRows.Scan(&id, &zoneID, &name, &duration, &price); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		tariffs = append(tariffs, map[string]any{
			"id": id, "zone_id": zoneID, "name": name, "duration_minutes": duration, "price_tiyin": price, "price_uzs": price / 100,
		})
	}

	zones, err := s.listZones(r.Context(), clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"club_id": clubID, "pcs": pcs, "zones": zones, "tariffs": tariffs})
}

func (s *Server) handleAdminPCStatus(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	pcID := r.PathValue("pc_id")
	var req adminPCStatusRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if pcID == "" || !isKnownPCStatus(req.Status) {
		writeError(w, http.StatusBadRequest, "pc_id and valid status are required")
		return
	}

	clubID, err := s.clubIDForEntity(r.Context(), "pc_refs", pcID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	var externalPCID string
	err = s.db.QueryRow(r.Context(), `
		SELECT external_pc_id
		FROM pc_refs
		WHERE id = $1 AND club_id = $2 AND status_cache <> 'deleted'
	`, pcID, clubID).Scan(&externalPCID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Cloud does not hold the Agent's LAN WebSocket when a primary Manager or
	// edge Controller is enrolled for this club. Queue the request there, just
	// as the Manager UI does. Without this branch the cloud dashboard attempted
	// to command its empty WebSocket map and reported an opaque internal error.
	primaryOwnsAgent, primaryLookupErr := s.primaryControllerOwnsAgent(r.Context(), clubID)
	if primaryLookupErr != nil {
		writeError(w, http.StatusInternalServerError, primaryLookupErr.Error())
		return
	}
	// Updating a local cache before a command reached the Agent made the UI
	// briefly claim "sleeping", then flip back on its next Cloud pull. Queue
	// the request instead; the primary Controller applies it and publishes the
	// actual Agent state.
	if s.managerNodeMode() || (s.cloudNodeMode() && primaryOwnsAgent) {
		commandID, err := s.enqueuePrimaryPCCommand(r.Context(), edgePCCommand{
			ClubID:        clubID,
			PCID:          pcID,
			ExternalPCID:  externalPCID,
			DesiredStatus: req.Status,
			Reason:        req.Reason,
		})
		if err != nil {
			writeError(w, http.StatusBadGateway, "command could not reach the primary Controller: "+err.Error())
			return
		}
		metadata, _ := json.Marshal(map[string]any{"status": req.Status, "reason": req.Reason, "command_id": commandID})
		_, _ = s.db.Exec(r.Context(), `
			INSERT INTO audit_logs (club_id, action, entity_type, entity_id, metadata)
			VALUES ($1, 'admin_pc_status_queued', 'pc_ref', $2, $3)
		`, clubID, pcID, metadata)
		writeJSON(w, http.StatusAccepted, map[string]any{"success": true, "pc_id": pcID, "status": "queued", "command_id": commandID})
		return
	}

	if err := s.applyPCStatusCommand(r.Context(), externalPCID, req.Status, req.Reason); err != nil {
		writeError(w, http.StatusConflict, "PC command failed: "+err.Error())
		return
	}
	// For sleep, wait for Agent Core's state event instead of treating the command
	// acknowledgement as a completed power-state transition. Other manager states
	// are synchronous Agent operations and keep the existing immediate cache update.
	if req.Status != "sleeping" {
		if _, err := s.db.Exec(r.Context(), `UPDATE pc_refs SET status_cache = $1 WHERE id = $2 AND club_id = $3`, req.Status, pcID, clubID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	metadata, _ := json.Marshal(map[string]any{"status": req.Status, "reason": req.Reason})
	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO audit_logs (club_id, action, entity_type, entity_id, metadata)
		VALUES ($1, 'admin_pc_status', 'pc_ref', $2, $3)
	`, clubID, pcID, metadata)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "pc_id": pcID, "status": req.Status})
}

// primaryControllerOwnsAgent reports whether an enrolled Manager or edge
// Controller is responsible for this club's local Agent connections. Cloud
// must queue commands in that topology instead of addressing an Agent socket
// that only exists inside the club LAN.
func (s *Server) primaryControllerOwnsAgent(ctx context.Context, clubID string) (bool, error) {
	if !s.cloudNodeMode() {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM controller_nodes
			WHERE club_id = $1 AND status = 'active' AND node_mode IN ('edge', 'manager')
		)
	`, clubID).Scan(&exists)
	return exists, err
}

// handleAdminPCWake uses the same server-owned, authenticated LAN relay as a
// paid session start. The manager receives an acknowledgement after the magic
// packet is accepted; the PC appears online later when Agent Core reconnects.
func (s *Server) handleAdminPCWake(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	pcID := strings.TrimSpace(r.PathValue("pc_id"))
	if pcID == "" {
		writeError(w, http.StatusBadRequest, "pc_id is required")
		return
	}
	clubID, err := s.clubIDForEntity(r.Context(), "pc_refs", pcID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	var externalPCID string
	err = s.db.QueryRow(r.Context(), `
		SELECT external_pc_id
		FROM pc_refs
		WHERE id = $1 AND status_cache <> 'deleted'
	`, pcID).Scan(&externalPCID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.wakePC == nil {
		writeError(w, http.StatusConflict, "wake-on-LAN is not configured for this club")
		return
	}
	if err := s.wakePC(r.Context(), externalPCID); err != nil {
		writeError(w, http.StatusConflict, "wake failed: "+err.Error())
		return
	}
	metadata, _ := json.Marshal(map[string]any{"external_pc_id": externalPCID})
	_, _ = s.db.Exec(r.Context(), `
		INSERT INTO audit_logs (club_id, action, entity_type, entity_id, metadata)
		VALUES ($1, 'admin_pc_wake', 'pc_ref', $2, $3)
	`, clubID, pcID, metadata)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "pc_id": pcID, "status": "wake_requested"})
}

// handleAdminFailoverStatus provides the owner with an auditable view of the
// current Controller role. It exposes no tokens or LAN routes; the lease owner
// is the sole source of truth for which node may deliver Agent commands.
func (s *Server) handleAdminFailoverStatus(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID, ok := s.resolveRequestClub(w, r, auth, "owner", "manager", "admin")
	if !ok {
		return
	}
	nodes, err := s.db.Query(r.Context(), `
        SELECT node_id, node_name, node_mode, last_seen_at, status
        FROM controller_nodes
        WHERE club_id = $1
        ORDER BY CASE node_mode WHEN 'edge' THEN 0 ELSE 1 END, node_name, node_id
    `, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer nodes.Close()
	nodePayload := make([]map[string]any, 0)
	now := time.Now().UTC()
	for nodes.Next() {
		var nodeID, nodeName, nodeMode, status string
		var lastSeen *time.Time
		if err := nodes.Scan(&nodeID, &nodeName, &nodeMode, &lastSeen, &status); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		healthy := lastSeen != nil && lastSeen.After(now.Add(-controllerNodeHealthTTL)) && status == "active"
		nodePayload = append(nodePayload, map[string]any{
			"node_id": nodeID, "name": nodeName, "mode": nodeMode, "status": status,
			"last_seen_at": lastSeen, "healthy": healthy,
		})
	}
	if err := nodes.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	leases, err := s.db.Query(r.Context(), `
        SELECT external_pc_id, node_id, agent_connection_id, acquired_at, renewed_at, lease_expires_at
        FROM controller_agent_leases
        WHERE club_id = $1 AND lease_expires_at > now()
        ORDER BY external_pc_id
    `, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer leases.Close()
	leasePayload := make([]map[string]any, 0)
	for leases.Next() {
		var pcID, nodeID, connectionID string
		var acquiredAt, renewedAt, expiresAt time.Time
		if err := leases.Scan(&pcID, &nodeID, &connectionID, &acquiredAt, &renewedAt, &expiresAt); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		leasePayload = append(leasePayload, map[string]any{
			"external_pc_id": pcID, "node_id": nodeID, "agent_connection_id": connectionID,
			"acquired_at": acquiredAt, "renewed_at": renewedAt, "expires_at": expiresAt,
		})
	}
	if err := leases.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"club_id": clubID, "nodes": nodePayload, "agent_leases": leasePayload})
}

func (s *Server) handleAdminOrders(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID, ok := s.resolveRequestClub(w, r, auth, "owner", "manager", "admin")
	if !ok {
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT po.id, po.invoice_id, po.provider, po.provider_payment_id, po.amount_tiyin, po.duration_minutes, po.duration_seconds,
		       po.status, po.provider_status, po.checkout_url, po.receipt_url, po.receipt_kind, po.fiscal_status,
		       po.split_platform_amount_tiyin, po.split_club_amount_tiyin, po.created_at,
		       p.label, COALESCE(t.name, 'Своя сумма')
		FROM payment_orders po
		JOIN pc_refs p ON p.id = po.pc_ref_id
		LEFT JOIN tariff_blocks t ON t.id = po.tariff_block_id
		WHERE po.club_id = $1
		ORDER BY po.created_at DESC
		LIMIT 50
	`, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	orders := make([]map[string]any, 0)
	for rows.Next() {
		var id, invoiceID, provider, status, receiptKind, fiscalStatus, pcLabel, tariffName string
		var providerPaymentID, providerStatus, checkoutURL, receiptURL *string
		var amount, splitPlatformAmount, splitClubAmount int64
		var duration, durationSeconds int
		var createdAt time.Time
		if err := rows.Scan(
			&id, &invoiceID, &provider, &providerPaymentID, &amount, &duration, &durationSeconds, &status, &providerStatus,
			&checkoutURL, &receiptURL, &receiptKind, &fiscalStatus, &splitPlatformAmount, &splitClubAmount,
			&createdAt, &pcLabel, &tariffName,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		orders = append(orders, map[string]any{
			"id": id, "invoice_id": invoiceID, "provider": provider, "provider_payment_id": providerPaymentID,
			"amount_tiyin": amount, "amount_uzs": amount / 100,
			"duration_minutes": duration, "duration_seconds": durationSeconds, "status": status, "provider_status": providerStatus, "checkout_url": checkoutURL,
			"receipt_url": receiptURL, "receipt_kind": receiptKind, "fiscal_status": fiscalStatus,
			"split_platform_amount_tiyin": splitPlatformAmount, "split_club_amount_tiyin": splitClubAmount,
			"pc_label": pcLabel, "tariff": tariffName, "created_at": createdAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": orders})
}

func (s *Server) handleAdminGrants(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID, ok := s.resolveRequestClub(w, r, auth, "owner", "manager", "admin")
	if !ok {
		return
	}
	if err := s.expireElapsedGrants(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT g.id, g.duration_minutes, g.duration_seconds, g.status, g.core_session_id, g.source, g.accepted_at,
		       g.planned_ends_at, g.ended_at, g.end_reason, g.remaining_minutes, g.remaining_seconds, g.last_error, g.created_at, p.label,
		       COALESCE(b.seconds_balance, 0),
		       EXISTS (SELECT 1 FROM player_time_ledger l WHERE l.idempotency_key='session-return:' || g.id::text)
		FROM game_access_grants g
		JOIN pc_refs p ON p.id = g.pc_ref_id
		LEFT JOIN payment_orders po ON po.id = g.payment_order_id
		LEFT JOIN player_club_balances b ON b.player_id = COALESCE(g.player_id, po.player_id) AND b.club_id = g.club_id
		WHERE g.club_id = $1
		ORDER BY g.created_at DESC
		LIMIT 50
	`, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	grants := make([]map[string]any, 0)
	for rows.Next() {
		var id, status, source, pcLabel string
		var coreSessionID, endReason, lastError *string
		var acceptedAt, plannedEndsAt, endedAt *time.Time
		var duration, durationSeconds, remainingMinutes, remainingSeconds, profileBalanceSeconds int
		var remainderRecorded bool
		var createdAt time.Time
		if err := rows.Scan(
			&id, &duration, &durationSeconds, &status, &coreSessionID, &source, &acceptedAt, &plannedEndsAt,
			&endedAt, &endReason, &remainingMinutes, &remainingSeconds, &lastError, &createdAt, &pcLabel,
			&profileBalanceSeconds, &remainderRecorded,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		grants = append(grants, map[string]any{
			"id": id, "duration_minutes": duration, "duration_seconds": durationSeconds, "status": status, "core_session_id": coreSessionID, "source": source,
			"accepted_at": acceptedAt, "planned_ends_at": plannedEndsAt, "ended_at": endedAt, "end_reason": endReason,
			"remaining_minutes": remainingMinutes, "remaining_seconds": remainingSeconds, "remainder_recorded": remainderRecorded,
			"profile_balance_seconds": profileBalanceSeconds, "last_error": lastError, "created_at": createdAt, "pc_label": pcLabel,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

func (s *Server) handleAdminEndGrant(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	grantID := r.PathValue("grant_id")
	var req endGrantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if grantID == "" {
		writeError(w, http.StatusBadRequest, "grant_id is required")
		return
	}
	reason := defaultString(req.Reason, "admin_request")
	var coreSessionID *string
	var clubID string
	var externalPCID string
	var remainingSeconds int
	err := s.db.QueryRow(r.Context(), `
		SELECT g.core_session_id,
		       g.club_id,
		       p.external_pc_id,
		       CASE
		         WHEN g.status = 'accepted' THEN GREATEST(
		           CEIL(EXTRACT(EPOCH FROM (
		             COALESCE(g.planned_ends_at, g.accepted_at + make_interval(secs => g.duration_seconds), g.accepted_at + make_interval(mins => g.duration_minutes), now()) - now()
		           )))::int,
		           0
		         )
		         ELSE 0
		       END
		FROM game_access_grants g
		JOIN pc_refs p ON p.id = g.pc_ref_id
		WHERE g.id = $1
	`, grantID).Scan(&coreSessionID, &clubID, &externalPCID, &remainingSeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "grant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	if strings.TrimSpace(req.RecipientPhone) != "" && !req.RecipientConsent {
		writeError(w, http.StatusBadRequest, "recipient consent is required")
		return
	}
	if coreSessionID != nil && *coreSessionID != "" {
		if _, err := s.core.EndSession(r.Context(), *coreSessionID, core.EndSessionCommand{
			RequestID:    "end_" + grantID + "_" + randomHex(4),
			ExternalPCID: externalPCID,
			// The Agent contract accepts only its fixed end-reason values. The
			// administrator-facing reason is still recorded below in Clubpay, but
			// must not be sent verbatim to the Agent (for example "admin_request").
			Reason:    agentEndReason(reason),
			EndedBy:   map[string]string{"type": "admin", "id": "mvp-admin"},
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			writeError(w, http.StatusBadGateway, "agent did not confirm session end: "+err.Error())
			return
		}
	}

	if req.RemainingSeconds > 0 {
		remainingSeconds = req.RemainingSeconds
	} else if req.RemainingMinutes > 0 {
		remainingSeconds = req.RemainingMinutes * 60
	}
	result, err := s.finishGrant(r.Context(), grantID, reason, remainingSeconds)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.attachExistingVoucher(r.Context(), grantID, result); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if strings.TrimSpace(req.RecipientPhone) != "" {
		if voucher, ok := result["voucher"].(map[string]any); ok {
			code, _ := voucher["code"].(string)
			seconds, _ := voucher["seconds_left"].(int)
			delivery, _ := s.attachVoucherRecipientAndSend(r.Context(), fmt.Sprint(voucher["id"]), code, seconds, req.RecipientPhone, "manager_panel")
			result["voucher_delivery"] = delivery
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// handleAdminGrantBalanceReconcile rebuilds the affected player's fast balance
// cache from the immutable ledger. It is deliberately scoped to a grant instead
// of accepting a phone number, so an operator cannot accidentally reconcile a
// different player's account while investigating a session.
func (s *Server) handleAdminGrantBalanceReconcile(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	grantID := strings.TrimSpace(r.PathValue("grant_id"))
	if grantID == "" {
		writeError(w, http.StatusBadRequest, "grant_id is required")
		return
	}

	var clubID, playerID string
	err := s.db.QueryRow(r.Context(), `
		SELECT g.club_id::text, COALESCE(g.player_id, po.player_id)::text
		FROM game_access_grants g
		LEFT JOIN payment_orders po ON po.id=g.payment_order_id
		WHERE g.id=$1 AND COALESCE(g.player_id, po.player_id) IS NOT NULL
	`, grantID).Scan(&clubID, &playerID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "profile grant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	if err := s.repairProfileBalanceProjection(r.Context(), playerID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var seconds int
	if err := s.db.QueryRow(r.Context(), `SELECT COALESCE(seconds_balance,0) FROM player_club_balances WHERE player_id=$1 AND club_id=$2`, playerID, clubID).Scan(&seconds); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	metadata, _ := json.Marshal(map[string]any{"grant_id": grantID, "player_id": playerID, "seconds_balance": seconds})
	_, _ = s.db.Exec(r.Context(), `INSERT INTO audit_logs(club_id,user_id,action,entity_type,entity_id,metadata) VALUES($1,$2,'admin_player_balance_reconciled','game_access_grant',$3,$4)`, clubID, auth.UserID, grantID, metadata)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "grant_id": grantID, "seconds_balance": seconds})
}

// handleAdminGrantBalanceRepair reverses only ledger entries which could never
// have represented spendable time. It does not touch purchases or ordinary
// root-session returns. The correction is immutable and idempotent.
func (s *Server) handleAdminGrantBalanceRepair(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	grantID := strings.TrimSpace(r.PathValue("grant_id"))
	if grantID == "" {
		writeError(w, http.StatusBadRequest, "grant_id is required")
		return
	}
	var clubID, playerID string
	err := s.db.QueryRow(r.Context(), `
		SELECT g.club_id::text, COALESCE(g.player_id, po.player_id)::text
		FROM game_access_grants g
		LEFT JOIN payment_orders po ON po.id=g.payment_order_id
		WHERE g.id=$1 AND COALESCE(g.player_id, po.player_id) IS NOT NULL
	`, grantID).Scan(&clubID, &playerID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "profile grant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	repaired, secondsRemoved, secondsBalance, err := s.repairKnownProfileLedgerInflation(r.Context(), playerID, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	metadata, _ := json.Marshal(map[string]any{
		"grant_id": grantID, "player_id": playerID, "repaired_entries": repaired,
		"seconds_removed": secondsRemoved, "seconds_balance": secondsBalance,
	})
	_, _ = s.db.Exec(r.Context(), `INSERT INTO audit_logs(club_id,user_id,action,entity_type,entity_id,metadata) VALUES($1,$2,'admin_player_balance_integrity_repaired','game_access_grant',$3,$4)`, clubID, auth.UserID, grantID, metadata)
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "grant_id": grantID, "repaired_entries": repaired,
		"seconds_removed": secondsRemoved, "seconds_balance": secondsBalance,
	})
}

// repairKnownProfileLedgerInflation repairs only two impossible patterns left
// by retired Controller logic: a returned balance after an earlier start
// refund, and a returned balance on a child extension. Extensions amend the
// root grant, which owns the single session countdown and its return.
func (s *Server) repairKnownProfileLedgerInflation(ctx context.Context, playerID, clubID string) (repaired, secondsRemoved, secondsBalance int, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	defer tx.Rollback(ctx)
	units, reference, err := s.lockTimeValue(ctx, tx, playerID, clubID)
	if err != nil {
		return 0, 0, 0, err
	}
	type badReturn struct {
		ledgerID, grantID string
		seconds           int
		units             int64
	}
	rows, err := tx.Query(ctx, `
		SELECT l.id::text, COALESCE(l.game_access_grant_id::text,''), l.seconds_delta,
		       COALESCE(NULLIF(l.time_value_delta,0), l.seconds_delta::bigint * $3)
		FROM player_time_ledger l
		LEFT JOIN game_access_grants g ON g.id=l.game_access_grant_id
		WHERE l.player_id=$1 AND l.club_id=$2
		  AND l.kind='session_remaining' AND l.seconds_delta > 0
		  AND NOT EXISTS (
			SELECT 1 FROM player_time_ledger reversal
			WHERE reversal.idempotency_key='integrity-reversal:' || l.id::text
		  )
		  AND (
			g.parent_grant_id IS NOT NULL
			OR EXISTS (
				SELECT 1 FROM player_time_ledger refund
				WHERE refund.game_access_grant_id=l.game_access_grant_id
				  AND refund.player_id=l.player_id AND refund.club_id=l.club_id
				  AND refund.kind='session_start_refund'
			)
		  )
		FOR UPDATE OF l
	`, playerID, clubID, reference)
	if err != nil {
		return 0, 0, 0, err
	}
	bad := make([]badReturn, 0)
	var unitsToRemove int64
	for rows.Next() {
		var entry badReturn
		if err := rows.Scan(&entry.ledgerID, &entry.grantID, &entry.seconds, &entry.units); err != nil {
			rows.Close()
			return 0, 0, 0, err
		}
		if entry.units <= 0 || unitsToRemove > math.MaxInt64-entry.units {
			rows.Close()
			return 0, 0, 0, fmt.Errorf("invalid profile ledger correction")
		}
		unitsToRemove += entry.units
		bad = append(bad, entry)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, 0, err
	}
	rows.Close()
	if unitsToRemove > units {
		return 0, 0, 0, fmt.Errorf("profile ledger correction exceeds current balance")
	}
	for _, entry := range bad {
		_, err = tx.Exec(ctx, `
			INSERT INTO player_time_ledger(player_id,club_id,seconds_delta,kind,game_access_grant_id,idempotency_key,time_value_delta)
			VALUES($1,$2,$3,'balance_integrity_reversal',NULLIF($4,'')::uuid,$5,$6)
			ON CONFLICT(idempotency_key) DO NOTHING
		`, playerID, clubID, -entry.seconds, entry.grantID, "integrity-reversal:"+entry.ledgerID, -entry.units)
		if err != nil {
			return 0, 0, 0, err
		}
		repaired++
		secondsRemoved += entry.seconds
	}
	remainingUnits := units - unitsToRemove
	secondsBalance, err = timeAtRate(remainingUnits, reference)
	if err != nil {
		return 0, 0, 0, err
	}
	if _, err = tx.Exec(ctx, `UPDATE player_club_balances SET time_value_units=$3,reference_price_tiyin=$4,seconds_balance=$5,updated_at=now() WHERE player_id=$1 AND club_id=$2`, playerID, clubID, remainingUnits, reference, secondsBalance); err != nil {
		return 0, 0, 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, 0, 0, err
	}
	return repaired, secondsRemoved, secondsBalance, nil
}

// handleAdminGrantPlayerLedger exposes a narrowly scoped, read-only audit trail
// for investigating a profile session. It intentionally starts from a grant ID
// (not an arbitrary phone number) and returns no authentication or payment data.
func (s *Server) handleAdminGrantPlayerLedger(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	grantID := strings.TrimSpace(r.PathValue("grant_id"))
	if grantID == "" {
		writeError(w, http.StatusBadRequest, "grant_id is required")
		return
	}
	var clubID, playerID string
	err := s.db.QueryRow(r.Context(), `
		SELECT g.club_id::text, COALESCE(g.player_id, po.player_id)::text
		FROM game_access_grants g
		LEFT JOIN payment_orders po ON po.id=g.payment_order_id
		WHERE g.id=$1 AND COALESCE(g.player_id, po.player_id) IS NOT NULL
	`, grantID).Scan(&clubID, &playerID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "profile grant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT id::text, seconds_delta, kind, COALESCE(game_access_grant_id::text,''),
		       COALESCE(time_value_delta,0), created_at
		FROM player_time_ledger
		WHERE player_id=$1 AND club_id=$2
		ORDER BY created_at DESC
		LIMIT 100
	`, playerID, clubID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	entries := make([]map[string]any, 0)
	for rows.Next() {
		var id, entryGrantID, kind string
		var seconds int
		var units int64
		var createdAt time.Time
		if err := rows.Scan(&id, &seconds, &kind, &entryGrantID, &units, &createdAt); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		entries = append(entries, map[string]any{
			"id": id, "seconds_delta": seconds, "kind": kind, "grant_id": entryGrantID,
			"time_value_delta": units, "created_at": createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grant_id": grantID, "entries": entries})
}

// handleAgentEndSession is the player-facing equivalent of the admin "end session" action.
// The Agent is authenticated with CORE_TOKEN, but can end only the current session bound to its own
// external_pc_id. A signed-in player's remaining time is returned to their Clubpay balance; a guest
// receives the legacy voucher fallback.
func (s *Server) handleAgentEndSession(w http.ResponseWriter, r *http.Request) {
	if !s.requireCore(w, r) {
		return
	}
	var req agentEndSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.ExternalPCID = strings.TrimSpace(req.ExternalPCID)
	req.CoreSessionID = strings.TrimSpace(req.CoreSessionID)
	req.RecipientPhone = strings.TrimSpace(req.RecipientPhone)
	if req.ExternalPCID == "" || req.CoreSessionID == "" {
		writeError(w, http.StatusBadRequest, "external_pc_id and core_session_id are required")
		return
	}
	// The kiosk no longer asks every player for a phone number when a session is
	// ended. A phone is optional legacy voucher-delivery data; require consent
	// only if one was actually supplied.
	if req.RecipientPhone != "" && !req.RecipientConsent {
		writeError(w, http.StatusBadRequest, "recipient consent is required")
		return
	}

	var grantID, externalPCID string
	err := s.db.QueryRow(r.Context(), `
		SELECT g.id, p.external_pc_id
		FROM game_access_grants g
		JOIN pc_refs p ON p.id = g.pc_ref_id
		WHERE g.core_session_id = $1
		  AND p.external_pc_id = $2
		  AND g.status = 'accepted'
		ORDER BY g.accepted_at DESC NULLS LAST, g.created_at DESC
		LIMIT 1
	`, req.CoreSessionID, req.ExternalPCID).Scan(&grantID, &externalPCID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "active session not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	endResult, err := s.core.EndSession(r.Context(), req.CoreSessionID, core.EndSessionCommand{
		RequestID:    "client_end_" + grantID + "_" + randomHex(4),
		ExternalPCID: externalPCID,
		Reason:       "CLIENT_LEFT",
		EndedBy:      map[string]string{"type": "client", "id": "kiosk"},
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "agent did not confirm session end: "+err.Error())
		return
	}

	remainingSeconds := endResult.RemainingSeconds
	if remainingSeconds <= 0 {
		// A client-initiated end is always early by intent. Some Agents confirm
		// the command but omit remaining_seconds, so derive it from the active
		// ClubPay grant before marking the session ended.
		remainingSeconds = s.remainingSecondsForAcceptedGrant(r.Context(), grantID)
	}
	result, err := s.finishGrant(r.Context(), grantID, "client_left", remainingSeconds)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.attachExistingVoucher(r.Context(), grantID, result); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if voucher, ok := result["voucher"].(map[string]any); ok && req.RecipientPhone != "" {
		code, _ := voucher["code"].(string)
		seconds, _ := voucher["seconds_left"].(int)
		delivery, _ := s.attachVoucherRecipientAndSend(r.Context(), fmt.Sprint(voucher["id"]), code, seconds, req.RecipientPhone, "kiosk_client")
		result["voucher_delivery"] = delivery
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleCashSession(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	var req cashSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.PCID == "" || (req.TariffBlockID == "" && req.AmountUZS <= 0) {
		writeError(w, http.StatusBadRequest, "pc_id and package or amount_uzs are required")
		return
	}
	if req.AmountUZS < 0 {
		writeError(w, http.StatusBadRequest, "amount_uzs must be positive")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if !isCashReason(reason) {
		writeError(w, http.StatusBadRequest, "valid cash reason is required")
		return
	}

	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)

	var clubID, externalPCID, pcStatus string
	var amount, hourlyPriceTiyin int64
	var duration, durationSeconds int
	err = tx.QueryRow(ctx, `
		SELECT p.club_id, p.external_pc_id, p.status_cache, z.hourly_price_tiyin
		FROM pc_refs p
		JOIN zones z ON z.id = p.zone_id
		WHERE p.id = $1 AND p.status_cache <> 'deleted' AND z.status = 'active'
	`, req.PCID).Scan(&clubID, &externalPCID, &pcStatus, &hourlyPriceTiyin)
	if err != nil {
		writeError(w, http.StatusBadRequest, "pc not found")
		return
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, "owner", "manager", "admin"); !ok {
		return
	}
	var extensionGrant activeGrantRow
	extendExisting := false
	if !isPayablePCStatus(pcStatus) {
		if pcStatus != "occupied" {
			writeError(w, http.StatusConflict, "PC is not available")
			return
		}
		var ok bool
		extensionGrant, ok, err = activeGrantForPC(ctx, tx, req.PCID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok || extensionGrant.CoreSessionID == "" {
			writeError(w, http.StatusConflict, "active session for extension not found")
			return
		}
		extendExisting = true
	}
	var tariffIDArg any
	if req.AmountUZS > 0 {
		amountTiyin := req.AmountUZS * 100
		amount = amountTiyin
		durationSeconds = secondsForAmount(amountTiyin, hourlyPriceTiyin)
		duration = secondsToMinutesCeil(durationSeconds)
	} else {
		err = tx.QueryRow(ctx, `
			SELECT t.price_tiyin, t.duration_minutes
			FROM tariff_blocks t
			JOIN pc_refs p ON p.zone_id = t.zone_id
			JOIN zones z ON z.id = p.zone_id
			WHERE p.id = $1 AND t.id = $2 AND t.status = 'active' AND z.status = 'active'
		`, req.PCID, req.TariffBlockID).Scan(&amount, &duration)
		durationSeconds = duration * 60
		if err != nil {
			writeError(w, http.StatusBadRequest, "pc/package mismatch")
			return
		}
		tariffIDArg = req.TariffBlockID
	}

	var cashID string
	err = tx.QueryRow(ctx, `
		INSERT INTO cash_payments (club_id, admin_user_id, pc_ref_id, tariff_block_id, amount_tiyin, duration_minutes, duration_seconds, reason, fiscal_reference)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING id
	`, clubID, auth.UserID, req.PCID, tariffIDArg, amount, duration, durationSeconds, reason, req.FiscalReference).Scan(&cashID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if extendExisting {
		var extensionGrantID string
		err = tx.QueryRow(ctx, `
			INSERT INTO game_access_grants (
				club_id, pc_ref_id, cash_payment_id, parent_grant_id,
				duration_minutes, duration_seconds, status, core_session_id, source
			)
			VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7, 'session_extend')
			RETURNING id
		`, clubID, req.PCID, cashID, extensionGrant.ID, duration, durationSeconds, extensionGrant.CoreSessionID).Scan(&extensionGrantID)
		if err != nil {
			writeCashPersistenceError(w, err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.logCashPayment(ctx, clubID, auth.UserID, cashID, req.PCID, amount, durationSeconds, reason)
		if err := s.extendGrantSession(ctx, extensionGrantID, extensionGrant.ID, extensionGrant.CoreSessionID, clubID, req.PCID, externalPCID, durationSeconds, "cash", "", ""); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"cash_payment_id": cashID, "grant_id": extensionGrantID, "extended": true})
		return
	}

	var grantID string
	err = tx.QueryRow(ctx, `
		INSERT INTO game_access_grants (club_id, pc_ref_id, cash_payment_id, duration_minutes, duration_seconds, status, source)
		VALUES ($1, $2, $3, $4, $5, 'pending', 'cash')
		RETURNING id
	`, clubID, req.PCID, cashID, duration, durationSeconds).Scan(&grantID)
	if err != nil {
		writeCashPersistenceError(w, err)
		return
	}

	extendToken := "se_" + randomHex(16)
	extendExpiry := time.Now().UTC().Add(time.Duration(durationSeconds)*time.Second + s.sessionGraceDuration())
	_, err = tx.Exec(ctx, `
		INSERT INTO qr_codes (club_id, pc_ref_id, public_token, type, status, session_grant_id, expires_at)
		VALUES ($1, $2, $3, 'session_extend', 'active', $4, $5)
	`, clubID, req.PCID, extendToken, grantID, extendExpiry)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	extendURL := strings.TrimRight(s.cfg.FrontendBaseURL, "/") + "/qr/" + extendToken

	// The pending grant trigger holds the CPB advisory lock until commit.
	// Publish the pending reservation before the WebSocket command gate takes
	// that same lock on another connection; otherwise cash start deadlocks.
	if err = tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	startResult, err := s.core.StartSession(ctx, core.StartSessionCommand{
		RequestID:       "start_" + grantID,
		GrantID:         grantID,
		ClubID:          clubID,
		PCID:            req.PCID,
		PCExternalID:    externalPCID,
		DurationSeconds: durationSeconds,
		DurationMinutes: duration,
		GraceSeconds:    s.cfg.SessionGraceSeconds,
		Source:          "cash",
		ExtendURL:       extendURL,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	})
	startErr := err
	tx, err = s.db.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer tx.Rollback(ctx)
	err = startErr

	if err != nil {
		_, _ = tx.Exec(ctx, `UPDATE qr_codes SET status = 'inactive' WHERE session_grant_id = $1 AND type = 'session_extend'`, grantID)
		_, _ = tx.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'start_failed', last_error = $1
			WHERE id = $2
		`, err.Error(), grantID)
		_ = tx.Commit(ctx)
		s.logCashPayment(ctx, clubID, auth.UserID, cashID, req.PCID, amount, durationSeconds, reason)
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	coreSessionID := startResult.CoreSessionID
	if coreSessionID == "" {
		coreSessionID = "core-session-" + grantID
	}
	plannedEndsAt := startResult.EndsAt
	if plannedEndsAt == nil {
		endsAt := time.Now().UTC().Add(time.Duration(durationSeconds) * time.Second)
		plannedEndsAt = &endsAt
	}
	graceEndsAt := plannedEndsAt.Add(s.sessionGraceDuration())
	_, _ = tx.Exec(ctx, `UPDATE qr_codes SET expires_at = $2 WHERE session_grant_id = $1 AND type = 'session_extend' AND status = 'active'`, grantID, graceEndsAt.UTC())

	_, err = tx.Exec(ctx, `
		UPDATE game_access_grants
		SET status = 'accepted', core_session_id = $1, accepted_at = now(), planned_ends_at = $2, grace_ends_at = $3
		WHERE id = $4
	`, coreSessionID, plannedEndsAt, graceEndsAt, grantID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, err = tx.Exec(ctx, `
		UPDATE pc_refs
		SET status_cache = 'occupied'
		WHERE id = $1
	`, req.PCID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.logCashPayment(ctx, clubID, auth.UserID, cashID, req.PCID, amount, durationSeconds, reason)
	writeJSON(w, http.StatusCreated, map[string]any{"cash_payment_id": cashID, "grant_id": grantID, "core_session_id": coreSessionID, "duration_seconds": durationSeconds})
}

func (s *Server) handleOwnerSummary(w http.ResponseWriter, r *http.Request) {
	auth, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	clubID, ok := s.resolveRequestClub(w, r, auth, "owner", "manager")
	if !ok {
		return
	}
	if err := s.expireElapsedGrants(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var summary struct {
		OnlineRevenueTiyin     int64 `json:"online_revenue_tiyin"`
		CashRevenueTiyin       int64 `json:"cash_revenue_tiyin"`
		ClubOnlineRevenueTiyin int64 `json:"club_online_revenue_tiyin"`
		PlatformFeeTiyin       int64 `json:"platform_fee_tiyin"`
		PaidOrders             int   `json:"paid_orders"`
		CashSessions           int   `json:"cash_sessions"`
		ActiveGrants           int   `json:"active_grants"`
	}
	err := s.db.QueryRow(r.Context(), `
		SELECT
			COALESCE((SELECT SUM(amount_tiyin) FROM payment_orders WHERE status = 'paid' AND club_id = $1), 0),
			COALESCE((SELECT SUM(amount_tiyin) FROM cash_payments WHERE club_id = $1), 0),
			COALESCE((SELECT SUM(
				CASE
					WHEN split_platform_amount_tiyin > 0 OR split_club_amount_tiyin > 0 THEN split_club_amount_tiyin
					ELSE amount_tiyin
				END
			) FROM payment_orders WHERE status = 'paid' AND club_id = $1), 0),
			COALESCE((SELECT SUM(split_platform_amount_tiyin) FROM payment_orders WHERE status = 'paid' AND club_id = $1), 0),
			COALESCE((SELECT COUNT(*)::int FROM payment_orders WHERE status = 'paid' AND club_id = $1), 0),
			COALESCE((SELECT COUNT(*)::int FROM cash_payments WHERE club_id = $1), 0),
			COALESCE((SELECT COUNT(*)::int FROM game_access_grants WHERE status = 'accepted' AND club_id = $1), 0)
	`, clubID).Scan(
		&summary.OnlineRevenueTiyin,
		&summary.CashRevenueTiyin,
		&summary.ClubOnlineRevenueTiyin,
		&summary.PlatformFeeTiyin,
		&summary.PaidOrders,
		&summary.CashSessions,
		&summary.ActiveGrants,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	clubTotalRevenueTiyin := summary.ClubOnlineRevenueTiyin + summary.CashRevenueTiyin
	writeJSON(w, http.StatusOK, map[string]any{
		"club_id":                   clubID,
		"online_revenue_tiyin":      summary.OnlineRevenueTiyin,
		"online_revenue_uzs":        summary.OnlineRevenueTiyin / 100,
		"cash_revenue_tiyin":        summary.CashRevenueTiyin,
		"cash_revenue_uzs":          summary.CashRevenueTiyin / 100,
		"club_online_revenue_tiyin": summary.ClubOnlineRevenueTiyin,
		"club_online_revenue_uzs":   summary.ClubOnlineRevenueTiyin / 100,
		"platform_fee_tiyin":        summary.PlatformFeeTiyin,
		"platform_fee_uzs":          summary.PlatformFeeTiyin / 100,
		"club_total_revenue_tiyin":  clubTotalRevenueTiyin,
		"club_total_revenue_uzs":    clubTotalRevenueTiyin / 100,
		"paid_orders":               summary.PaidOrders,
		"cash_sessions":             summary.CashSessions,
		"active_grants":             summary.ActiveGrants,
	})
}

func (s *Server) logCashPayment(ctx context.Context, clubID, actorID, cashID, pcID string, amountTiyin int64, durationSeconds int, reason string) {
	metadata, err := json.Marshal(map[string]any{
		"amount_tiyin":     amountTiyin,
		"duration_seconds": durationSeconds,
		"reason":           reason,
		"pc_id":            pcID,
	})
	if err != nil {
		return
	}
	_, _ = s.db.Exec(ctx, `
		INSERT INTO audit_logs (club_id, actor_user_id, action, entity_type, entity_id, metadata)
		VALUES ($1, $2, 'cash_session_started', 'cash_payment', $3, $4)
	`, clubID, actorID, cashID, metadata)
}

func (s *Server) handleCreateVoucher(w http.ResponseWriter, r *http.Request) {
	var req createVoucherRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	secondsLeft := req.SecondsLeft
	if secondsLeft <= 0 && req.MinutesLeft > 0 {
		secondsLeft = req.MinutesLeft * 60
	}
	minutesLeft := secondsToMinutesCeil(secondsLeft)
	if req.PaymentOrderID == "" || secondsLeft <= 0 {
		writeError(w, http.StatusBadRequest, "payment_order_id and positive seconds_left are required")
		return
	}
	code := strings.ToUpper(randomHex(4) + "-" + randomHex(4))
	hash := hashCode(code)
	expiresAt := time.Now().AddDate(0, 0, s.cfg.VoucherTTLDays)

	var voucherID string
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO vouchers (club_id, original_payment_order_id, minutes_left, seconds_left, code_hash, expires_at, public_code)
		SELECT club_id, id, $2, $3, $4, $5, $6
		FROM payment_orders
		WHERE id = $1
		RETURNING id
	`, req.PaymentOrderID, minutesLeft, secondsLeft, hash, expiresAt, code).Scan(&voucherID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"voucher_id": voucherID, "code": code, "minutes_left": minutesLeft, "seconds_left": secondsLeft, "expires_at": expiresAt})
}

func (s *Server) handleRedeemVoucher(w http.ResponseWriter, r *http.Request) {
	var req redeemVoucherRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	if req.QRToken != "" {
		result, err := s.redeemVoucherToPC(r.Context(), req)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	var voucherID string
	var minutes, seconds int
	err := s.db.QueryRow(r.Context(), `
		UPDATE vouchers
		SET status = 'redeemed', redeemed_at = now()
		WHERE code_hash = $1 AND status = 'active' AND expires_at > now()
		RETURNING id, minutes_left, seconds_left
	`, hashCode(strings.ToUpper(req.Code))).Scan(&voucherID, &minutes, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "voucher not found or expired")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"voucher_id": voucherID, "minutes_left": minutes, "seconds_left": voucherSeconds(seconds, minutes), "status": "redeemed"})
}

func (s *Server) handleCheckVoucher(w http.ResponseWriter, r *http.Request) {
	var req redeemVoucherRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	var voucherID, voucherClubID string
	var minutes, seconds int
	var expiresAt time.Time
	err := s.db.QueryRow(r.Context(), `
		SELECT id, club_id, minutes_left, seconds_left, expires_at
		FROM vouchers
		WHERE code_hash = $1 AND status = 'active' AND expires_at > now()
	`, hashCode(strings.ToUpper(req.Code))).Scan(&voucherID, &voucherClubID, &minutes, &seconds, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "voucher not found or expired")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	seconds = voucherSeconds(seconds, minutes)
	result := map[string]any{"voucher_id": voucherID, "minutes_left": secondsToMinutesCeil(seconds), "seconds_left": seconds, "expires_at": expiresAt, "status": "active"}
	if req.QRToken != "" {
		var pcID, pcClubID, pcStatus, qrType, zoneID, zoneName string
		err = s.db.QueryRow(r.Context(), `
				SELECT p.id, p.club_id, q.type,
				       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE p.status_cache END,
				       z.id, z.name
				FROM qr_codes q
			JOIN pc_refs p ON p.id = q.pc_ref_id
			JOIN zones z ON z.id = p.zone_id
			WHERE q.public_token = $1 AND q.status = 'active' AND p.status_cache <> 'deleted' AND z.status <> 'deleted'
			  AND (q.type <> 'session_extend' OR (
			    q.session_grant_id IS NOT NULL AND q.expires_at > now() AND EXISTS (
			      SELECT 1 FROM game_access_grants g
			      WHERE g.id = q.session_grant_id AND g.pc_ref_id = p.id AND g.status = 'accepted'
			        AND COALESCE(g.grace_ends_at, g.planned_ends_at, g.accepted_at + make_interval(secs => g.duration_seconds), g.accepted_at + make_interval(mins => g.duration_minutes)) > now()
			    )
			  ))
			`, req.QRToken).Scan(&pcID, &pcClubID, &qrType, &pcStatus, &zoneID, &zoneName)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "QR token not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		canRedeem := voucherClubID == pcClubID && canUseQRForSession(pcStatus, qrType)
		result["can_redeem"] = canRedeem
		result["pc_id"] = pcID
		result["pc_status"] = pcStatus
		result["qr_type"] = qrType
		result["zone"] = map[string]any{"id": zoneID, "name": zoneName}
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) validVoucherForPC(ctx context.Context, code, clubID, pcID, pcStatus, qrType string) (string, int, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", 0, fmt.Errorf("code is required")
	}
	var voucherID, voucherClubID string
	var minutes, seconds int
	err := s.db.QueryRow(ctx, `
		SELECT id, club_id, minutes_left, seconds_left
		FROM vouchers
		WHERE code_hash = $1 AND status = 'active' AND expires_at > now()
	`, hashCode(strings.ToUpper(code))).Scan(&voucherID, &voucherClubID, &minutes, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, fmt.Errorf("voucher not found or expired")
	}
	if err != nil {
		return "", 0, err
	}
	if voucherClubID != clubID {
		return "", 0, fmt.Errorf("voucher belongs to another club")
	}
	if !canUseQRForSession(pcStatus, qrType) {
		if isSessionExtensionState(pcStatus) && qrType != "session_extend" {
			return "", 0, fmt.Errorf("PC is occupied. Use session QR to extend")
		}
		return "", 0, fmt.Errorf("PC is not available")
	}
	if pcID == "" {
		return "", 0, fmt.Errorf("PC is not available")
	}
	return voucherID, voucherSeconds(seconds, minutes), nil
}

func (s *Server) redeemVoucherToPC(ctx context.Context, req redeemVoucherRequest) (map[string]any, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var voucherID, voucherClubID string
	var minutes, seconds int
	err = tx.QueryRow(ctx, `
		SELECT id, club_id, minutes_left, seconds_left
		FROM vouchers
		WHERE code_hash = $1 AND status = 'active' AND expires_at > now()
		FOR UPDATE
	`, hashCode(strings.ToUpper(req.Code))).Scan(&voucherID, &voucherClubID, &minutes, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("voucher not found or expired")
	}
	if err != nil {
		return nil, err
	}
	seconds = voucherSeconds(seconds, minutes)
	minutes = secondsToMinutesCeil(seconds)

	var pcID, pcClubID, externalPCID, pcStatus, qrType string
	err = tx.QueryRow(ctx, `
			SELECT p.id, p.club_id, p.external_pc_id, q.type,
			       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE p.status_cache END
			FROM qr_codes q
			JOIN pc_refs p ON p.id = q.pc_ref_id
		JOIN zones z ON z.id = p.zone_id
		WHERE q.public_token = $1 AND q.status = 'active' AND z.status <> 'deleted' AND p.status_cache <> 'deleted'
		  AND (q.type <> 'session_extend' OR (
			q.session_grant_id IS NOT NULL AND q.expires_at > now() AND EXISTS (
			  SELECT 1 FROM game_access_grants g
			  WHERE g.id = q.session_grant_id AND g.pc_ref_id = p.id AND g.status = 'accepted'
			    AND COALESCE(g.grace_ends_at, g.planned_ends_at, g.accepted_at + make_interval(secs => g.duration_seconds), g.accepted_at + make_interval(mins => g.duration_minutes)) > now()
			)
		  ))
		`, req.QRToken).Scan(&pcID, &pcClubID, &externalPCID, &qrType, &pcStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("QR token not found")
	}
	if err != nil {
		return nil, err
	}
	if voucherClubID != pcClubID {
		return nil, fmt.Errorf("voucher belongs to another club")
	}
	var extensionGrant activeGrantRow
	extendExisting := false
	if !canUseQRForSession(pcStatus, qrType) {
		if isSessionExtensionState(pcStatus) && qrType != "session_extend" {
			return nil, fmt.Errorf("PC is occupied. Use session QR to extend")
		}
		return nil, fmt.Errorf("PC is not available")
	}
	if isSessionExtensionState(pcStatus) {
		var ok bool
		extensionGrant, ok, err = activeGrantForPC(ctx, tx, pcID)
		if err != nil {
			return nil, err
		}
		if !ok || extensionGrant.CoreSessionID == "" {
			return nil, fmt.Errorf("active session for extension not found")
		}
		extendExisting = true
	}

	if extendExisting {
		var extensionGrantID string
		err = tx.QueryRow(ctx, `
			INSERT INTO game_access_grants (
				club_id, pc_ref_id, voucher_id, parent_grant_id,
				duration_minutes, duration_seconds, status, core_session_id, source
			)
			VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7, 'session_extend')
			RETURNING id
		`, voucherClubID, pcID, voucherID, extensionGrant.ID, minutes, seconds, extensionGrant.CoreSessionID).Scan(&extensionGrantID)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `
			UPDATE vouchers
			SET status = 'redeemed', redeemed_at = now(), redeemed_grant_id = $1
			WHERE id = $2
		`, extensionGrantID, voucherID)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		if err := s.extendGrantSession(ctx, extensionGrantID, extensionGrant.ID, extensionGrant.CoreSessionID, voucherClubID, pcID, externalPCID, seconds, "voucher", "", ""); err != nil {
			return nil, err
		}
		return map[string]any{
			"success": true, "voucher_id": voucherID, "grant_id": extensionGrantID,
			"minutes_left": minutes, "seconds_left": seconds, "status": "redeemed", "extended": true,
		}, nil
	}

	var grantID string
	err = tx.QueryRow(ctx, `
		INSERT INTO game_access_grants (club_id, pc_ref_id, voucher_id, duration_minutes, duration_seconds, status, source)
		VALUES ($1, $2, $3, $4, $5, 'pending', 'voucher')
		RETURNING id
	`, voucherClubID, pcID, voucherID, minutes, seconds).Scan(&grantID)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		UPDATE vouchers
		SET status = 'redeemed', redeemed_at = now(), redeemed_grant_id = $1
		WHERE id = $2
	`, grantID, voucherID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	extendExpiry := time.Now().UTC().Add(time.Duration(seconds)*time.Second + s.sessionGraceDuration())
	extendURL, err := s.createSessionExtendURL(ctx, voucherClubID, pcID, grantID, extendExpiry)
	if err != nil {
		_, _ = s.db.Exec(ctx, `UPDATE game_access_grants SET status = 'start_failed', last_error = $1 WHERE id = $2`, err.Error(), grantID)
		return nil, err
	}

	startResult, err := s.core.StartSession(ctx, core.StartSessionCommand{
		RequestID:       "start_" + grantID,
		GrantID:         grantID,
		ClubID:          voucherClubID,
		PCID:            pcID,
		PCExternalID:    externalPCID,
		DurationSeconds: seconds,
		DurationMinutes: minutes,
		GraceSeconds:    s.cfg.SessionGraceSeconds,
		Source:          "voucher",
		ExtendURL:       extendURL,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		s.deactivateSessionExtendQR(ctx, grantID)
		_, _ = s.db.Exec(ctx, `
			UPDATE game_access_grants
			SET status = 'start_failed', last_error = $1
			WHERE id = $2
		`, err.Error(), grantID)
		return nil, err
	}
	coreSessionID := startResult.CoreSessionID
	if coreSessionID == "" {
		coreSessionID = "core-session-" + grantID
	}
	plannedEndsAt := startResult.EndsAt
	if plannedEndsAt == nil {
		endsAt := time.Now().UTC().Add(time.Duration(seconds) * time.Second)
		plannedEndsAt = &endsAt
	}
	graceEndsAt := plannedEndsAt.Add(s.sessionGraceDuration())
	_, err = s.db.Exec(ctx, `
		UPDATE game_access_grants
		SET status = 'accepted', core_session_id = $1, accepted_at = now(), planned_ends_at = $2, grace_ends_at = $3
		WHERE id = $4
	`, coreSessionID, plannedEndsAt, graceEndsAt, grantID)
	if err != nil {
		return nil, err
	}
	s.updateSessionExtendQRExpiry(ctx, grantID, graceEndsAt)
	_, err = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = 'occupied' WHERE id = $1`, pcID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"success": true, "voucher_id": voucherID, "grant_id": grantID, "core_session_id": coreSessionID,
		"minutes_left": minutes, "seconds_left": seconds, "status": "redeemed",
	}, nil
}

func sessionEndMayHaveRemainder(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "time_expired", "time_up", "time_expires", "timeout":
		return false
	default:
		return true
	}
}

func (s *Server) remainingSecondsForAcceptedGrant(ctx context.Context, grantID string) int {
	if strings.TrimSpace(grantID) == "" {
		return 0
	}
	var remaining int
	err := s.db.QueryRow(ctx, `
		SELECT GREATEST(
		  CEIL(EXTRACT(EPOCH FROM (
		    COALESCE(
		      planned_ends_at,
		      accepted_at + make_interval(secs => duration_seconds),
		      accepted_at + make_interval(mins => duration_minutes),
		      now()
		    ) - now()
		  )))::int,
		  0
		)
		FROM game_access_grants
		WHERE id = $1 AND status = 'accepted'
	`, grantID).Scan(&remaining)
	if err != nil {
		return 0
	}
	return remaining
}

// boundedSessionRemainder accepts an Agent countdown only as a tighter value
// than the Controller's planned end. An old/replayed Agent may report a stale
// countdown from before an extension; trusting it could return hours that were
// never purchased to a player's saved balance.
func boundedSessionRemainder(plannedSeconds, agentSeconds int) int {
	if plannedSeconds <= 0 {
		return 0
	}
	if agentSeconds <= 0 || agentSeconds > plannedSeconds {
		return plannedSeconds
	}
	return agentSeconds
}

// reconcileMissingProfileRemainders repairs sessions ended by an older Agent
// that confirmed a manual end without reporting remaining_seconds. The planned
// end and the recorded end time provide an exact upper bound. A controller may
// label an early end as time_expired, so the timestamps are authoritative; a
// session is only eligible when its planned end was still in the future.
func (s *Server) reconcileMissingProfileRemainders(ctx context.Context, playerID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT g.id::text, g.club_id::text, COALESCE(g.payment_order_id::text, ''), COALESCE(g.returned_voucher_id::text, ''),
			GREATEST(CEIL(EXTRACT(EPOCH FROM (
				COALESCE(
					g.planned_ends_at,
					g.accepted_at + make_interval(secs => g.duration_seconds),
					g.accepted_at + make_interval(mins => g.duration_minutes),
					g.created_at + make_interval(secs => g.duration_seconds),
					g.created_at + make_interval(mins => g.duration_minutes)
				) - g.ended_at
			)))::int, 0)
		FROM game_access_grants g
		LEFT JOIN payment_orders po ON po.id=g.payment_order_id
		WHERE COALESCE(g.player_id, po.player_id)=$1
		  AND g.status='ended'
		  AND g.parent_grant_id IS NULL
		  AND g.remaining_seconds=0
		  AND g.ended_at IS NOT NULL
		  AND COALESCE(
			g.planned_ends_at,
			g.accepted_at + make_interval(secs => g.duration_seconds),
			g.accepted_at + make_interval(mins => g.duration_minutes),
			g.created_at + make_interval(secs => g.duration_seconds),
			g.created_at + make_interval(mins => g.duration_minutes)
		  ) > g.ended_at
		  AND NOT EXISTS (
			SELECT 1 FROM player_time_ledger l
			WHERE l.idempotency_key='session-return:' || g.id::text
		  )
		FOR UPDATE OF g
	`, playerID)
	if err != nil {
		return err
	}
	type missingRemainder struct {
		grantID, clubID, paymentOrderID, returnedVoucherID string
		seconds                                            int
	}
	missing := make([]missingRemainder, 0)
	for rows.Next() {
		var grantID, clubID, paymentOrderID, returnedVoucherID string
		var seconds int
		if err := rows.Scan(&grantID, &clubID, &paymentOrderID, &returnedVoucherID, &seconds); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, missingRemainder{grantID, clubID, paymentOrderID, returnedVoucherID, seconds})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, grant := range missing {
		if grant.seconds <= 0 {
			continue
		}
		if err := s.recordPlayerTime(ctx, tx, playerID, grant.clubID, grant.seconds, "session_remaining", grant.grantID, grant.paymentOrderID, "session-return:"+grant.grantID); err != nil {
			return err
		}
		if grant.returnedVoucherID != "" {
			// Older releases created a private fallback voucher because the grant
			// lacked player_id. Once it is restored to that verified profile, mark
			// the unredeemed voucher unusable so the same time cannot be spent twice.
			if _, err := tx.Exec(ctx, `UPDATE vouchers SET status='redeemed',redeemed_at=now() WHERE id=$1 AND status='active' AND redeemed_grant_id IS NULL`, grant.returnedVoucherID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE game_access_grants SET remaining_seconds=$2,remaining_minutes=$3 WHERE id=$1`, grant.grantID, grant.seconds, secondsToMinutesCeil(grant.seconds)); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Server) finishGrant(ctx context.Context, grantID, reason string, remainingSeconds int) (map[string]any, error) {
	if grantID == "" {
		return nil, fmt.Errorf("grant_id is required")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var sessionGrantID string
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(parent_grant_id, id)::text
		FROM game_access_grants
		WHERE id = $1
		FOR UPDATE
	`, grantID).Scan(&sessionGrantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("grant not found")
	}
	if err != nil {
		return nil, err
	}
	grantID = sessionGrantID

	var clubID, pcID, grantStatus string
	var plannedRemainingSeconds int
	var playerID *string
	var paymentOrderID, returnedVoucherID *string
	err = tx.QueryRow(ctx, `
		SELECT g.club_id, g.pc_ref_id, g.status, COALESCE(g.player_id, po.player_id), g.payment_order_id, g.returned_voucher_id,
		       GREATEST(CEIL(EXTRACT(EPOCH FROM (
		         COALESCE(
		           g.planned_ends_at,
		           g.accepted_at + make_interval(secs => g.duration_seconds),
		           g.accepted_at + make_interval(mins => g.duration_minutes),
		           g.created_at + make_interval(secs => g.duration_seconds),
		           g.created_at + make_interval(mins => g.duration_minutes),
		           now()
		         ) - now()
		       )))::int, 0)
		FROM game_access_grants g
		LEFT JOIN payment_orders po ON po.id=g.payment_order_id
		WHERE g.id = $1
		FOR UPDATE OF g
	`, grantID).Scan(&clubID, &pcID, &grantStatus, &playerID, &paymentOrderID, &returnedVoucherID, &plannedRemainingSeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("grant not found")
	}
	if err != nil {
		return nil, err
	}
	// Agent acknowledgement and its session_ended event can arrive almost at
	// the same time. A completed grant is immutable: a stale retry must never
	// mint another balance or voucher response.
	if grantStatus == "ended" {
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return map[string]any{"success": true, "grant_id": grantID, "status": "ended", "already_ended": true}, nil
	}
	if grantStatus != "accepted" {
		return nil, fmt.Errorf("grant is not active")
	}
	_, err = tx.Exec(ctx, `
		UPDATE game_access_grants
		SET status = 'ended', ended_at = now(), end_reason = $1
		WHERE parent_grant_id = $2 AND status IN ('pending', 'extended')
	`, defaultString(reason, "ended"), grantID)
	if err != nil {
		return nil, err
	}
	// This is the final trust boundary for returned time. Every caller may be
	// retried through a different Controller and older Agents can report a stale
	// (or malformed) countdown. A profile must never receive more time than the
	// accepted grant still had at the instant this row was locked.
	remainingSeconds = boundedSessionRemainder(plannedRemainingSeconds, remainingSeconds)
	remainingMinutes := secondsToMinutesCeil(remainingSeconds)

	_, err = tx.Exec(ctx, `
		UPDATE game_access_grants
		SET status = 'ended', ended_at = now(), end_reason = $1, remaining_minutes = $2, remaining_seconds = $3
		WHERE id = $4
	`, defaultString(reason, "ended"), remainingMinutes, remainingSeconds, grantID)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		UPDATE pc_refs
		SET status_cache = 'available'
		WHERE id = $1
	`, pcID)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		UPDATE qr_codes
		SET status = 'inactive'
		WHERE session_grant_id = $1 AND type = 'session_extend' AND status = 'active'
	`, grantID)
	if err != nil {
		return nil, err
	}

	isProfileSession := playerID != nil && *playerID != ""
	if isProfileSession {
		// A reservation is consumed by the session that it started.  Leaving it
		// in confirmed/started after Agent ends the session reopens the booking
		// screen and can hold the PC indefinitely. Never touch a future booking.
		if _, err = tx.Exec(ctx, `
			UPDATE mobile_reservations
			SET status='completed', updated_at=now()
			WHERE player_id=$1::uuid AND pc_ref_id=$2::uuid
			  AND status IN ('confirmed','checked_in','started')
			  AND starts_at<=now()
		`, *playerID, pcID); err != nil {
			return nil, err
		}
	}
	result := map[string]any{
		"success": true, "grant_id": grantID, "status": "ended",
		"remaining_minutes": remainingMinutes, "remaining_seconds": remainingSeconds,
		"player_profile": isProfileSession,
	}
	if remainingSeconds > 0 && isProfileSession {
		if err := s.recordPlayerTime(ctx, tx, *playerID, clubID, remainingSeconds, "session_remaining", grantID, stringOrEmpty(paymentOrderID), "session-return:"+grantID); err != nil {
			return nil, err
		}
		result["player_balance"] = map[string]any{
			"seconds_added": remainingSeconds,
			"message":       "Остаток времени сохранён в вашем профиле Clubpay.",
		}
	} else if remainingSeconds > 0 && returnedVoucherID == nil {
		code := strings.ToUpper(randomHex(4) + "-" + randomHex(4))
		hash := hashCode(code)
		expiresAt := time.Now().AddDate(0, 0, s.cfg.VoucherTTLDays)
		var voucherID string
		err = tx.QueryRow(ctx, `
			INSERT INTO vouchers (club_id, original_payment_order_id, minutes_left, seconds_left, code_hash, expires_at, public_code)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING id
		`, clubID, paymentOrderID, remainingMinutes, remainingSeconds, hash, expiresAt, code).Scan(&voucherID)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE game_access_grants SET returned_voucher_id = $1 WHERE id = $2`, voucherID, grantID)
		if err != nil {
			return nil, err
		}
		result["voucher"] = map[string]any{
			"id": voucherID, "code": code, "minutes_left": remainingMinutes, "seconds_left": remainingSeconds, "expires_at": expiresAt,
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

// attachExistingVoucher makes an end response deterministic when the Agent's session_ended event
// reaches Core immediately before the command handler finishes the same end request. finishGrant is
// idempotent, but its second call otherwise would not include the already-created voucher.
func (s *Server) attachExistingVoucher(ctx context.Context, grantID string, result map[string]any) error {
	if _, ok := result["voucher"]; ok {
		return nil
	}
	var id, code string
	var minutes, seconds int
	err := s.db.QueryRow(ctx, `
		SELECT v.id, COALESCE(v.public_code, ''), v.minutes_left, v.seconds_left
		FROM game_access_grants g
		JOIN vouchers v ON v.id = g.returned_voucher_id
		WHERE g.id = $1
	`, grantID).Scan(&id, &code, &minutes, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	result["voucher"] = map[string]any{
		"id": id, "code": code, "minutes_left": minutes, "seconds_left": seconds,
	}
	return nil
}

func (s *Server) attachVoucherRecipientAndSend(ctx context.Context, voucherID, code string, seconds int, phone, consentSource string) (map[string]any, error) {
	normalizedPhone := normalizePhone(phone)
	if voucherID == "" || normalizedPhone == "" {
		return map[string]any{"status": "not_requested"}, nil
	}
	consentSource = defaultString(strings.TrimSpace(consentSource), "manager_panel")
	status := "telegram_waiting_for_user"
	_, err := s.db.Exec(ctx, `
		UPDATE vouchers
		SET recipient_phone = $2,
		    delivery_channel = 'telegram',
		    delivery_status = $3,
		    recipient_consent_at = now(),
		    recipient_consent_source = $4
		WHERE id = $1
	`, voucherID, normalizedPhone, status, consentSource)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.cfg.TelegramBotToken) == "" {
		_, _ = s.db.Exec(ctx, `UPDATE vouchers SET delivery_status = 'telegram_not_configured' WHERE id = $1`, voucherID)
		delivery := map[string]any{"status": "telegram_not_configured", "phone": normalizedPhone}
		if s.cfg.TelegramBotUsername != "" {
			delivery["telegram_link"] = fmt.Sprintf("https://t.me/%s", s.cfg.TelegramBotUsername)
			delivery["telegram_bot_username"] = s.cfg.TelegramBotUsername
		}
		return delivery, nil
	}

	var chatID string
	err = s.db.QueryRow(ctx, `
		SELECT chat_id
		FROM telegram_users
		WHERE phone = $1 AND status = 'active'
	`, normalizedPhone).Scan(&chatID)
	if errors.Is(err, pgx.ErrNoRows) {
		delivery := map[string]any{"status": status, "phone": normalizedPhone}
		if link, expiresAt, linkErr := s.createTelegramLink(ctx, normalizedPhone); linkErr == nil {
			delivery["telegram_link"] = link
			delivery["link_expires_at"] = expiresAt
			if username := telegramUsernameFromLink(link); username != "" {
				delivery["telegram_bot_username"] = username
			}
		} else {
			_, _ = s.db.Exec(ctx, `UPDATE vouchers SET delivery_status = 'telegram_link_failed' WHERE id = $1`, voucherID)
			delivery["status"] = "telegram_link_failed"
		}
		return delivery, nil
	}
	if err != nil {
		return nil, err
	}
	text := telegramVoucherText(code, seconds)
	if err := s.sendTelegramMessage(ctx, chatID, text); err != nil {
		_, _ = s.db.Exec(ctx, `UPDATE vouchers SET delivery_status = 'telegram_failed' WHERE id = $1`, voucherID)
		return map[string]any{"status": "telegram_failed", "phone": normalizedPhone}, nil
	}
	_, _ = s.db.Exec(ctx, `UPDATE vouchers SET delivery_status = 'sent', delivered_at = now() WHERE id = $1`, voucherID)
	return map[string]any{"status": "sent", "phone": normalizedPhone}, nil
}

func telegramUsernameFromLink(link string) string {
	parsed, err := url.Parse(link)
	if err != nil || !strings.EqualFold(parsed.Host, "t.me") {
		return ""
	}
	return strings.Trim(strings.TrimSpace(parsed.Path), "/")
}

func (s *Server) handleTelegramWebhook(w http.ResponseWriter, r *http.Request) {
	if s.cfg.TelegramWebhookSecret != "" && r.Header.Get("X-Telegram-Bot-Api-Secret-Token") != s.cfg.TelegramWebhookSecret {
		writeError(w, http.StatusUnauthorized, "telegram webhook secret required")
		return
	}
	var update telegramUpdate
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	ctx := context.WithValue(r.Context(), mobileWebhookKey{}, s.cfg.TelegramWebhookSecret != "")
	result, err := s.processTelegramUpdate(ctx, update)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) processTelegramUpdate(ctx context.Context, update telegramUpdate) (map[string]any, error) {
	message := update.Message
	if message.Chat.ID == 0 {
		return map[string]any{"success": true, "ignored": true}, nil
	}
	chatID := strconv.FormatInt(message.Chat.ID, 10)
	phone := normalizePhone(message.Contact.PhoneNumber)
	startText := strings.TrimSpace(message.Text)
	startPayload := ""
	if phone == "" && strings.HasPrefix(startText, "/start") {
		parts := strings.Fields(startText)
		if len(parts) > 1 {
			startPayload = strings.TrimSpace(parts[1])
		}
	}
	if handled, err := s.processMobileTelegram(ctx, message, startPayload); handled || err != nil {
		if err != nil {
			return nil, fmt.Errorf("mobile Telegram authorization unavailable")
		}
		return map[string]any{"success": true}, nil
	}
	// Some Telegram clients drop a signed start payload when they focus an
	// existing chat. Ask for the contact here: processMobileTelegram matches it
	// only to an unexpired pending challenge for that exact phone before the
	// legacy voucher flow can see it.
	if phone == "" && strings.HasPrefix(startText, "/start") &&
		!strings.HasPrefix(startPayload, "auth_") &&
		!strings.HasPrefix(startPayload, "cp_") {
		_ = s.sendTelegramMessageWithMarkup(ctx, chatID, "Подтвердите номер из приложения своим контактом. После этого бот пришлёт код входа. / Ilovadagi raqamni o‘z kontaktingiz bilan tasdiqlang. Shundan so‘ng bot kirish kodini yuboradi.", telegramContactKeyboard())
		return map[string]any{"success": true, "status": "mobile_contact_required"}, nil
	}
	if phone == "" && strings.HasPrefix(startPayload, "auth_") {
		knownPlayer, returnURL, err := s.claimTelegramPlayerAuthChallenge(ctx, startPayload, chatID)
		if err != nil {
			_ = s.sendTelegramMessage(ctx, chatID, "Ссылка для входа устарела. Вернитесь к QR-коду компьютера и откройте новую.")
			return map[string]any{"success": true, "status": "auth_expired"}, nil
		}
		if knownPlayer {
			_ = s.sendTelegramPlayerAuthConfirmed(ctx, chatID, returnURL)
			return map[string]any{"success": true, "status": "auth_verified"}, nil
		}
		_ = s.sendTelegramMessageWithMarkup(ctx, chatID, "Чтобы сохранить время в вашем профиле Clubpay, подтвердите свой номер одной кнопкой. Повторно делать это не понадобится.", telegramContactKeyboard())
		return map[string]any{"success": true, "status": "auth_contact_required"}, nil
	}
	if phone == "" && startPayload != "" {
		if strings.HasPrefix(startPayload, "cp_") {
			var err error
			phone, err = s.consumeTelegramLinkToken(ctx, startPayload, chatID)
			if err != nil {
				_ = s.sendTelegramMessage(ctx, chatID, "Ссылка для получения ваучера устарела. Попросите менеджера отправить новую ссылку.")
				return map[string]any{"success": true, "status": "link_expired"}, nil
			}
		} else {
			phone = normalizePhone(startPayload)
		}
	}
	if phone == "" {
		_ = s.sendTelegramContactRequest(ctx, chatID)
		return map[string]any{"success": true, "status": "phone_required"}, nil
	}
	if message.Contact.UserID != 0 && message.From.ID != 0 && message.Contact.UserID != message.From.ID {
		_ = s.sendTelegramMessage(ctx, chatID, "Для входа отправьте свой номер через кнопку бота.")
		return map[string]any{"success": true, "status": "own_phone_required"}, nil
	}
	_, _ = s.db.Exec(ctx, `DELETE FROM telegram_users WHERE chat_id = $1 AND phone <> $2`, chatID, phone)
	_, err := s.db.Exec(ctx, `
		INSERT INTO telegram_users (phone, chat_id, username, first_name, status)
		VALUES ($1, $2, $3, $4, 'active')
		ON CONFLICT (phone) DO UPDATE SET
		  chat_id = EXCLUDED.chat_id,
		  username = EXCLUDED.username,
		  first_name = EXCLUDED.first_name,
		  status = 'active',
		  updated_at = now()
	`, phone, chatID, message.From.Username, message.From.FirstName)
	if err != nil {
		return nil, err
	}
	completedAuth, returnURL, err := s.completeTelegramPlayerAuth(ctx, chatID, phone, message.From.Username, message.From.FirstName)
	if err != nil {
		return nil, err
	}
	if completedAuth {
		_ = s.sendTelegramPlayerAuthConfirmed(ctx, chatID, returnURL)
	}
	sentPending, sendErr := s.sendPendingTelegramVouchers(ctx, phone, chatID)
	if sendErr != nil {
		_ = s.sendTelegramMessage(ctx, chatID, "Номер привязан, но ваучер сейчас не удалось отправить. Попросите менеджера повторить отправку или попробуйте позже.")
		return map[string]any{"success": true, "phone": phone, "sent_pending": sentPending, "send_error": sendErr.Error()}, nil
	}
	if sentPending == 0 && !completedAuth {
		_ = s.sendTelegramMessage(ctx, chatID, "Готово. Номер привязан. Ожидающих ваучеров сейчас нет.")
	}
	return map[string]any{"success": true, "phone": phone, "sent_pending": sentPending}, nil
}

func (s *Server) RunTelegramPolling(ctx context.Context) {
	if !s.cfg.TelegramPollingEnabled || strings.TrimSpace(s.cfg.TelegramBotToken) == "" {
		return
	}
	webhookConfigured, err := s.telegramWebhookConfigured(ctx)
	if err == nil && webhookConfigured {
		return
	}
	var offset int64
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		updates, err := s.fetchTelegramUpdates(ctx, offset)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
			_, _ = s.processTelegramUpdate(ctx, update)
		}
	}
}

func (s *Server) fetchTelegramUpdates(ctx context.Context, offset int64) ([]telegramUpdate, error) {
	params := url.Values{}
	params.Set("timeout", "20")
	params.Set("allowed_updates", `["message"]`)
	if offset > 0 {
		params.Set("offset", strconv.FormatInt(offset, 10))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+s.cfg.TelegramBotToken+"/getUpdates?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("telegram getUpdates failed: HTTP %d", resp.StatusCode)
	}
	var result telegramUpdatesResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if !result.OK {
		return nil, fmt.Errorf("telegram getUpdates failed: %s", result.Description)
	}
	return result.Result, nil
}

func (s *Server) telegramWebhookConfigured(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+s.cfg.TelegramBotToken+"/getWebhookInfo", nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("telegram getWebhookInfo failed: HTTP %d", resp.StatusCode)
	}
	var result telegramWebhookInfoResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, err
	}
	if !result.OK {
		return false, fmt.Errorf("telegram getWebhookInfo failed: %s", result.Description)
	}
	return strings.TrimSpace(result.Result.URL) != "", nil
}

func (s *Server) sendPendingTelegramVouchers(ctx context.Context, phone, chatID string) (int, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, COALESCE(public_code, ''), minutes_left, seconds_left
		FROM vouchers
		WHERE recipient_phone = $1
		  AND status = 'active'
		  AND delivery_channel = 'telegram'
		  AND delivery_status IN ('telegram_waiting_for_user', 'telegram_failed', 'telegram_not_configured', 'telegram_link_failed')
		  AND COALESCE(public_code, '') <> ''
		ORDER BY created_at ASC
	`, phone)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	sent := 0
	for rows.Next() {
		var voucherID, code string
		var minutes, seconds int
		if err := rows.Scan(&voucherID, &code, &minutes, &seconds); err != nil {
			return sent, err
		}
		text := telegramVoucherText(code, voucherSeconds(seconds, minutes))
		if err := s.sendTelegramMessage(ctx, chatID, text); err != nil {
			_, _ = s.db.Exec(ctx, `UPDATE vouchers SET delivery_status = 'telegram_failed' WHERE id = $1`, voucherID)
			continue
		}
		_, _ = s.db.Exec(ctx, `UPDATE vouchers SET delivery_status = 'sent', delivered_at = now() WHERE id = $1`, voucherID)
		sent++
	}
	return sent, rows.Err()
}

func (s *Server) sendTelegramMessage(ctx context.Context, chatID, text string) error {
	return s.sendTelegramMessageWithMarkup(ctx, chatID, text, nil)
}

func (s *Server) sendTelegramContactRequest(ctx context.Context, chatID string) error {
	markup := telegramContactKeyboard()
	return s.sendTelegramMessageWithMarkup(ctx, chatID, "Нажмите кнопку ниже, чтобы привязать номер и получать ваучеры Clubpay.", markup)
}

func telegramContactKeyboard() map[string]any {
	return map[string]any{
		"keyboard": [][]map[string]any{{
			{"text": "Поделиться номером", "request_contact": true},
		}},
		"resize_keyboard":   true,
		"one_time_keyboard": true,
	}
}

func (s *Server) sendTelegramPlayerAuthConfirmed(ctx context.Context, chatID, returnURL string) error {
	const text = "Готово: ваш профиль Clubpay подтверждён. Откройте компьютер, чтобы использовать баланс или выбрать время."
	if strings.TrimSpace(returnURL) == "" {
		return s.sendTelegramMessage(ctx, chatID, text)
	}
	return s.sendTelegramMessageWithMarkup(ctx, chatID, text, map[string]any{
		"inline_keyboard": [][]map[string]string{{
			{"text": "Открыть компьютер", "url": returnURL},
		}},
	})
}

func (s *Server) sendTelegramMessageWithMarkup(ctx context.Context, chatID, text string, replyMarkup any) error {
	if s.cfg.TelegramBotToken == "" || chatID == "" {
		return fmt.Errorf("telegram bot is not configured")
	}
	return sendTelegramMessageWithToken(ctx, s.cfg.TelegramBotToken, chatID, text, replyMarkup)
}

func sendTelegramMessageWithToken(ctx context.Context, token, chatID, text string, replyMarkup any) error {
	if token == "" || chatID == "" {
		return fmt.Errorf("telegram bot is not configured")
	}
	payloadMap := map[string]any{"chat_id": chatID, "text": text}
	if replyMarkup != nil {
		payloadMap["reply_markup"] = replyMarkup
	}
	payload, _ := json.Marshal(payloadMap)
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+token+"/sendMessage", bytes.NewReader(payload))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			var resp *http.Response
			resp, err = http.DefaultClient.Do(req)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return nil
				}
				err = fmt.Errorf("telegram send failed: HTTP %d", resp.StatusCode)
			}
		}
		lastErr = err
		if attempt == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	return lastErr
}

func (s *Server) createTelegramLink(ctx context.Context, phone string) (string, time.Time, error) {
	if strings.TrimSpace(s.cfg.TelegramBotToken) == "" {
		return "", time.Time{}, fmt.Errorf("telegram bot is not configured")
	}
	username, err := s.telegramBotUsername(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	token := "cp_" + randomHex(12)
	ttlDays := s.cfg.VoucherTTLDays
	if ttlDays <= 0 {
		ttlDays = 30
	}
	expiresAt := time.Now().UTC().AddDate(0, 0, ttlDays)
	_, err = s.db.Exec(ctx, `
		INSERT INTO telegram_link_tokens (phone, token_hash, expires_at)
		VALUES ($1, $2, $3)
	`, phone, hashToken(token), expiresAt)
	if err != nil {
		return "", time.Time{}, err
	}
	return fmt.Sprintf("https://t.me/%s?start=%s", username, url.QueryEscape(token)), expiresAt, nil
}

func (s *Server) telegramBotPublicLink(ctx context.Context) (string, string) {
	if s.cfg.TelegramBotUsername != "" {
		return fmt.Sprintf("https://t.me/%s", s.cfg.TelegramBotUsername), s.cfg.TelegramBotUsername
	}
	if strings.TrimSpace(s.cfg.TelegramBotToken) == "" {
		return "", ""
	}
	username, err := s.telegramBotUsername(ctx)
	if err != nil || username == "" {
		return "", ""
	}
	return fmt.Sprintf("https://t.me/%s", username), username
}

func (s *Server) consumeTelegramLinkToken(ctx context.Context, token, chatID string) (string, error) {
	var phone string
	err := s.db.QueryRow(ctx, `
		UPDATE telegram_link_tokens
		SET status = 'used',
		    used_at = now(),
		    chat_id = $2,
		    updated_at = now()
		WHERE token_hash = $1
		  AND status = 'active'
		  AND expires_at > now()
		RETURNING phone
	`, hashToken(token), chatID).Scan(&phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("telegram link token not found or expired")
	}
	return phone, err
}

func (s *Server) telegramBotUsername(ctx context.Context) (string, error) {
	if s.cfg.TelegramBotUsername != "" {
		return s.cfg.TelegramBotUsername, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+s.cfg.TelegramBotToken+"/getMe", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("telegram getMe failed: HTTP %d", resp.StatusCode)
	}
	var result telegramGetMeResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if !result.OK || result.Result.Username == "" {
		return "", fmt.Errorf("telegram bot username is empty")
	}
	return result.Result.Username, nil
}

func telegramVoucherText(code string, seconds int) string {
	return fmt.Sprintf("Ваш ваучер Clubpay: %s\nОстаток: %s.\nВведите код на QR-странице компьютера.", code, formatDurationForMessage(seconds))
}

func (s *Server) orderByInvoiceID(ctx context.Context, invoiceID string) (map[string]any, error) {
	var id, status, receiptKind, fiscalStatus, pcLabel, externalPCID, tariffName string
	var provider string
	var providerPaymentID, providerStatus, checkoutURL, receiptURL *string
	var expiresAt, paidAt *time.Time
	var amount, splitPlatformAmount, splitClubAmount int64
	var duration, durationSeconds int
	var createdAt time.Time
	err := s.db.QueryRow(ctx, `
		SELECT po.id, po.invoice_id, po.provider, po.provider_payment_id, po.amount_tiyin, po.duration_minutes, po.duration_seconds,
		       po.status, po.provider_status, po.checkout_url, po.receipt_url, po.receipt_kind, po.fiscal_status,
		       po.split_platform_amount_tiyin, po.split_club_amount_tiyin, po.expires_at, po.paid_at, po.created_at,
		       p.label, p.external_pc_id, COALESCE(t.name, 'Своя сумма')
		FROM payment_orders po
		JOIN pc_refs p ON p.id = po.pc_ref_id
		LEFT JOIN tariff_blocks t ON t.id = po.tariff_block_id
		WHERE po.invoice_id = $1
	`, invoiceID).Scan(
		&id, &invoiceID, &provider, &providerPaymentID, &amount, &duration, &durationSeconds, &status, &providerStatus, &checkoutURL,
		&receiptURL, &receiptKind, &fiscalStatus, &splitPlatformAmount, &splitClubAmount, &expiresAt,
		&paidAt, &createdAt, &pcLabel, &externalPCID, &tariffName,
	)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id": id, "invoice_id": invoiceID, "provider": provider, "provider_payment_id": providerPaymentID,
		"amount_tiyin": amount, "amount_uzs": amount / 100,
		"duration_minutes": duration, "duration_seconds": durationSeconds, "status": status, "provider_status": providerStatus, "checkout_url": checkoutURL,
		"receipt_url": receiptURL, "receipt_kind": receiptKind, "fiscal_status": fiscalStatus,
		"split_platform_amount_tiyin": splitPlatformAmount, "split_club_amount_tiyin": splitClubAmount,
		"expires_at": expiresAt, "paid_at": paidAt, "created_at": createdAt, "pc_label": pcLabel,
		"external_pc_id": externalPCID, "tariff": tariffName,
	}, nil
}

func (s *Server) insertProviderEvent(ctx context.Context, provider, eventType, externalID string, payload []byte) (string, error) {
	var id string
	err := s.db.QueryRow(ctx, `
		INSERT INTO provider_events (provider, event_type, external_id, payload)
		VALUES ($1, $2, $3, $4)
		RETURNING id
	`, provider, eventType, externalID, payload).Scan(&id)
	return id, err
}

func (s *Server) markProviderEvent(ctx context.Context, id, status string) {
	if id == "" {
		return
	}
	_, _ = s.db.Exec(ctx, `UPDATE provider_events SET status = $1, processed_at = now() WHERE id = $2`, status, id)
}

type qrPC struct {
	ClubID, ClubName, PCID, ExternalPCID, Label, Status, ZoneID, ZoneName string
	ClickMerchantID, ClickServiceID, ClickMerchantUserID, ClickSecretKey  string
	PaymeMerchantID, PaymeSecretKey                                       string
	SessionGrantID                                                        string
	SessionQRExpiresAt                                                    *time.Time
	Number                                                                int
	HourlyPriceTiyin                                                      int64
}

type tariffDTO struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	DurationMinutes int    `json:"duration_minutes"`
	PriceTiyin      int64  `json:"price_tiyin"`
	PriceUZS        int64  `json:"price_uzs"`
}

type authContext struct {
	UserID     string
	Name       string
	Email      string
	Phone      string
	GlobalRole string
}

func (a authContext) IsSuperAdmin() bool {
	return a.GlobalRole == "super_admin"
}

type loginRequest struct {
	Login    string `json:"login"`
	Password string `json:"password"`
}

type clubSettingsRequest struct {
	NetworkID               string   `json:"network_id"`
	Name                    string   `json:"name"`
	Slug                    string   `json:"slug"`
	LegalName               string   `json:"legal_name"`
	TIN                     string   `json:"tin"`
	Address                 string   `json:"address"`
	Latitude                *float64 `json:"latitude"`
	Longitude               *float64 `json:"longitude"`
	Timezone                string   `json:"timezone"`
	Status                  string   `json:"status"`
	ClickMerchantID         string   `json:"click_merchant_id"`
	ClickServiceID          string   `json:"click_service_id"`
	ClickMerchantUserID     string   `json:"click_merchant_user_id"`
	ClickSecretKey          string   `json:"click_secret_key"`
	ClickClubCntrgID        string   `json:"click_club_cntrg_id"`
	ClickPlatformCntrgID    string   `json:"click_platform_cntrg_id"`
	PaymeMerchantID         string   `json:"payme_merchant_id"`
	PaymeSecretKey          string   `json:"payme_secret_key"`
	PaymeClubReceiverID     string   `json:"payme_club_receiver_id"`
	PaymePlatformReceiverID string   `json:"payme_platform_receiver_id"`
	PlatformFeeBPS          int      `json:"platform_fee_bps"`
	OFDMXIK                 string   `json:"ofd_mxik"`
	OFDPackageCode          string   `json:"ofd_package_code"`
	OFDServiceName          string   `json:"ofd_service_name"`
	OFDUnitCode             string   `json:"ofd_unit_code"`
	OFDVATPercent           int      `json:"ofd_vat_percent"`
}

// handleMobileAnalyticsEvent records a compact product event for the signed-in
// player. It intentionally accepts no arbitrary metadata or device identifier.
func (s *Server) handleMobileAnalyticsEvent(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireMobile(w, r)
	if !ok {
		return
	}
	var req struct {
		EventName string `json:"event_name"`
		Screen    string `json:"screen"`
	}
	if !mobileDecode(w, r, &req) {
		return
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`).MatchString(req.EventName) || len([]rune(req.Screen)) > 64 {
		writeError(w, http.StatusBadRequest, "invalid_analytics_event")
		return
	}
	okRate, err := s.mobileRate(r.Context(), "event:"+p.ID, 240, time.Hour)
	if err != nil {
		mobileInternal(w)
		return
	}
	if !okRate {
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	if _, err = s.db.Exec(r.Context(), `INSERT INTO mobile_analytics_events(player_id,event_name,screen) VALUES($1,$2,$3)`, p.ID, req.EventName, req.Screen); err != nil {
		mobileInternal(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"success": true})
}

func (s *Server) handleMobileSupportMessages(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireMobile(w, r)
	if !ok {
		return
	}
	rows, err := s.queryMaps(r.Context(), `SELECT m.id,m.sender,m.body,m.created_at
FROM mobile_support_messages m JOIN mobile_support_tickets t ON t.id=m.ticket_id
WHERE t.player_id=$1 ORDER BY m.created_at ASC LIMIT 100`, p.ID)
	if err != nil {
		mobileInternal(w)
		return
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": rows})
}

func (s *Server) handleMobileSupportMessage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireMobile(w, r)
	if !ok {
		return
	}
	var req struct {
		Body string `json:"body"`
	}
	if !mobileDecode(w, r, &req) {
		return
	}
	body := strings.TrimSpace(req.Body)
	if len([]rune(body)) == 0 || len([]rune(body)) > 2000 {
		writeError(w, http.StatusBadRequest, "invalid_support_message")
		return
	}
	okRate, err := s.mobileRate(r.Context(), "support:"+p.ID, 20, time.Hour)
	if err != nil {
		mobileInternal(w)
		return
	}
	if !okRate {
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		mobileInternal(w)
		return
	}
	defer tx.Rollback(r.Context())
	var ticketID string
	err = tx.QueryRow(r.Context(), `INSERT INTO mobile_support_tickets(player_id) VALUES($1)
ON CONFLICT (player_id) WHERE status='open' DO UPDATE SET updated_at=now()
RETURNING id`, p.ID).Scan(&ticketID)
	if err == nil {
		_, err = tx.Exec(r.Context(), `INSERT INTO mobile_support_messages(ticket_id,sender,body) VALUES($1,'player',$2)`, ticketID, body)
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		mobileInternal(w)
		return
	}
	// Telegram delivery follows the committed database write. A transient bot
	// outage cannot make the player's support request disappear.
	s.sendMobileSupportTelegram(r.Context(), ticketID, p.ID, body)
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "ticket_id": ticketID})
}

func (s *Server) sendMobileSupportTelegram(ctx context.Context, ticketID, playerID, body string) {
	if strings.TrimSpace(s.cfg.SupportTelegramBotToken) == "" || len(s.cfg.SupportTelegramChatIDs) == 0 {
		return
	}
	text := fmt.Sprintf("Новое обращение ClubPay\n№ %s\nПользователь: %s\n\n%s", ticketID, playerID, body)
	for _, chatID := range s.cfg.SupportTelegramChatIDs {
		_ = sendTelegramMessageWithToken(ctx, s.cfg.SupportTelegramBotToken, chatID, text, nil)
	}
}

// handleMobilePCWake gives a player the same Wake-on-LAN acknowledgement as
// the manager panel, but only for an inactive PC that belongs to an active
// public club. A wake request never starts a paid session.
func (s *Server) handleMobilePCWake(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireMobile(w, r)
	if !ok {
		return
	}
	pcID := strings.TrimSpace(r.PathValue("pc_id"))
	if pcID == "" {
		writeError(w, http.StatusBadRequest, "pc_id is required")
		return
	}
	var externalPCID, status string
	err := s.db.QueryRow(r.Context(), `SELECT p.external_pc_id,p.status_cache
FROM pc_refs p JOIN clubs c ON c.id=p.club_id
WHERE p.id=$1 AND p.status_cache<>'deleted' AND c.status='active'`, pcID).Scan(&externalPCID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "pc not found")
		return
	}
	if err != nil {
		mobileInternal(w)
		return
	}
	if status != "sleeping" && status != "offline" {
		writeError(w, http.StatusConflict, "pc is already online")
		return
	}
	okRate, err := s.mobileRate(r.Context(), "wake:"+p.ID, 5, 15*time.Minute)
	if err != nil {
		mobileInternal(w)
		return
	}
	if !okRate {
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	if s.wakePC == nil {
		writeError(w, http.StatusConflict, "wake-on-LAN is not configured for this club")
		return
	}
	if err := s.wakePC(r.Context(), externalPCID); err != nil {
		writeError(w, http.StatusConflict, "wake failed: "+err.Error())
		return
	}
	_, _ = s.db.Exec(r.Context(), `INSERT INTO audit_logs(action,entity_type,entity_id,metadata) VALUES('mobile_pc_wake','pc_ref',$1,$2)`, pcID, []byte(`{"player_id":"`+p.ID+`"}`))
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "pc_id": pcID, "status": "wake_requested"})
}

type controllerActivationRequest struct {
	NodeMode string `json:"node_mode"`
}

type controllerEnrollmentRequest struct {
	Code     string `json:"code"`
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

type networkRequest struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type zoneRequest struct {
	Name             string `json:"name"`
	HourlyPriceTiyin int64  `json:"hourly_price_tiyin"`
	HourlyPriceUZS   int64  `json:"hourly_price_uzs"`
	SortOrder        int    `json:"sort_order"`
	Status           string `json:"status"`
}

type tariffRequest struct {
	ZoneID          string `json:"zone_id"`
	Name            string `json:"name"`
	DurationMinutes int    `json:"duration_minutes"`
	PriceTiyin      int64  `json:"price_tiyin"`
	PriceUZS        int64  `json:"price_uzs"`
	SortOrder       int    `json:"sort_order"`
	Status          string `json:"status"`
}

type pcRequest struct {
	ZoneID       string `json:"zone_id"`
	ExternalPCID string `json:"external_pc_id"`
	Number       int    `json:"number"`
	Label        string `json:"label"`
	MACAddress   string `json:"mac_address"`
	Status       string `json:"status"`
	QRToken      string `json:"qr_token"`
}

type agentEnrollmentRequest struct {
	ControllerURL         string `json:"controller_url"`
	FallbackControllerURL string `json:"fallback_controller_url"`
}

func normalizeMACAddress(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	mac, err := net.ParseMAC(value)
	if err != nil || len(mac) != 6 {
		return "", fmt.Errorf("mac_address must be a valid 6-byte MAC address")
	}
	return strings.ToLower(mac.String()), nil
}

type userRoleRequest struct {
	Name     string `json:"name"`
	Email    string `json:"email"`
	Phone    string `json:"phone"`
	Password string `json:"password"`
	Role     string `json:"role"`
	Status   string `json:"status"`
}

type createCheckoutRequest struct {
	QRToken         string `json:"qr_token"`
	TariffBlockID   string `json:"tariff_block_id"`
	AmountUZS       int64  `json:"amount_uzs"`
	PaymentProvider string `json:"payment_provider"`
	VoucherCode     string `json:"voucher_code"`
	PlayerAuthToken string `json:"player_auth_token"`
}

type startPlayerAuthRequest struct {
	QRToken string `json:"qr_token"`
}

type miniAppPlayerAuthRequest struct {
	QRToken  string `json:"qr_token"`
	InitData string `json:"init_data"`
}

type redeemPlayerBalanceRequest struct {
	QRToken         string `json:"qr_token"`
	PlayerAuthToken string `json:"player_auth_token"`
}

type checkoutSeed struct {
	ClubID, ClubName, PCID, ExternalPCID, PCStatus, QRType               string
	ExtensionGrantID                                                     string
	ZoneID                                                               string
	TariffID, TariffName                                                 string
	DurationMinutes                                                      int
	DurationSeconds                                                      int
	VoucherID                                                            string
	VoucherSeconds                                                       int
	PlayerID                                                             string
	AmountTiyin                                                          int64
	HourlyPriceTiyin                                                     int64
	ClickMerchantID, ClickServiceID, ClickMerchantUserID, ClickSecretKey string
	ClickClubCntrgID, ClickPlatformCntrgID                               string
	PaymeMerchantID, PaymeSecretKey                                      string
	PaymeClubReceiverID, PaymePlatformReceiverID                         string
	PlatformFeeBPS                                                       int
	LegalName, TIN                                                       string
	OFDMXIK, OFDPackageCode, OFDServiceName, OFDUnitCode                 string
	OFDVATPercent                                                        int
}

type paymentOrderForCallback struct {
	ID, ClubID, PCID, Status, ExternalPCID string
	ExtensionGrantID                       *string
	VoucherID                              *string
	PlayerID                               *string
	AmountTiyin                            int64
	DurationMinutes                        int
	DurationSeconds                        int
}

type paymentSuccess struct {
	Provider          string
	AmountTiyin       int64
	InvoiceID         string
	ProviderPaymentID string
	ReceiptURL        string
	PaidAt            time.Time
	PS                string
	CardPAN           string
}

type providerOrder struct {
	ID                       string
	InvoiceID                string
	Provider                 string
	ProviderPaymentID        string
	ProviderPrepareID        string
	ProviderTimeMS           int64
	ProviderPayload          []byte
	FiscalPayload            []byte
	AmountTiyin              int64
	Status                   string
	PaidAt                   *time.Time
	UpdatedAt                time.Time
	ClickSecretKey           string
	ClickServiceID           string
	ClickClubCntrgID         string
	ClickPlatformCntrgID     string
	PaymeMerchantID          string
	PaymeClubReceiverID      string
	PaymePlatformReceiverID  string
	SplitPlatformAmountTiyin int64
	SplitClubAmountTiyin     int64
}

type clickShopSplitRequest struct {
	Action            json.RawMessage `json:"action"`
	ClickPaydocID     json.RawMessage `json:"click_paydoc_id"`
	AttemptTransID    json.RawMessage `json:"attempt_trans_id"`
	ServiceID         json.RawMessage `json:"service_id"`
	MerchantPrepareID json.RawMessage `json:"merchant_prepare_id"`
	Params            json.RawMessage `json:"params"`
	SignTime          string          `json:"sign_time"`
	SignString        string          `json:"sign_string"`
}

func (r clickShopSplitRequest) actionString() string {
	return jsonScalarString(r.Action)
}

type paymeRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type paymeOrderParams struct {
	ID      string            `json:"id"`
	Time    int64             `json:"time"`
	Amount  int64             `json:"amount"`
	Account map[string]string `json:"account"`
}

type paymeTransactionParams struct {
	ID string `json:"id"`
}

type paymeCancelParams struct {
	ID     string `json:"id"`
	Reason int    `json:"reason"`
}

type paymeStatementParams struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

type paymeAuthCredentials struct {
	MerchantID string
	SecretKey  string
}

type paymeAPIError struct {
	Code    int
	Message string
	Data    string
}

func (e paymeAPIError) Error() string {
	return e.Message
}

type cashSessionRequest struct {
	PCID            string `json:"pc_id"`
	TariffBlockID   string `json:"tariff_block_id"`
	AmountUZS       int64  `json:"amount_uzs"`
	Reason          string `json:"reason"`
	FiscalReference string `json:"fiscal_reference"`
}

type adminPCStatusRequest struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type endGrantRequest struct {
	Reason           string `json:"reason"`
	RemainingMinutes int    `json:"remaining_minutes"`
	RemainingSeconds int    `json:"remaining_seconds"`
	RecipientPhone   string `json:"recipient_phone"`
	RecipientConsent bool   `json:"recipient_consent"`
}

type agentEndSessionRequest struct {
	ExternalPCID     string `json:"external_pc_id"`
	CoreSessionID    string `json:"core_session_id"`
	RecipientPhone   string `json:"recipient_phone"`
	RecipientConsent bool   `json:"recipient_consent"`
}

type createVoucherRequest struct {
	PaymentOrderID string `json:"payment_order_id"`
	MinutesLeft    int    `json:"minutes_left"`
	SecondsLeft    int    `json:"seconds_left"`
}

type redeemVoucherRequest struct {
	Code    string `json:"code"`
	QRToken string `json:"qr_token"`
}

type coreEventRequest struct {
	EventID       string         `json:"event_id"`
	EventType     string         `json:"event_type"`
	ClubID        string         `json:"club_id"`
	ExternalPCID  string         `json:"external_pc_id"`
	CoreSessionID string         `json:"core_session_id"`
	GrantID       string         `json:"grant_id"`
	OccurredAt    string         `json:"occurred_at"`
	Payload       map[string]any `json:"payload"`
}

type edgeEventBatch struct {
	ClubID string      `json:"club_id"`
	Events []edgeEvent `json:"events"`
}

type edgeEvent struct {
	EventID       string         `json:"event_id"`
	Type          string         `json:"type"`
	ExternalPCID  string         `json:"external_pc_id"`
	CoreSessionID string         `json:"core_session_id"`
	GrantID       string         `json:"grant_id"`
	CodeHash      string         `json:"code_hash"`
	OccurredAt    string         `json:"occurred_at"`
	Payload       map[string]any `json:"payload"`
}

type telegramUpdate struct {
	UpdateID int64           `json:"update_id"`
	Message  telegramMessage `json:"message"`
}

type telegramMessage struct {
	Text    string          `json:"text"`
	Chat    telegramChat    `json:"chat"`
	From    telegramUser    `json:"from"`
	Contact telegramContact `json:"contact"`
}

type telegramChat struct {
	ID int64 `json:"id"`
}

type telegramUser struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type telegramContact struct {
	PhoneNumber string `json:"phone_number"`
	UserID      int64  `json:"user_id"`
}

type telegramGetMeResponse struct {
	OK     bool `json:"ok"`
	Result struct {
		Username string `json:"username"`
	} `json:"result"`
}

type telegramUpdatesResponse struct {
	OK          bool             `json:"ok"`
	Description string           `json:"description"`
	Result      []telegramUpdate `json:"result"`
}

type telegramWebhookInfoResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
	Result      struct {
		URL string `json:"url"`
	} `json:"result"`
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) (authContext, bool) {
	auth, err := s.authFromRequest(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return authContext{}, false
	}
	return auth, true
}

func (s *Server) authFromRequest(r *http.Request) (authContext, error) {
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" && s.cfg.AdminAPIToken != "" {
		token = bearerToken(r.Header.Get("X-Admin-Token"))
	}
	if token != "" && s.cfg.AdminAPIToken != "" && token == s.cfg.AdminAPIToken {
		return authContext{Name: "Admin token", GlobalRole: "super_admin"}, nil
	}
	if token != "" {
		var auth authContext
		err := s.db.QueryRow(r.Context(), `
			SELECT u.id, u.name, COALESCE(u.email, ''), COALESCE(u.phone, ''), COALESCE(u.global_role, '')
			FROM auth_sessions s
			JOIN users u ON u.id = s.user_id
			WHERE s.token_hash = $1 AND s.expires_at > now() AND u.status = 'active'
		`, hashToken(token)).Scan(&auth.UserID, &auth.Name, &auth.Email, &auth.Phone, &auth.GlobalRole)
		if err == nil {
			return auth, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return authContext{}, err
		}
	}
	if !strings.EqualFold(s.cfg.AppEnv, "production") {
		return authContext{Name: "Development Super Admin", GlobalRole: "super_admin"}, nil
	}
	return authContext{}, fmt.Errorf("auth required")
}

func (s *Server) authPayload(ctx context.Context, auth authContext) (map[string]any, error) {
	clubs, err := s.clubsForAuth(ctx, auth)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"user": map[string]any{
			"id": auth.UserID, "name": auth.Name, "email": auth.Email, "phone": auth.Phone, "global_role": auth.GlobalRole,
		},
		"clubs": clubs,
	}, nil
}

func (s *Server) clubsForAuth(ctx context.Context, auth authContext) ([]map[string]any, error) {
	var rows pgx.Rows
	var err error
	if auth.IsSuperAdmin() {
		rows, err = s.db.Query(ctx, `
			SELECT c.id, c.name, COALESCE(c.slug, ''), c.status, 'super_admin' AS role,
			       COALESCE(c.network_id::text, ''), COALESCE(n.name, '')
			FROM clubs c
			LEFT JOIN club_networks n ON n.id = c.network_id
			WHERE c.status <> 'deleted'
			ORDER BY n.name, c.name
		`)
	} else {
		rows, err = s.db.Query(ctx, `
			WITH access AS (
				SELECT ucr.club_id, ucr.role
				FROM user_club_roles ucr
				WHERE ucr.user_id = $1 AND ucr.status = 'active'
				UNION ALL
				SELECT c.id, 'owner'
				FROM user_network_roles unr
				JOIN clubs c ON c.network_id = unr.network_id
				WHERE unr.user_id = $1 AND unr.status = 'active' AND c.status <> 'deleted'
			), preferred_access AS (
				SELECT DISTINCT ON (club_id) club_id, role
				FROM access
				ORDER BY club_id, CASE role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END
			)
			SELECT c.id, c.name, COALESCE(c.slug, ''), c.status, pa.role,
			       COALESCE(c.network_id::text, ''), COALESCE(n.name, '')
			FROM preferred_access pa
			JOIN clubs c ON c.id = pa.club_id
			LEFT JOIN club_networks n ON n.id = c.network_id
			WHERE c.status <> 'deleted'
			ORDER BY n.name, c.name
		`, auth.UserID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	clubs := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, slug, status, role, networkID, networkName string
		if err := rows.Scan(&id, &name, &slug, &status, &role, &networkID, &networkName); err != nil {
			return nil, err
		}
		clubs = append(clubs, map[string]any{"id": id, "name": name, "slug": slug, "status": status, "role": role, "network_id": networkID, "network_name": networkName})
	}
	return clubs, rows.Err()
}

func (s *Server) networksForAuth(ctx context.Context, auth authContext) ([]map[string]any, error) {
	var rows pgx.Rows
	var err error
	if auth.IsSuperAdmin() {
		rows, err = s.db.Query(ctx, `
			SELECT id, name, slug, status, 'super_admin' AS role
			FROM club_networks
			WHERE status <> 'deleted'
			ORDER BY name
		`)
	} else {
		rows, err = s.db.Query(ctx, `
			SELECT DISTINCT n.id, n.name, n.slug, n.status,
			       CASE WHEN unr.user_id IS NOT NULL THEN 'owner' ELSE 'member' END AS role
			FROM club_networks n
			LEFT JOIN user_network_roles unr ON unr.network_id = n.id AND unr.user_id = $1 AND unr.status = 'active'
			WHERE n.status <> 'deleted'
			  AND (
				unr.user_id IS NOT NULL
				OR EXISTS (
					SELECT 1
					FROM clubs c
					JOIN user_club_roles ucr ON ucr.club_id = c.id
					WHERE c.network_id = n.id AND ucr.user_id = $1 AND ucr.status = 'active'
				)
			  )
			ORDER BY n.name
		`, auth.UserID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	networks := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, slug, status, role string
		if err := rows.Scan(&id, &name, &slug, &status, &role); err != nil {
			return nil, err
		}
		networks = append(networks, map[string]any{"id": id, "name": name, "slug": slug, "status": status, "role": role})
	}
	return networks, rows.Err()
}

func (s *Server) ensureActiveNetwork(ctx context.Context, networkID string) error {
	if strings.TrimSpace(networkID) == "" {
		return fmt.Errorf("network_id is required")
	}
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM club_networks WHERE id = $1 AND status = 'active')`, networkID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("network not found or inactive")
	}
	return nil
}

func (s *Server) resolveRequestClub(w http.ResponseWriter, r *http.Request, auth authContext, roles ...string) (string, bool) {
	clubID := strings.TrimSpace(r.URL.Query().Get("club_id"))
	if clubID == "" {
		var err error
		clubID, err = s.defaultClubID(r.Context(), auth)
		if err != nil {
			writeError(w, http.StatusForbidden, "club access required")
			return "", false
		}
	}
	if _, ok := s.requireClubRole(w, r, auth, clubID, roles...); !ok {
		return "", false
	}
	return clubID, true
}

func (s *Server) defaultClubID(ctx context.Context, auth authContext) (string, error) {
	clubs, err := s.clubsForAuth(ctx, auth)
	if err != nil {
		return "", err
	}
	if len(clubs) == 0 {
		return "", pgx.ErrNoRows
	}
	id, _ := clubs[0]["id"].(string)
	if id == "" {
		return "", pgx.ErrNoRows
	}
	return id, nil
}

func (s *Server) networkIDForClub(ctx context.Context, clubID string) (string, error) {
	var networkID string
	err := s.db.QueryRow(ctx, `
		SELECT network_id::text
		FROM clubs
		WHERE id = $1 AND network_id IS NOT NULL AND status <> 'deleted'
	`, clubID).Scan(&networkID)
	return networkID, err
}

func (s *Server) upsertNetworkOwner(ctx context.Context, userID, clubID, status string) error {
	networkID, err := s.networkIDForClub(ctx, clubID)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO user_network_roles (user_id, network_id, role, status)
		VALUES ($1, $2, 'owner', COALESCE(NULLIF($3, ''), 'active'))
		ON CONFLICT (user_id, network_id) DO UPDATE
		SET role = EXCLUDED.role, status = EXCLUDED.status, updated_at = now()
	`, userID, networkID, status)
	return err
}

func (s *Server) deactivateNetworkOwner(ctx context.Context, userID, clubID string) error {
	networkID, err := s.networkIDForClub(ctx, clubID)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		UPDATE user_network_roles
		SET status = 'deleted', updated_at = now()
		WHERE user_id = $1 AND network_id = $2
	`, userID, networkID)
	return err
}

func (s *Server) hasNetworkOwner(ctx context.Context, userID, clubID string) (bool, error) {
	networkID, err := s.networkIDForClub(ctx, clubID)
	if err != nil {
		return false, err
	}
	var exists bool
	err = s.db.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM user_network_roles
			WHERE user_id = $1 AND network_id = $2 AND role = 'owner' AND status <> 'deleted'
		)
	`, userID, networkID).Scan(&exists)
	return exists, err
}

func (s *Server) upsertClubRole(ctx context.Context, userID, clubID, role, status string) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO user_club_roles (user_id, club_id, role, status)
		VALUES ($1, $2, $3, COALESCE(NULLIF($4, ''), 'active'))
		ON CONFLICT (user_id, club_id) DO UPDATE
		SET role = EXCLUDED.role, status = EXCLUDED.status, updated_at = now()
	`, userID, clubID, role, status)
	return err
}

func (s *Server) requireClubRole(w http.ResponseWriter, r *http.Request, auth authContext, clubID string, roles ...string) (string, bool) {
	role, err := s.clubRole(r.Context(), auth, clubID)
	if err != nil {
		writeError(w, http.StatusForbidden, "club access required")
		return "", false
	}
	if auth.IsSuperAdmin() || roleAllowed(role, roles...) {
		return role, true
	}
	writeError(w, http.StatusForbidden, "not enough permissions")
	return "", false
}

func (s *Server) clubRole(ctx context.Context, auth authContext, clubID string) (string, error) {
	if clubID == "" {
		return "", fmt.Errorf("club_id is required")
	}
	if auth.IsSuperAdmin() {
		var exists bool
		err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM clubs WHERE id = $1 AND status <> 'deleted')`, clubID).Scan(&exists)
		if err != nil || !exists {
			return "", fmt.Errorf("club access required")
		}
		return "super_admin", nil
	}
	var role string
	err := s.db.QueryRow(ctx, `
		WITH access AS (
			SELECT role, CASE role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END AS priority
			FROM user_club_roles
			WHERE user_id = $1 AND club_id = $2 AND status = 'active'
			UNION ALL
			SELECT 'owner', 0
			FROM user_network_roles unr
			JOIN clubs c ON c.network_id = unr.network_id
			WHERE unr.user_id = $1 AND c.id = $2 AND unr.status = 'active' AND c.status <> 'deleted'
		)
		SELECT role FROM access ORDER BY priority LIMIT 1
	`, auth.UserID, clubID).Scan(&role)
	return role, err
}

func roleAllowed(role string, roles ...string) bool {
	if len(roles) == 0 {
		return true
	}
	for _, allowed := range roles {
		if role == allowed {
			return true
		}
	}
	return false
}

func minutesForAmount(amountTiyin, hourlyPriceTiyin int64) int {
	return secondsToMinutesCeil(secondsForAmount(amountTiyin, hourlyPriceTiyin))
}

func secondsForAmount(amountTiyin, hourlyPriceTiyin int64) int {
	if amountTiyin <= 0 || hourlyPriceTiyin <= 0 {
		return 0
	}
	seconds := int((amountTiyin*3600 + hourlyPriceTiyin - 1) / hourlyPriceTiyin)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func priceTiyinFromUZS(priceTiyin, priceUZS int64) int64 {
	if priceTiyin > 0 {
		return priceTiyin
	}
	if priceUZS > 0 {
		return priceUZS * 100
	}
	return 0
}

func canAssignClubRole(actorRole string, targetRole string) bool {
	switch actorRole {
	case "super_admin":
		return targetRole == "owner" || targetRole == "admin"
	case "owner":
		return targetRole == "admin"
	default:
		return false
	}
}

func isClubRole(role string) bool {
	switch role {
	case "owner", "admin":
		return true
	default:
		return false
	}
}

func (s *Server) clubSettings(ctx context.Context, clubID string, includeTechnicalFields bool) (map[string]any, error) {
	var club map[string]any
	clubRows, err := s.db.Query(ctx, `
		SELECT c.id, c.name, COALESCE(c.slug, ''), COALESCE(c.legal_name, ''), COALESCE(c.tin, ''), COALESCE(c.address, ''),c.latitude,c.longitude,
		       c.timezone, c.status, COALESCE(c.network_id::text, ''), COALESCE(n.name, ''),
		       COALESCE(click_merchant_id, ''), COALESCE(click_service_id, ''), COALESCE(click_merchant_user_id, ''), COALESCE(click_secret_key, ''),
		       COALESCE(click_club_cntrg_id, ''), COALESCE(click_platform_cntrg_id, ''),
		       COALESCE(payme_merchant_id, ''), COALESCE(payme_secret_key, ''),
		       COALESCE(payme_club_receiver_id, ''), COALESCE(payme_platform_receiver_id, ''),
		       platform_fee_bps, COALESCE(ofd_mxik, ''), COALESCE(ofd_package_code, ''),
		       COALESCE(ofd_service_name, ''), COALESCE(ofd_unit_code, ''), COALESCE(ofd_vat_percent, 0), c.created_at
		FROM clubs c
		LEFT JOIN club_networks n ON n.id = c.network_id
		WHERE c.id = $1
	`, clubID)
	if err != nil {
		return nil, err
	}
	defer clubRows.Close()
	if clubRows.Next() {
		var id, name, slug, legalName, tin, address, timezone, status, networkID, networkName string
		var latitude, longitude *float64
		var clickMerchantID, clickServiceID, clickMerchantUserID, clickSecretKey, clickClubCntrgID, clickPlatformCntrgID string
		var paymeMerchantID, paymeSecretKey, paymeClubReceiverID, paymePlatformReceiverID, mxik, packageCode, serviceName, unitCode string
		var feeBPS, vatPercent int
		var createdAt time.Time
		if err := clubRows.Scan(
			&id, &name, &slug, &legalName, &tin, &address, &latitude, &longitude, &timezone, &status, &networkID, &networkName,
			&clickMerchantID, &clickServiceID, &clickMerchantUserID, &clickSecretKey, &clickClubCntrgID, &clickPlatformCntrgID,
			&paymeMerchantID, &paymeSecretKey, &paymeClubReceiverID, &paymePlatformReceiverID,
			&feeBPS, &mxik, &packageCode, &serviceName, &unitCode, &vatPercent, &createdAt,
		); err != nil {
			return nil, err
		}
		clickConnected, _ := s.clickReady(clickMerchantID, clickServiceID, clickMerchantUserID, clickSecretKey)
		paymeConnected, _ := s.paymeReady(paymeMerchantID, paymeSecretKey)
		paymentConnected := clickConnected || paymeConnected
		effectiveFeeBPS := s.effectivePlatformFeeBPS(feeBPS)
		clickSplitConnected := clickClubCntrgID != "" && (effectiveFeeBPS <= 0 || clickPlatformCntrgID != "")
		paymeSplitConnected := paymeClubReceiverID != "" && (effectiveFeeBPS <= 0 || paymePlatformReceiverID != "")
		payoutsConnected := paymentConnected && (!s.cfg.SplitPaymentsEnabled || effectiveFeeBPS <= 0 || clickSplitConnected || paymeSplitConnected)
		fiscalConnected := mxik != "" && packageCode != "" && serviceName != ""
		if !includeTechnicalFields {
			clickMerchantID = ""
			clickServiceID = ""
			clickMerchantUserID = ""
			clickSecretKey = ""
			clickClubCntrgID = ""
			clickPlatformCntrgID = ""
			paymeMerchantID = ""
			paymeSecretKey = ""
			paymeClubReceiverID = ""
			paymePlatformReceiverID = ""
			mxik = ""
			packageCode = ""
			serviceName = ""
			unitCode = ""
			vatPercent = 0
		}
		club = map[string]any{
			"id": id, "network_id": networkID, "network_name": networkName, "name": name, "slug": slug, "legal_name": legalName, "tin": tin, "address": address, "latitude": latitude, "longitude": longitude,
			"timezone": timezone, "status": status,
			"click_merchant_id": clickMerchantID, "click_service_id": clickServiceID,
			"click_merchant_user_id": clickMerchantUserID, "click_secret_key": clickSecretKey,
			"click_club_cntrg_id": clickClubCntrgID, "click_platform_cntrg_id": clickPlatformCntrgID,
			"payme_merchant_id": paymeMerchantID, "payme_secret_key": paymeSecretKey,
			"payme_club_receiver_id": paymeClubReceiverID, "payme_platform_receiver_id": paymePlatformReceiverID,
			"platform_fee_bps": feeBPS, "effective_platform_fee_bps": effectiveFeeBPS, "ofd_mxik": mxik, "ofd_package_code": packageCode,
			"ofd_service_name": serviceName, "ofd_unit_code": unitCode, "ofd_vat_percent": vatPercent, "created_at": createdAt,
			"payment_connected": paymentConnected, "click_connected": clickConnected, "payme_connected": paymeConnected,
			"payouts_connected": payoutsConnected, "fiscal_connected": fiscalConnected,
		}
	}
	if club == nil {
		return nil, pgx.ErrNoRows
	}

	zones, err := s.listZones(ctx, clubID)
	if err != nil {
		return nil, err
	}
	tariffs, err := s.listTariffs(ctx, clubID)
	if err != nil {
		return nil, err
	}
	pcs, err := s.listPCsWithQR(ctx, clubID)
	if err != nil {
		return nil, err
	}
	users, err := s.listClubUsers(ctx, clubID)
	if err != nil {
		return nil, err
	}
	routes, err := s.agentControllerRoutes(ctx, clubID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"club": club, "zones": zones, "tariffs": tariffs, "pcs": pcs, "users": users, "agent_controller_routes": routes}, nil
}

func (s *Server) listZones(ctx context.Context, clubID string) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `SELECT id, name, hourly_price_tiyin, sort_order, status FROM zones WHERE club_id = $1 AND status <> 'deleted' ORDER BY sort_order, name`, clubID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, status string
		var hourlyPrice int64
		var sortOrder int
		if err := rows.Scan(&id, &name, &hourlyPrice, &sortOrder, &status); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"id": id, "name": name, "hourly_price_tiyin": hourlyPrice, "hourly_price_uzs": hourlyPrice / 100,
			"sort_order": sortOrder, "status": status,
		})
	}
	return result, nil
}

func (s *Server) listTariffs(ctx context.Context, clubID string) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `
		SELECT t.id, t.zone_id, z.name, t.name, t.duration_minutes, t.price_tiyin, t.sort_order, t.status
		FROM tariff_blocks t
		JOIN zones z ON z.id = t.zone_id
		WHERE t.club_id = $1 AND t.status <> 'deleted' AND z.status <> 'deleted'
		ORDER BY z.sort_order, t.sort_order, t.duration_minutes
	`, clubID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var id, zoneID, zoneName, name, status string
		var duration, sortOrder int
		var price int64
		if err := rows.Scan(&id, &zoneID, &zoneName, &name, &duration, &price, &sortOrder, &status); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"id": id, "zone_id": zoneID, "zone": zoneName, "name": name, "duration_minutes": duration,
			"price_tiyin": price, "price_uzs": price / 100, "sort_order": sortOrder, "status": status,
		})
	}
	return result, nil
}

func (s *Server) listPCsWithQR(ctx context.Context, clubID string) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `
		SELECT p.id, p.zone_id, z.name, p.external_pc_id, p.number, p.label, COALESCE(p.mac_address, ''),
		       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE p.status_cache END,
		       COALESCE(q.public_token, '')
		FROM pc_refs p
		JOIN zones z ON z.id = p.zone_id
		LEFT JOIN LATERAL (
			SELECT public_token FROM qr_codes
			WHERE pc_ref_id = p.id AND type = 'static_pc' AND status = 'active'
			ORDER BY created_at DESC
			LIMIT 1
		) q ON true
		WHERE p.club_id = $1 AND p.status_cache <> 'deleted' AND z.status <> 'deleted'
		ORDER BY p.number
	`, clubID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var id, zoneID, zoneName, externalID, label, macAddress, status, token string
		var number int
		if err := rows.Scan(&id, &zoneID, &zoneName, &externalID, &number, &label, &macAddress, &status, &token); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"id": id, "zone_id": zoneID, "zone": zoneName, "external_pc_id": externalID, "number": number,
			"label": label, "mac_address": macAddress, "status": status, "qr_token": token, "qr_url": s.staticPCQRCodeURL(token),
		})
	}
	return result, nil
}

func (s *Server) listClubUsers(ctx context.Context, clubID string) ([]map[string]any, error) {
	rows, err := s.db.Query(ctx, `
		WITH access AS (
			SELECT ucr.user_id, ucr.role, ucr.status, ucr.created_at, 'club' AS scope,
			       CASE ucr.role WHEN 'owner' THEN 0 WHEN 'admin' THEN 1 ELSE 2 END AS priority
			FROM user_club_roles ucr
			WHERE ucr.club_id = $1 AND ucr.status <> 'deleted'
			UNION ALL
			SELECT unr.user_id, 'owner', unr.status, unr.created_at, 'network', 0
			FROM user_network_roles unr
			JOIN clubs c ON c.network_id = unr.network_id
			WHERE c.id = $1 AND unr.status <> 'deleted'
		), preferred_access AS (
			SELECT DISTINCT ON (user_id) user_id, role, status, created_at, scope
			FROM access
			ORDER BY user_id, priority
		)
		SELECT u.id, u.name, COALESCE(u.email, ''), COALESCE(u.phone, ''), pa.role, pa.status, pa.created_at, pa.scope
		FROM preferred_access pa
		JOIN users u ON u.id = pa.user_id
		ORDER BY pa.role, u.name
	`, clubID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	for rows.Next() {
		var id, name, email, phone, role, status, scope string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &email, &phone, &role, &status, &createdAt, &scope); err != nil {
			return nil, err
		}
		result = append(result, map[string]any{
			"id": id, "name": name, "email": email, "phone": phone, "role": role, "status": status, "scope": scope, "created_at": createdAt,
		})
	}
	return result, nil
}

func (s *Server) clubIDForEntity(ctx context.Context, table, id string) (string, error) {
	allowed := map[string]string{
		"zones":         "SELECT club_id FROM zones WHERE id = $1",
		"tariff_blocks": "SELECT club_id FROM tariff_blocks WHERE id = $1",
		"pc_refs":       "SELECT club_id FROM pc_refs WHERE id = $1",
	}
	query, ok := allowed[table]
	if !ok {
		return "", fmt.Errorf("unsupported entity table")
	}
	var clubID string
	err := s.db.QueryRow(ctx, query, id).Scan(&clubID)
	return clubID, err
}

func (s *Server) zoneBelongsToClub(ctx context.Context, zoneID, clubID string) bool {
	var ok bool
	_ = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM zones WHERE id = $1 AND club_id = $2 AND status <> 'deleted')`, zoneID, clubID).Scan(&ok)
	return ok
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

func writeClickResponse(w http.ResponseWriter, clickTransID, merchantTransID, merchantPrepareID string, code int, note string, extra ...any) {
	payload := map[string]any{
		"click_trans_id":    clickTransID,
		"merchant_trans_id": merchantTransID,
		"error":             code,
		"error_note":        note,
	}
	if merchantPrepareID != "" {
		payload["merchant_prepare_id"] = merchantPrepareID
	}
	for i := 0; i+1 < len(extra); i += 2 {
		key, ok := extra[i].(string)
		if ok {
			payload[key] = extra[i+1]
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func writeClickShopSplitResponse(w http.ResponseWriter, clickPaydocID, attemptTransID, merchantPrepareID string, code int, note string, extra ...any) {
	payload := map[string]any{
		"error":      code,
		"error_note": note,
	}
	if clickPaydocID != "" {
		payload["click_paydoc_id"] = numericResponseValue(clickPaydocID)
	}
	if attemptTransID != "" {
		payload["attempt_trans_id"] = numericResponseValue(attemptTransID)
	}
	if merchantPrepareID != "" {
		payload["merchant_prepare_id"] = numericResponseValue(merchantPrepareID)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		key, ok := extra[i].(string)
		if ok {
			payload[key] = extra[i+1]
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func numericResponseValue(value string) any {
	if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
		return parsed
	}
	return value
}

func writePaymeResult(w http.ResponseWriter, id any, result any) {
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writePaymeError(w http.ResponseWriter, id any, code int, message string, data ...string) {
	errorPayload := map[string]any{
		"code": code,
		"message": map[string]string{
			"ru": message,
			"uz": message,
			"en": message,
		},
	}
	if len(data) > 0 && strings.TrimSpace(data[0]) != "" {
		errorPayload["data"] = strings.TrimSpace(data[0])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   errorPayload,
	})
}

func (s *Server) ensureNoAcceptedGrants(ctx context.Context, query string, arg any, message string) error {
	var exists bool
	if err := s.db.QueryRow(ctx, query, arg).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%s", message)
	}
	return nil
}

func writeConflictIfUnique(w http.ResponseWriter, err error, message string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		writeError(w, http.StatusConflict, message)
		return true
	}
	return false
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Idempotency-Key, X-Edge-Token, X-Telegram-Bot-Api-Secret-Token")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func randomHex(bytesLen int) string {
	bytes := make([]byte, bytesLen)
	if _, err := rand.Read(bytes); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(bytes)
}

func newStaticQRToken() string {
	return "pc_" + randomHex(32)
}

func insertStaticQRCode(ctx context.Context, tx pgx.Tx, clubID, pcID string) (string, error) {
	for attempt := 0; attempt < 5; attempt++ {
		token := newStaticQRToken()
		_, err := tx.Exec(ctx, `
			INSERT INTO qr_codes (club_id, pc_ref_id, public_token, type, status)
			VALUES ($1, $2, $3, 'static_pc', 'active')
		`, clubID, pcID, token)
		if err == nil {
			return token, nil
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			return "", err
		}
	}
	return "", fmt.Errorf("could not generate a unique QR token")
}

func hashCode(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(strings.ToUpper(code))))
	return hex.EncodeToString(sum[:])
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

func hashPassword(password string) string {
	return authsecurity.HashPassword(password)
}

func slugify(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var builder strings.Builder
	lastDash := false
	for _, char := range value {
		isAlphaNum := (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9')
		if isAlphaNum {
			builder.WriteRune(char)
			lastDash = false
			continue
		}
		if !lastDash && builder.Len() > 0 {
			builder.WriteRune('-')
			lastDash = true
		}
	}
	result := strings.Trim(builder.String(), "-")
	if result == "" {
		return "club-" + randomHex(3)
	}
	return result
}

func sanitizeNodeID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var out strings.Builder
	previousDash := false
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			out.WriteRune(char)
			previousDash = false
			continue
		}
		if !previousDash && out.Len() > 0 {
			out.WriteByte('-')
			previousDash = true
		}
	}
	return strings.Trim(out.String(), "-")
}

func (s *Server) uniqueExternalPCID(ctx context.Context, clubID, label, currentPCID string) string {
	base := slugify(label)
	if strings.HasPrefix(base, "club-") {
		base = "pc-" + randomHex(3)
	}
	for index := 0; index < 200; index++ {
		candidate := base
		if index > 0 {
			candidate = fmt.Sprintf("%s-%d", base, index+1)
		}
		var exists bool
		err := s.db.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM pc_refs
				WHERE club_id = $1 AND external_pc_id = $2 AND id::text <> COALESCE(NULLIF($3, ''), '00000000-0000-0000-0000-000000000000')
			)
		`, clubID, candidate, currentPCID).Scan(&exists)
		if err != nil || !exists {
			return candidate
		}
	}
	return base + "-" + randomHex(3)
}

func qrURL(baseURL, token string) string {
	if token == "" {
		return ""
	}
	return strings.TrimRight(baseURL, "/") + "/qr/" + token
}

// miniAppURL is a Telegram deep link, not an identity token. The opaque QR
// token selects a PC only; the API verifies Telegram's signed initData before
// it reveals a profile or permits a balance redemption.
func (s *Server) miniAppURL(token string) string {
	username := strings.TrimPrefix(strings.TrimSpace(s.cfg.TelegramBotUsername), "@")
	if token == "" || username == "" || !s.cfg.TelegramMiniAppEnabled {
		return ""
	}
	return fmt.Sprintf("https://t.me/%s?startapp=%s", url.PathEscape(username), url.QueryEscape(token))
}

func (s *Server) staticPCQRCodeURL(token string) string {
	if miniAppLink := s.miniAppURL(token); miniAppLink != "" {
		return miniAppLink
	}
	return qrURL(s.cfg.FrontendBaseURL, token)
}

func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// agentEndReason translates Clubpay's free-form/admin reasons to the fixed
// vocabulary accepted by the Agent Core/Agent contract.
func agentEndReason(reason string) string {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "TIME_UP", "TIME_EXPIRED", "TIME_EXPIRES", "TIMEOUT":
		return "TIME_UP"
	case "REFUND", "REFUNDED":
		return "REFUND"
	case "CLIENT_LEFT", "CLIENT_LEFT_EARLY":
		return "CLIENT_LEFT"
	case "ERROR", "FAILED":
		return "ERROR"
	default:
		return "MANAGER"
	}
}

func (s *Server) paymentProviderOptions(clickMerchantID, clickServiceID, clickMerchantUserID, clickSecretKey, paymeMerchantID, paymeSecretKey string) []map[string]any {
	paymeReady, paymeMessage := s.paymeReady(paymeMerchantID, paymeSecretKey)
	clickReady, clickMessage := s.clickReady(clickMerchantID, clickServiceID, clickMerchantUserID, clickSecretKey)
	if s.onlinePaymentsDisabledForNode() {
		paymeReady = false
		clickReady = false
		paymeMessage = "Онлайн-оплата отключена на аварийном ПК менеджера"
		clickMessage = "Онлайн-оплата отключена на аварийном ПК менеджера"
	}
	providers := []map[string]any{
		{
			"provider":   payments.ProviderPayme,
			"label":      "Payme",
			"configured": paymeReady,
			"sandbox":    s.isPaymeSandbox(),
			"message":    paymeMessage,
		},
		{
			"provider":   payments.ProviderClick,
			"label":      "Click",
			"configured": clickReady,
			"sandbox":    false,
			"message":    clickMessage,
		},
	}
	if s.cfg.MockPaymentsEnabled {
		providers = append(providers, map[string]any{
			"provider":   payments.ProviderMock,
			"label":      "Тест",
			"configured": true,
			"sandbox":    true,
			"message":    "Тестовая оплата без внешнего провайдера",
		})
	}
	return providers
}

func mobileTestPaymentOption() map[string]any {
	return map[string]any{
		"provider":   payments.ProviderMock,
		"label":      "Тестовая оплата",
		"configured": true,
		"sandbox":    true,
		"message":    "Только для разрешённого тестового профиля",
	}
}

func (s *Server) mobileTestPaymentAllowed(player playerIdentity) bool {
	if !s.cfg.MobileTestPaymentsEnabled || player.Phone == "" {
		return false
	}
	// During the closed mobile beta an empty allowlist deliberately enables the
	// flow for every verified mobile profile. The provider is still absent from
	// public QR/web responses and can be switched off with one deploy variable.
	if len(s.cfg.MobileTestPaymentPhones) == 0 {
		return true
	}
	for _, allowed := range s.cfg.MobileTestPaymentPhones {
		if player.Phone == allowed {
			return true
		}
	}
	return false
}

func (s *Server) mobileTestPaymentAllowedRequest(ctx context.Context, r *http.Request) bool {
	token := mobileBearer(r)
	if token == "" {
		return false
	}
	player, err := s.mobilePlayer(ctx, s.db, token)
	return err == nil && s.mobileTestPaymentAllowed(player)
}

func (s *Server) mobileTestPaymentAllowedContext(ctx context.Context) bool {
	op, ok := ctx.Value(mobileOperationKey{}).(mobileOperationContext)
	return ok && s.mobileTestPaymentAllowed(playerIdentity{ID: op.Player, Phone: op.Phone})
}

func (s *Server) ensureCheckoutProviderReady(ctx context.Context, provider string, seed checkoutSeed) error {
	switch provider {
	case payments.ProviderPayme:
		if s.onlinePaymentsDisabledForNode() {
			return errors.New("Онлайн-оплата отключена на аварийном ПК менеджера")
		}
		ready, message := s.paymeReady(seed.PaymeMerchantID, seed.PaymeSecretKey)
		if !ready {
			return errors.New(message)
		}
	case payments.ProviderClick:
		if s.onlinePaymentsDisabledForNode() {
			return errors.New("Онлайн-оплата отключена на аварийном ПК менеджера")
		}
		ready, message := s.clickReady(seed.ClickMerchantID, seed.ClickServiceID, seed.ClickMerchantUserID, seed.ClickSecretKey)
		if !ready {
			return errors.New(message)
		}
	case payments.ProviderMock:
		if !s.cfg.MockPaymentsEnabled && !s.mobileTestPaymentAllowedContext(ctx) {
			return errors.New("Тестовая оплата отключена")
		}
	}
	return nil
}

func (s *Server) isPaymeSandbox() bool {
	return strings.Contains(strings.ToLower(s.cfg.PaymeCheckoutURL), "test.paycom.uz")
}

func (s *Server) paymeReady(clubMerchantID, clubSecretKey string) (bool, string) {
	merchantID := defaultString(clubMerchantID, s.cfg.PaymeMerchantID)
	secretKey := defaultString(clubSecretKey, s.cfg.PaymeSecretKey)
	missing := make([]string, 0, 2)
	if !usableProviderCredential(merchantID) {
		missing = append(missing, "merchant ID")
	}
	if !usableProviderCredential(secretKey) {
		missing = append(missing, "TEST_KEY/secret key")
	}
	if len(missing) > 0 {
		return false, "Payme не настроен: укажите " + strings.Join(missing, " и ")
	}
	if s.isPaymeSandbox() {
		return true, "Payme sandbox готов"
	}
	return true, "Payme готов"
}

func (s *Server) clickReady(clubMerchantID, clubServiceID, clubMerchantUserID, clubSecretKey string) (bool, string) {
	merchantID := defaultString(clubMerchantID, s.cfg.ClickMerchantID)
	serviceID := defaultString(clubServiceID, s.cfg.ClickServiceID)
	merchantUserID := defaultString(clubMerchantUserID, s.cfg.ClickMerchantUserID)
	secretKey := defaultString(clubSecretKey, s.cfg.ClickSecretKey)
	missing := make([]string, 0, 4)
	if !usableProviderCredential(merchantID) {
		missing = append(missing, "merchant ID")
	}
	if !usableProviderCredential(serviceID) {
		missing = append(missing, "service ID")
	}
	if !usableProviderCredential(merchantUserID) {
		missing = append(missing, "merchant user ID")
	}
	if !usableProviderCredential(secretKey) {
		missing = append(missing, "secret key")
	}
	if len(missing) > 0 {
		return false, "Click не настроен: укажите " + strings.Join(missing, ", ")
	}
	return true, "Click готов"
}

func usableProviderCredential(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	lower := strings.ToLower(value)
	placeholders := []string{
		"test_merchant",
		"test_secret",
		"click_test_",
		"payme_test_",
		"placeholder",
		"your_",
		"{",
		"}",
	}
	for _, placeholder := range placeholders {
		if strings.Contains(lower, placeholder) {
			return false
		}
	}
	return true
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.AdminAPIToken == "" {
		return true
	}
	if bearerToken(r.Header.Get("Authorization")) == s.cfg.AdminAPIToken {
		return true
	}
	writeError(w, http.StatusUnauthorized, "admin token required")
	return false
}

func (s *Server) requireCore(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.CoreToken == "" {
		return true
	}
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("X-Agent-Token"))
	}
	if token == "" {
		token = strings.TrimSpace(r.URL.Query().Get("agent_token"))
	}
	if token == "" {
		token = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	if token == s.cfg.CoreToken {
		return true
	}
	writeError(w, http.StatusUnauthorized, "core token required")
	return false
}

// requireEdge returns the club bound to an enrolled Controller Node. An empty
// club means a legacy/global server token, which is intentionally kept for the
// cloud node and existing deployments.
func (s *Server) requireEdge(w http.ResponseWriter, r *http.Request) (string, bool) {
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("X-Edge-Token"))
	}
	if (s.cfg.EdgeSyncToken != "" && token == s.cfg.EdgeSyncToken) || (s.cfg.CoreToken != "" && token == s.cfg.CoreToken) {
		return "", true
	}
	if token != "" {
		var clubID string
		err := s.db.QueryRow(r.Context(), `
			SELECT club_id::text
			FROM controller_nodes
			WHERE sync_token_hash = $1 AND status = 'active'
		`, hashToken(token)).Scan(&clubID)
		if err == nil {
			return clubID, true
		}
	}
	if s.cfg.EdgeSyncToken == "" && !strings.EqualFold(s.cfg.AppEnv, "production") {
		return "", true
	}
	writeError(w, http.StatusUnauthorized, "edge token required")
	return "", false
}

func bearerToken(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(strings.ToLower(value), "bearer ") {
		return strings.TrimSpace(value[7:])
	}
	return value
}

func normalizePhone(value string) string {
	digits := strings.Builder{}
	for _, r := range value {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	phone := digits.String()
	if phone == "" {
		return ""
	}
	if strings.HasPrefix(phone, "998") {
		return "+" + phone
	}
	if len(phone) == 9 {
		return "+998" + phone
	}
	if strings.HasPrefix(strings.TrimSpace(value), "+") {
		return "+" + phone
	}
	return "+" + phone
}

func isPayablePCStatus(status string) bool {
	return status == "available" || status == "sleeping"
}

func isSessionExtensionState(status string) bool {
	return status == "occupied" || status == "frozen"
}

func canUseQRForSession(status, qrType string) bool {
	return isPayablePCStatus(status) || (isSessionExtensionState(status) && qrType == "session_extend")
}

func (s *Server) sessionGraceDuration() time.Duration {
	seconds := s.cfg.SessionGraceSeconds
	if seconds <= 0 {
		seconds = 10 * 60
	}
	return time.Duration(seconds) * time.Second
}

func sessionExtendQRActive(boundGrantID, activeGrantID string, expiresAt *time.Time, now time.Time) bool {
	return boundGrantID != "" && boundGrantID == activeGrantID && expiresAt != nil && expiresAt.After(now)
}

func (s *Server) refreshConnectedPCStatus(externalPCID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := s.core.GetPCStatus(ctx, externalPCID)
	if err != nil || !status.AgentOnline || !isKnownPCStatus(status.Status) {
		return
	}
	result, err := s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = $1 WHERE external_pc_id = $2`, status.Status, externalPCID)
	if err == nil && result.RowsAffected() > 0 {
		s.syncAfterCoreEvent(coreEventRequest{
			EventID:      "status_refresh_" + randomHex(12),
			EventType:    "pc_status_changed",
			ExternalPCID: externalPCID,
			OccurredAt:   time.Now().UTC().Format(time.RFC3339),
			Payload:      map[string]any{"status": status.Status},
		})
	}
}

func isKnownPCStatus(status string) bool {
	switch status {
	case "available", "occupied", "frozen", "sleeping", "offline", "maintenance", "blocked", "unknown":
		return true
	default:
		return false
	}
}

func isCashReason(reason string) bool {
	switch reason {
	case "cash_payment", "provider_unavailable", "internet_unavailable", "terminal_fallback":
		return true
	default:
		return false
	}
}

func normalizeCoreEventType(eventType string) string {
	switch strings.TrimSpace(eventType) {
	case "pc_state_changed":
		return "pc_status_changed"
	default:
		return strings.TrimSpace(eventType)
	}
}

func normalizeCoreStatus(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "FREE", "AVAILABLE":
		return "available"
	case "OCCUPIED", "BUSY":
		return "occupied"
	case "FROZEN":
		return "frozen"
	case "BLOCKED", "LOCKED":
		return "blocked"
	case "SLEEPING", "SLEEP":
		return "sleeping"
	case "REPAIR", "MAINTENANCE":
		return "maintenance"
	case "OFFLINE":
		return "offline"
	case "ATTENTION", "UNKNOWN":
		return "unknown"
	default:
		return strings.ToLower(strings.TrimSpace(status))
	}
}

func parseOptionalTime(value string) *time.Time {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return &parsed
	}
	if parsed, err := time.ParseInLocation("2006-01-02 15:04:05", value, time.FixedZone("UZT", 5*60*60)); err == nil {
		return &parsed
	}
	return nil
}

func formPayload(r *http.Request) map[string]any {
	result := make(map[string]any, len(r.Form))
	for key, values := range r.Form {
		if len(values) == 1 {
			result[key] = values[0]
		} else {
			result[key] = values
		}
	}
	return result
}

func isJSONRequest(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json")
}

func firstFormValue(r *http.Request, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(r.FormValue(key)); value != "" {
			return value
		}
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func expectedClickShopSplitAction(formAction string) string {
	switch formAction {
	case "0":
		return "1"
	case "1":
		return "2"
	default:
		return ""
	}
}

func jsonScalarString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	return trimmed
}

func decodeJSONParamStrings(raw json.RawMessage) map[string]string {
	result := map[string]string{}
	if len(raw) == 0 {
		return result
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var parsed map[string]any
	if err := decoder.Decode(&parsed); err != nil {
		return result
	}
	for key, value := range parsed {
		result[key] = jsonValueString(value)
	}
	return result
}

func orderedJSONParamValues(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return ""
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return ""
	}
	var builder strings.Builder
	for decoder.More() {
		if _, err := decoder.Token(); err != nil {
			return ""
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			return ""
		}
		builder.WriteString(jsonValueString(value))
	}
	return builder.String()
}

func jsonValueString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return fmt.Sprint(typed)
		}
		return string(raw)
	}
}

func verifyClickShopSplitSign(secretKey, clickPaydocID, attemptTransID, serviceID, paramValues, action, signTime, signString string) bool {
	if strings.TrimSpace(secretKey) == "" {
		return true
	}
	payload := clickPaydocID + attemptTransID + serviceID + secretKey + paramValues + action + signTime
	sum := md5.Sum([]byte(payload))
	return strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(signString))
}

func clickAmountToTiyin(value string) int64 {
	parsed, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(value), ",", "."), 64)
	if err != nil {
		return 0
	}
	return int64(math.Round(parsed * 100))
}

func randomNumericID() string {
	value := strconv.FormatInt(time.Now().UnixNano(), 10)
	if len(value) > 12 {
		value = value[len(value)-12:]
	}
	return value
}

func unixMilli(value any) int64 {
	switch typed := value.(type) {
	case time.Time:
		if typed.IsZero() {
			return 0
		}
		return typed.UnixMilli()
	case *time.Time:
		if typed == nil || typed.IsZero() {
			return 0
		}
		return typed.UnixMilli()
	default:
		return 0
	}
}

func paymeOrderRef(rpc paymeRPCRequest) string {
	var params paymeOrderParams
	if json.Unmarshal(rpc.Params, &params) == nil && params.Account != nil {
		orderID, _ := paymeAccountOrderID(params.Account)
		return orderID
	}
	return ""
}

func paymeAccountOrderID(account map[string]string) (string, string) {
	if account == nil {
		return "", "order_id"
	}
	for _, key := range []string{"order_id", "account"} {
		if value := strings.TrimSpace(account[key]); value != "" {
			return value, key
		}
	}
	for key, value := range account {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value), key
		}
	}
	return "", "order_id"
}

func paymeEventExternalID(rpc paymeRPCRequest, orderRef string) string {
	if orderRef != "" {
		return orderRef
	}
	var params paymeTransactionParams
	if json.Unmarshal(rpc.Params, &params) == nil {
		return params.ID
	}
	return ""
}

func paymeErr(code int, message string, data ...string) error {
	apiErr := paymeAPIError{Code: code, Message: message}
	if len(data) > 0 {
		apiErr.Data = strings.TrimSpace(data[0])
	}
	return apiErr
}

func paymeErrorCode(err error) int {
	var paymeErr paymeAPIError
	if errors.As(err, &paymeErr) {
		return paymeErr.Code
	}
	return -32400
}

func paymeErrorData(err error) string {
	var paymeErr paymeAPIError
	if errors.As(err, &paymeErr) {
		return paymeErr.Data
	}
	return ""
}

func paymeCredentialMatches(credentials paymeAuthCredentials, login, password string) bool {
	secret := strings.TrimSpace(credentials.SecretKey)
	if secret == "" || password != secret {
		return false
	}
	merchantID := strings.TrimSpace(credentials.MerchantID)
	return strings.EqualFold(login, "Paycom") || merchantID == "" || login == merchantID
}

func paymeState(status string) int {
	switch status {
	case "paid":
		return 2
	case "failed":
		return -1
	case "refunded":
		return -2
	default:
		return 1
	}
}

func paymeCancelReason(status string, providerPayload []byte) any {
	if status != "failed" && status != "refunded" {
		return nil
	}
	var payload struct {
		Params struct {
			Reason *int `json:"reason"`
		} `json:"params"`
	}
	if len(providerPayload) > 0 && json.Unmarshal(providerPayload, &payload) == nil && payload.Params.Reason != nil {
		return *payload.Params.Reason
	}
	return 5
}

func stringFromPayload(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	default:
		return fmt.Sprintf("%v", typed)
	}
}

func intFromPayload(payload map[string]any, key string) int {
	if payload == nil {
		return 0
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return 0
	}
	switch typed := value.(type) {
	case int:
		return typed
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return int(parsed)
	case string:
		parsed, _ := strconv.Atoi(typed)
		return parsed
	default:
		return 0
	}
}

func secondsToMinutesCeil(seconds int) int {
	if seconds <= 0 {
		return 0
	}
	return (seconds + 59) / 60
}

func voucherSeconds(seconds, minutes int) int {
	if seconds > 0 {
		return seconds
	}
	if minutes > 0 {
		return minutes * 60
	}
	return 0
}

func formatDurationForMessage(seconds int) string {
	if seconds <= 0 {
		return "0 сек"
	}
	hours := seconds / 3600
	minutes := (seconds % 3600) / 60
	rest := seconds % 60
	if hours > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, rest)
	}
	if minutes > 0 {
		return fmt.Sprintf("%02d:%02d", minutes, rest)
	}
	return fmt.Sprintf("%d сек", rest)
}

func (s *Server) expireElapsedGrants(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `
		WITH expired AS (
			UPDATE game_access_grants
			SET status = 'ended',
			    ended_at = COALESCE(grace_ends_at, planned_ends_at, accepted_at + make_interval(secs => duration_seconds), accepted_at + make_interval(mins => duration_minutes), now()),
			    end_reason = 'time_expired',
			    remaining_minutes = 0,
			    remaining_seconds = 0
			WHERE status = 'accepted'
			  AND (
				(grace_ends_at IS NOT NULL AND grace_ends_at <= now())
				OR (grace_ends_at IS NULL AND planned_ends_at IS NOT NULL AND planned_ends_at <= now())
				OR (grace_ends_at IS NULL AND planned_ends_at IS NULL AND accepted_at IS NOT NULL AND accepted_at + make_interval(secs => duration_seconds) <= now())
				OR (grace_ends_at IS NULL AND planned_ends_at IS NULL AND accepted_at IS NOT NULL AND duration_seconds <= 0 AND accepted_at + make_interval(mins => duration_minutes) <= now())
			  )
			RETURNING id, pc_ref_id
		), expired_extension_grants AS (
			UPDATE game_access_grants
			SET status = 'ended',
			    ended_at = now(),
			    end_reason = 'time_expired',
			    remaining_minutes = 0,
			    remaining_seconds = 0
			WHERE parent_grant_id IN (SELECT id FROM expired)
			  AND status IN ('pending', 'extended')
		), expired_qrs AS (
			UPDATE qr_codes
			SET status = 'inactive'
			WHERE type = 'session_extend'
			  AND status = 'active'
			  AND session_grant_id IN (SELECT id FROM expired)
		)
		UPDATE pc_refs p
		SET status_cache = 'available'
		WHERE p.status_cache IN ('occupied', 'frozen')
		  AND p.id IN (SELECT pc_ref_id FROM expired)
		  AND NOT EXISTS (
			SELECT 1
			FROM game_access_grants g
			WHERE g.pc_ref_id = p.id
			  AND g.status = 'accepted'
			  AND (
				(g.grace_ends_at IS NOT NULL AND g.grace_ends_at > now())
				OR (g.grace_ends_at IS NULL AND g.planned_ends_at IS NOT NULL AND g.planned_ends_at > now())
				OR (g.grace_ends_at IS NULL AND g.planned_ends_at IS NULL AND g.accepted_at IS NOT NULL AND g.duration_seconds > 0 AND g.accepted_at + make_interval(secs => g.duration_seconds) > now())
				OR (g.grace_ends_at IS NULL AND g.planned_ends_at IS NULL AND g.accepted_at IS NOT NULL AND g.duration_seconds <= 0 AND g.accepted_at + make_interval(mins => g.duration_minutes) > now())
				OR (g.planned_ends_at IS NULL AND g.accepted_at IS NULL)
			  )
		  )
	`)
	return err
}

func (s *Server) syncCorePCStatus(ctx context.Context, pcID, externalPCID, fallback string) string {
	// Agents connect to the primary edge Controller inside the club LAN. Cloud
	// has its own WS controller only for command routing and therefore has no
	// Agent client to ask for a live status. Asking it here reports every PC as
	// offline and overwrites the status that the edge snapshot just published.
	// Only the primary edge Controller may query Core directly; Cloud and the
	// Manager must use the synchronized cache.
	if !s.edgeNodeMode() || strings.EqualFold(s.cfg.CoreMode, "mock") || externalPCID == "" {
		return fallback
	}
	status, err := s.core.GetPCStatus(ctx, externalPCID)
	if err != nil || !isKnownPCStatus(status.Status) {
		return fallback
	}
	_, _ = s.db.Exec(ctx, `UPDATE pc_refs SET status_cache = $1 WHERE id = $2`, status.Status, pcID)
	return status.Status
}

func (s *Server) splitAmounts(amountTiyin int64) (platformAmount int64, clubAmount int64) {
	if amountTiyin <= 0 {
		return 0, 0
	}
	if !s.cfg.SplitPaymentsEnabled {
		return 0, amountTiyin
	}
	if s.cfg.PlatformFeeBPS <= 0 {
		return 0, amountTiyin
	}
	platformAmount = amountTiyin * int64(s.cfg.PlatformFeeBPS) / 10000
	if platformAmount < 0 {
		platformAmount = 0
	}
	if platformAmount > amountTiyin {
		platformAmount = amountTiyin
	}
	return platformAmount, amountTiyin - platformAmount
}

func (s *Server) effectivePlatformFeeBPS(feeBPS int) int {
	if feeBPS <= 0 {
		return s.cfg.PlatformFeeBPS
	}
	return feeBPS
}

func (s *Server) splitAmountsForClub(amountTiyin int64, feeBPS int) (platformAmount int64, clubAmount int64) {
	if amountTiyin <= 0 {
		return 0, 0
	}
	if !s.cfg.SplitPaymentsEnabled {
		return 0, amountTiyin
	}
	feeBPS = s.effectivePlatformFeeBPS(feeBPS)
	if feeBPS <= 0 {
		return 0, amountTiyin
	}
	platformAmount = amountTiyin * int64(feeBPS) / 10000
	if platformAmount < 0 {
		platformAmount = 0
	}
	if platformAmount > amountTiyin {
		platformAmount = amountTiyin
	}
	return platformAmount, amountTiyin - platformAmount
}

type splitSeed struct {
	ClickClubCntrgID        string
	ClickPlatformCntrgID    string
	PaymeClubReceiverID     string
	PaymePlatformReceiverID string
	PlatformAmountTiyin     int64
	ClubAmountTiyin         int64
}

func (s *Server) providerSplitPayload(provider string, seed splitSeed) []map[string]any {
	if !s.cfg.SplitPaymentsEnabled {
		return []map[string]any{}
	}
	switch provider {
	case payments.ProviderClick:
		return clickSplitItems(seed.ClickClubCntrgID, seed.ClickPlatformCntrgID, seed.ClubAmountTiyin, seed.PlatformAmountTiyin)
	case payments.ProviderPayme:
		return paymeReceivers(seed.PaymeClubReceiverID, seed.PaymePlatformReceiverID, seed.ClubAmountTiyin, seed.PlatformAmountTiyin)
	default:
		return []map[string]any{}
	}
}

func (s *Server) clickSplitForOrder(order providerOrder) []map[string]any {
	if !s.cfg.SplitPaymentsEnabled {
		return []map[string]any{}
	}
	return clickSplitItems(order.ClickClubCntrgID, order.ClickPlatformCntrgID, order.SplitClubAmountTiyin, order.SplitPlatformAmountTiyin)
}

func clickSplitItems(clubCntrgID, platformCntrgID string, clubAmountTiyin, platformAmountTiyin int64) []map[string]any {
	if (clubAmountTiyin > 0 && strings.TrimSpace(clubCntrgID) == "") ||
		(platformAmountTiyin > 0 && strings.TrimSpace(platformCntrgID) == "") {
		return []map[string]any{}
	}
	items := make([]map[string]any, 0, 2)
	if strings.TrimSpace(clubCntrgID) != "" && clubAmountTiyin > 0 {
		items = append(items, map[string]any{
			"cntrg_id": numericResponseValue(clubCntrgID),
			"amount":   payments.ClickAmountValue(clubAmountTiyin),
		})
	}
	if strings.TrimSpace(platformCntrgID) != "" && platformAmountTiyin > 0 {
		items = append(items, map[string]any{
			"cntrg_id": numericResponseValue(platformCntrgID),
			"amount":   payments.ClickAmountValue(platformAmountTiyin),
		})
	}
	return items
}

func (s *Server) paymeReceiversForOrder(order providerOrder) []map[string]any {
	if !s.cfg.SplitPaymentsEnabled {
		return []map[string]any{}
	}
	return paymeReceivers(order.PaymeClubReceiverID, order.PaymePlatformReceiverID, order.SplitClubAmountTiyin, order.SplitPlatformAmountTiyin)
}

func paymeReceivers(clubReceiverID, platformReceiverID string, clubAmountTiyin, platformAmountTiyin int64) []map[string]any {
	if (clubAmountTiyin > 0 && strings.TrimSpace(clubReceiverID) == "") ||
		(platformAmountTiyin > 0 && strings.TrimSpace(platformReceiverID) == "") {
		return []map[string]any{}
	}
	receivers := make([]map[string]any, 0, 2)
	if strings.TrimSpace(clubReceiverID) != "" && clubAmountTiyin > 0 {
		receivers = append(receivers, map[string]any{
			"id":     strings.TrimSpace(clubReceiverID),
			"amount": clubAmountTiyin,
		})
	}
	if strings.TrimSpace(platformReceiverID) != "" && platformAmountTiyin > 0 {
		receivers = append(receivers, map[string]any{
			"id":     strings.TrimSpace(platformReceiverID),
			"amount": platformAmountTiyin,
		})
	}
	return receivers
}

func (s *Server) orderFiscalPayload(seed checkoutSeed) map[string]any {
	if strings.TrimSpace(seed.OFDMXIK) == "" || strings.TrimSpace(seed.OFDPackageCode) == "" {
		return map[string]any{}
	}
	serviceName := defaultString(seed.OFDServiceName, "Компьютерное время")
	itemName := serviceName
	if seed.TariffName != "" && seed.TariffName != "Своя сумма" {
		itemName = itemName + " - " + seed.TariffName
	}
	payload := map[string]any{
		"seller": map[string]any{
			"tin":        seed.TIN,
			"legal_name": seed.LegalName,
		},
		"items": []map[string]any{
			{
				"name":         itemName,
				"mxik":         seed.OFDMXIK,
				"spic":         seed.OFDMXIK,
				"package_code": seed.OFDPackageCode,
				"unit_code":    seed.OFDUnitCode,
				"price_tiyin":  seed.AmountTiyin,
				"amount_tiyin": seed.AmountTiyin,
				"vat_percent":  seed.OFDVATPercent,
				"qty":          1,
			},
		},
	}
	return payload
}

func paymeDetailBase64(fiscalPayload []byte) string {
	payload := bytes.TrimSpace(fiscalPayload)
	if len(payload) == 0 || bytes.Equal(payload, []byte("{}")) {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil {
		return ""
	}
	rawItems, ok := raw["items"].([]any)
	if !ok || len(rawItems) == 0 {
		return ""
	}
	items := make([]map[string]any, 0, len(rawItems))
	for _, rawItem := range rawItems {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		title := fiscalString(item, "title", "name")
		code := fiscalString(item, "code", "mxik", "spic")
		packageCode := fiscalString(item, "package_code")
		price := fiscalInt64(item, "price", "price_tiyin", "amount_tiyin")
		if title == "" || code == "" || packageCode == "" || price <= 0 {
			continue
		}
		paymeItem := map[string]any{
			"title":        title,
			"price":        price,
			"count":        fiscalInt64Default(item, 1, "count", "qty"),
			"code":         code,
			"package_code": packageCode,
		}
		if units := fiscalInt64(item, "units", "unit_code"); units > 0 {
			paymeItem["units"] = units
		}
		if vatPercent, ok := fiscalOptionalInt64(item, "vat_percent"); ok {
			paymeItem["vat_percent"] = vatPercent
		}
		items = append(items, paymeItem)
	}
	if len(items) == 0 {
		return ""
	}
	detail := map[string]any{
		"receipt_type": 0,
		"items":        items,
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(encoded)
}

func fiscalString(item map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := item[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case string:
			if trimmed := strings.TrimSpace(typed); trimmed != "" {
				return trimmed
			}
		case json.Number:
			return typed.String()
		default:
			text := strings.TrimSpace(fmt.Sprint(typed))
			if text != "" && text != "<nil>" {
				return text
			}
		}
	}
	return ""
}

func fiscalInt64Default(item map[string]any, fallback int64, keys ...string) int64 {
	if value := fiscalInt64(item, keys...); value > 0 {
		return value
	}
	return fallback
}

func fiscalInt64(item map[string]any, keys ...string) int64 {
	value, _ := fiscalOptionalInt64(item, keys...)
	return value
}

func fiscalOptionalInt64(item map[string]any, keys ...string) (int64, bool) {
	for _, key := range keys {
		value, ok := item[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case int:
			return int64(typed), true
		case int64:
			return typed, true
		case float64:
			return int64(typed), true
		case json.Number:
			parsed, err := typed.Int64()
			if err == nil {
				return parsed, true
			}
			floatValue, err := strconv.ParseFloat(typed.String(), 64)
			if err == nil {
				return int64(floatValue), true
			}
		case string:
			parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
			if err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}
