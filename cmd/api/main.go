package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"clubpay/internal/authsecurity"
	"clubpay/internal/config"
	"clubpay/internal/core"
	"clubpay/internal/db"
	"clubpay/internal/envfile"
	"clubpay/internal/httpapi"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

var buildVersion = "dev"

func main() {
	configPath := flag.String("config", defaultControllerConfigPath(), "path to controller.env")
	install := flag.Bool("install", false, "install Controller Node as a Windows startup task")
	uninstall := flag.Bool("uninstall", false, "remove the Controller Node Windows startup task")
	setup := flag.Bool("setup", false, "enroll this Controller Node with a one-time activation code")
	reconfigure := flag.Bool("reconfigure", false, "replace this Controller Node's Cloud enrollment while preserving its local data")
	activationCode := flag.String("activation-code", "", "one-time Controller Node activation code")
	activationURL := flag.String("activation-url", "https://api-clubpay.justix.uz", "ClubPay cloud API URL")
	nodeName := flag.String("node-name", "", "human-friendly Controller Node name")
	flag.Parse()
	if (*install && *uninstall) || (*setup && (*install || *uninstall)) || (*reconfigure && !*setup) {
		log.Fatal("--setup, --install and --uninstall cannot be combined")
	}
	if *uninstall {
		if err := uninstallWindowsControllerTask(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *setup {
		if err := setupControllerNode(*configPath, *activationCode, *activationURL, *nodeName, *reconfigure); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := envfile.LoadIntoEnvironment(*configPath); err != nil {
		log.Fatalf("load controller config: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if migrated, err := migrateLegacyCanaryNodeEnrollment(*configPath, &cfg); err != nil {
		// Do not widen a rollout when the persisted configuration cannot be
		// repaired. The node remains safely held until its configuration is
		// available again.
		log.Printf("automatic update enrollment migration: %v", err)
	} else if migrated {
		log.Printf("update_event component=controller action=canary_enrolled node_id=%s club_id=%s", localUpdateNodeID(cfg), cfg.EdgeClubID)
	}
	if cfg.WebDir != "" {
		cfg.WebDir = resolvePathFromConfig(cfg.WebDir, *configPath)
	}
	if cfg.LocalDatabaseDataDir != "" {
		cfg.LocalDatabaseDataDir = resolvePathFromConfig(cfg.LocalDatabaseDataDir, *configPath)
	}
	if cfg.LocalDatabaseRuntimeDir != "" {
		cfg.LocalDatabaseRuntimeDir = resolvePathFromConfig(cfg.LocalDatabaseRuntimeDir, *configPath)
	}
	if *install {
		if err := validateControllerNodeConfig(cfg); err != nil {
			log.Fatal(err)
		}
		if err := installWindowsControllerTask(*configPath); err != nil {
			log.Fatal(err)
		}
		log.Printf("ClubPay Controller Node will start automatically with Windows")
		return
	}

	ctx := context.Background()
	var localDatabase localDatabaseProcess
	if strings.EqualFold(cfg.LocalDatabaseMode, "embedded") {
		localDatabase, err = startEmbeddedDatabase(cfg)
		if err != nil {
			log.Fatalf("start local database: %v", err)
		}
		defer func() {
			if localDatabase == nil {
				return
			}
			if err := localDatabase.Stop(); err != nil {
				log.Printf("stop local database: %v", err)
			}
		}()
	}
	pool, err := connectDatabaseWithRetry(ctx, cfg.DatabaseURL, 90*time.Second)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}
	defer pool.Close()

	if err := db.RunMigrations(ctx, pool, resolveMigrationsDir(*configPath)); err != nil {
		log.Fatalf("run migrations: %v", err)
	}
	rotated, revoked, err := authsecurity.HardenProductionDemoAccounts(ctx, pool, cfg.AppEnv, cfg.NodeMode, os.Getenv("SUPERADMIN_BOOTSTRAP_PASSWORD"))
	if err != nil {
		log.Fatalf("harden production demo accounts: %v", err)
	}
	if rotated > 0 || revoked > 0 {
		log.Printf("hardened %d production demo accounts and revoked %d sessions", rotated, revoked)
	}

	var coreAdapter core.Adapter = core.NewMockAdapter()
	var wsController *core.WSController
	var edgeWOLRelay *core.EdgeWOLRelay
	var wakeHandler core.WakeHandler
	if strings.EqualFold(cfg.CoreMode, "http") {
		coreAdapter = core.NewHTTPAdapter(cfg.CoreBaseURL, cfg.CoreToken, time.Duration(cfg.CoreTimeoutMS)*time.Millisecond)
	} else if strings.EqualFold(cfg.CoreMode, "ws") || strings.EqualFold(cfg.CoreMode, "websocket") {
		wsController = core.NewWSController(cfg.CoreToken, time.Duration(cfg.CoreTimeoutMS)*time.Millisecond)
		coreAdapter = wsController
	}
	if strings.EqualFold(cfg.NodeMode, "cloud") && strings.TrimSpace(cfg.EdgeWOLToken) != "" {
		edgeWOLRelay = core.NewEdgeWOLRelay(cfg.EdgeWOLToken, time.Duration(cfg.CoreTimeoutMS)*time.Millisecond)
	}
	if wsController != nil && cfg.WOLEnabled {
		if cfg.NodeMode == "edge" || cfg.NodeMode == "manager" {
			wakeHandler = func(ctx context.Context, externalPCID string) error {
				var macAddress string
				err := pool.QueryRow(ctx, `
					SELECT COALESCE(mac_address, '')
					FROM pc_refs
					WHERE external_pc_id = $1
					  AND status_cache <> 'deleted'
					  AND (NULLIF($2, '')::uuid IS NULL OR club_id = NULLIF($2, '')::uuid)
					ORDER BY created_at DESC
					LIMIT 1
				`, externalPCID, cfg.EdgeClubID).Scan(&macAddress)
				if err != nil {
					return fmt.Errorf("lookup PC MAC: %w", err)
				}
				if strings.TrimSpace(macAddress) == "" {
					return fmt.Errorf("PC %s has no MAC address configured", externalPCID)
				}
				return core.SendWakeOnLAN(ctx, macAddress, cfg.WOLBroadcastAddr)
			}
		} else if edgeWOLRelay != nil {
			wakeHandler = func(ctx context.Context, externalPCID string) error {
				var clubID, macAddress string
				err := pool.QueryRow(ctx, `
					SELECT club_id::text, COALESCE(mac_address, '')
					FROM pc_refs
					WHERE external_pc_id = $1 AND status_cache <> 'deleted'
					ORDER BY created_at DESC
					LIMIT 1
				`, externalPCID).Scan(&clubID, &macAddress)
				if err != nil {
					return fmt.Errorf("lookup PC MAC: %w", err)
				}
				if strings.TrimSpace(macAddress) == "" {
					return fmt.Errorf("PC %s has no MAC address configured", externalPCID)
				}
				return edgeWOLRelay.Wake(ctx, clubID, externalPCID, macAddress)
			}
		} else {
			log.Printf("Wake-on-LAN is enabled but EDGE_WOL_TOKEN is not configured; sleeping PCs cannot be awakened")
		}
	}
	if wsController != nil && wakeHandler != nil {
		wsController.SetWakeHandler(wakeHandler, time.Duration(cfg.WOLWaitSeconds)*time.Second)
	}
	server := httpapi.NewServer(cfg, pool, coreAdapter)
	if wakeHandler != nil {
		server.SetWakePCHandler(wakeHandler)
	}
	if edgeWOLRelay != nil {
		server.SetEdgeWOLRelay(edgeWOLRelay)
	}
	syncCtx, syncCancel := context.WithCancel(context.Background())
	defer syncCancel()
	go server.RunEdgeSync(syncCtx)
	go runAutomaticUpdateLoop(syncCtx, cfg, server, buildVersion)
	go server.RunTelegramPolling(syncCtx)

	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           server.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errs := make(chan error, 1)
	go func() {
		log.Printf("clubpay api listening on %s", cfg.HTTPAddr)
		errs <- httpServer.ListenAndServe()
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-stop:
		log.Printf("received signal %s, shutting down", sig)
	case err := <-errs:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
}

func defaultControllerConfigPath() string {
	executable, err := os.Executable()
	if err != nil {
		return "controller.env"
	}
	return filepath.Join(filepath.Dir(executable), "controller.env")
}

type controllerEnrollment struct {
	NodeMode        string `json:"node_mode"`
	ClubID          string `json:"club_id"`
	NodeID          string `json:"node_id"`
	SyncToken       string `json:"sync_token"`
	CloudBaseURL    string `json:"cloud_base_url"`
	FrontendBaseURL string `json:"frontend_base_url"`
	CoreToken       string `json:"core_token"`
}

func setupControllerNode(configPath, activationCode, activationURL, nodeName string, reconfigure bool) error {
	activationCode = strings.TrimSpace(activationCode)
	if activationCode == "" {
		return errors.New("activation code is required: generate it in ClubPay web admin, then run setup again")
	}
	absoluteConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return fmt.Errorf("resolve controller config: %w", err)
	}
	existing := map[string]string{}
	if _, err := os.Stat(absoluteConfigPath); err == nil {
		if !reconfigure {
			return fmt.Errorf("%s already exists; this Controller is already configured (use --setup --reconfigure only to replace its Cloud enrollment)", absoluteConfigPath)
		}
		existing, err = envfile.Read(absoluteConfigPath)
		if err != nil {
			return fmt.Errorf("read existing controller config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect controller config: %w", err)
	}
	packageDir := filepath.Dir(absoluteConfigPath)
	if info, err := os.Stat(filepath.Join(packageDir, "migrations")); err != nil || !info.IsDir() {
		return errors.New("the Controller package is incomplete: migrations folder is missing")
	}
	if info, err := os.Stat(filepath.Join(packageDir, "web", "index.html")); err != nil || info.IsDir() {
		return errors.New("the Controller package is incomplete: web/index.html is missing")
	}
	hostname, _ := os.Hostname()
	nodeID := localControllerNodeID(hostname)
	if nodeID == "" {
		nodeID = "club-controller-" + randomLocalHex(3)
	}
	if strings.TrimSpace(nodeName) == "" {
		nodeName = hostname
	}
	cloudBaseURL := strings.TrimRight(strings.TrimSpace(activationURL), "/")
	if cloudBaseURL == "" {
		return errors.New("activation URL is required")
	}
	payload, _ := json.Marshal(map[string]string{
		"code":      activationCode,
		"node_id":   nodeID,
		"node_name": strings.TrimSpace(nodeName),
	})
	request, err := http.NewRequest(http.MethodPost, cloudBaseURL+"/api/controller/activate", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create activation request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 20 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("contact ClubPay cloud: %w", err)
	}
	defer response.Body.Close()
	var enrollment controllerEnrollment
	if err := json.NewDecoder(response.Body).Decode(&enrollment); err != nil {
		return fmt.Errorf("read activation response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("activation failed: %s", response.Status)
	}
	if enrollment.ClubID == "" || enrollment.SyncToken == "" || enrollment.CoreToken == "" || enrollment.NodeMode == "" {
		return errors.New("activation response is incomplete; contact ClubPay support")
	}
	if enrollment.CloudBaseURL != "" {
		cloudBaseURL = strings.TrimRight(enrollment.CloudBaseURL, "/")
	}
	publicBaseURL := detectLocalBaseURL(8080)
	frontendBaseURL := strings.TrimRight(strings.TrimSpace(enrollment.FrontendBaseURL), "/")
	if frontendBaseURL == "" {
		return errors.New("activation response is missing frontend_base_url")
	}
	if len(existing) == 0 {
		existing = map[string]string{
			"APP_ENV": "production", "HTTP_ADDR": ":8080", "WEB_DIR": "web", "MIGRATIONS_DIR": "migrations",
			"LOCAL_DATABASE_MODE": "embedded", "LOCAL_DATABASE_DATA_DIR": "data/postgres", "LOCAL_DATABASE_RUNTIME_DIR": "runtime/postgres",
			"DATABASE_URL": "postgres://clubpay:" + randomLocalHex(24) + "@127.0.0.1:5432/clubpay?sslmode=disable",
			"CORE_MODE":    "ws", "CORE_TIMEOUT_MS": "10000", "WOL_ENABLED": "true", "WOL_BROADCAST_ADDR": "255.255.255.255:9", "WOL_WAIT_SECONDS": "60",
			"DEFAULT_PAYMENT_PROVIDER": "click", "MOCK_PAYMENTS_ENABLED": "false", "TELEGRAM_MINI_APP_ENABLED": "false", "TELEGRAM_POLLING_ENABLED": "false",
			"MANAGER_ONLINE_PAYMENTS_ENABLED": "false", "AUTO_UPDATE_ENABLED": "true", "AUTO_UPDATE_CHECK_SECONDS": "300", "AUTO_UPDATE_RING": "canary",
			"AUTO_UPDATE_CANARY_PC_IDS": "", "AUTO_UPDATE_CANARY_NODE_IDS": "", "AUTO_UPDATE_PILOT_CLUB_IDS": "", "AUTO_UPDATE_SELECTED_CLUB_IDS": "",
			"EDGE_SYNC_INTERVAL_SECONDS": "2", "VOUCHER_MIN_MINUTES": "5", "VOUCHER_TTL_DAYS": "30", "SESSION_GRACE_SECONDS": "180",
		}
	}
	existing["NODE_MODE"] = enrollment.NodeMode
	existing["PUBLIC_BASE_URL"] = publicBaseURL
	existing["FRONTEND_BASE_URL"] = frontendBaseURL
	existing["CLOUD_BASE_URL"] = cloudBaseURL
	existing["EDGE_SYNC_TOKEN"] = enrollment.SyncToken
	existing["EDGE_NODE_ID"] = enrollment.NodeID
	existing["EDGE_CLUB_ID"] = enrollment.ClubID
	existing["CORE_TOKEN"] = enrollment.CoreToken
	// A freshly enrolled node is the explicit first member of its own canary
	// ring. Leaving this list empty made a healthy new Manager permanently
	// refuse its automatic updates until someone edited controller.env by hand.
	if strings.TrimSpace(existing["AUTO_UPDATE_CANARY_NODE_IDS"]) == "" {
		existing["AUTO_UPDATE_CANARY_NODE_IDS"] = enrollment.NodeID
	}
	keys := make([]string, 0, len(existing))
	for key := range existing {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := []string{"# Generated by ClubPay Controller setup. Keep this file private."}
	for _, key := range keys {
		lines = append(lines, key+"="+existing[key])
	}
	configContents := strings.Join(append(lines, ""), "\n")
	pendingConfigPath := absoluteConfigPath + ".pending"
	if err := os.WriteFile(pendingConfigPath, []byte(configContents), 0o600); err != nil {
		return fmt.Errorf("save pending controller config: %w", err)
	}
	setupFinished := false
	defer func() {
		if !setupFinished {
			_ = os.Remove(pendingConfigPath)
		}
	}()
	if err := envfile.LoadIntoEnvironment(pendingConfigPath); err != nil {
		return fmt.Errorf("load generated config: %w", err)
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("read generated config: %w", err)
	}
	cfg.WebDir = resolvePathFromConfig(cfg.WebDir, pendingConfigPath)
	cfg.LocalDatabaseDataDir = resolvePathFromConfig(cfg.LocalDatabaseDataDir, pendingConfigPath)
	cfg.LocalDatabaseRuntimeDir = resolvePathFromConfig(cfg.LocalDatabaseRuntimeDir, pendingConfigPath)
	localDatabase, err := startEmbeddedDatabase(cfg)
	if err != nil {
		return fmt.Errorf("prepare bundled local database: %w", err)
	}
	if localDatabase != nil {
		if err := localDatabase.Stop(); err != nil {
			return fmt.Errorf("finish local database setup: %w", err)
		}
	}
	if err := os.Rename(pendingConfigPath, absoluteConfigPath); err != nil {
		return fmt.Errorf("activate controller config: %w", err)
	}
	setupFinished = true
	if runtime.GOOS == "windows" {
		if reconfigure {
			_, _ = exec.Command("schtasks.exe", "/End", "/TN", "ClubPay Controller Node").CombinedOutput()
		}
		if err := installWindowsControllerTask(absoluteConfigPath); err != nil {
			return err
		}
		result, err := exec.Command("schtasks.exe", "/Run", "/TN", "ClubPay Controller Node").CombinedOutput()
		if err != nil {
			return fmt.Errorf("start Windows Controller service: %w: %s", err, strings.TrimSpace(string(result)))
		}
	} else if runtime.GOOS == "linux" {
		if err := installLinuxControllerService(absoluteConfigPath); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("automatic service installation is not supported on %s", runtime.GOOS)
	}
	log.Printf("Controller Node is ready. Open %s/api/node/status", publicBaseURL)
	return nil
}

func startEmbeddedDatabase(cfg config.Config) (localDatabaseProcess, error) {
	parsed, err := url.Parse(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	password, hasPassword := parsed.User.Password()
	if parsed.User == nil || !hasPassword || parsed.User.Username() == "" || parsed.Hostname() == "" {
		return nil, errors.New("embedded database requires a PostgreSQL URL with user, password and host")
	}
	port := 5432
	if rawPort := parsed.Port(); rawPort != "" {
		port, err = strconv.Atoi(rawPort)
		if err != nil {
			return nil, fmt.Errorf("parse database port: %w", err)
		}
	}
	databaseName := strings.TrimPrefix(parsed.Path, "/")
	if databaseName == "" {
		return nil, errors.New("embedded database requires a database name")
	}
	if localDatabasePortOpen(parsed.Hostname(), port) {
		log.Printf("local PostgreSQL is already listening on %s:%d; reusing it", parsed.Hostname(), port)
		return nil, nil
	}
	controlPath, installed, err := installedPostgresRuntime(cfg)
	if err != nil {
		return nil, err
	}
	if installed {
		log.Printf("starting installed PostgreSQL runtime without extracting binaries")
		process, startErr := startInstalledPostgres(controlPath, cfg.LocalDatabaseDataDir, port)
		if startErr != nil && localDatabasePortOpen(parsed.Hostname(), port) {
			log.Printf("local PostgreSQL became available during startup; reusing it")
			return nil, nil
		}
		return process, startErr
	}
	if err := os.MkdirAll(cfg.LocalDatabaseDataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create local database data folder: %w", err)
	}
	if err := os.MkdirAll(cfg.LocalDatabaseRuntimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("create local database runtime folder: %w", err)
	}
	postgres := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		// PostgreSQL 18's Windows archive crashes during initdb on some Windows
		// Server/VM images (0xC0000005). Pin the locally embedded runtime to the
		// broadly compatible 16.x line instead of following the library default.
		Version(embeddedpostgres.V16).
		Username(parsed.User.Username()).
		Password(password).
		Database(databaseName).
		Port(uint32(port)).
		DataPath(cfg.LocalDatabaseDataDir).
		RuntimePath(cfg.LocalDatabaseRuntimeDir).
		CachePath(filepath.Join(filepath.Dir(cfg.LocalDatabaseRuntimeDir), "postgres-cache")).
		StartTimeout(90 * time.Second))
	if err := postgres.Start(); err != nil {
		// On Windows the PostgreSQL child process can outlive the Controller
		// process during an in-place upgrade. It already owns the same local data
		// directory and is safe to reuse; the normal database connection below
		// still validates the configured credentials before the API starts.
		if localDatabasePortOpen(parsed.Hostname(), port) {
			log.Printf("local PostgreSQL is already listening on %s:%d; reusing it", parsed.Hostname(), port)
			return nil, nil
		}
		return nil, err
	}
	return postgres, nil
}

func localDatabasePortOpen(host string, port int) bool {
	connection, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}

func installLinuxControllerService(configPath string) error {
	if runtime.GOOS != "linux" {
		return errors.New("Linux service setup is available only on Linux")
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	unit := fmt.Sprintf("[Unit]\nDescription=ClubPay Controller Node\nAfter=network-online.target\nWants=network-online.target\n\n[Service]\nType=simple\nExecStart=%q --config %q\nRestart=always\nRestartSec=5\n\n[Install]\nWantedBy=multi-user.target\n", executable, configPath)
	if err := os.WriteFile("/etc/systemd/system/clubpay-controller.service", []byte(unit), 0o644); err != nil {
		return fmt.Errorf("create systemd service (run setup with sudo): %w", err)
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "--now", "clubpay-controller.service"}} {
		result, err := exec.Command("systemctl", args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(result)))
		}
	}
	return nil
}

func detectLocalBaseURL(port int) string {
	interfaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range interfaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addresses, _ := iface.Addrs()
			for _, address := range addresses {
				ip, _, parseErr := net.ParseCIDR(address.String())
				if parseErr == nil && ip.To4() != nil && !ip.IsLoopback() {
					return fmt.Sprintf("http://%s:%d", ip.String(), port)
				}
			}
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func sanitizeLocalNodeID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var out strings.Builder
	previousDash := false
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') {
			out.WriteRune(char)
			previousDash = false
		} else if !previousDash && out.Len() > 0 {
			out.WriteByte('-')
			previousDash = true
		}
	}
	return strings.Trim(out.String(), "-")
}

// localControllerNodeID remains stable across reinstalls on one machine while
// differentiating Windows VMs cloned from the same image. A hostname alone is
// not sufficient: cloned VMs frequently retain it, causing one Controller's
// enrollment to overwrite another Controller's cloud sync token.
func localControllerNodeID(hostname string) string {
	base := sanitizeLocalNodeID(hostname)
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 || len(iface.HardwareAddr) == 0 {
			continue
		}
		suffix := strings.ReplaceAll(iface.HardwareAddr.String(), ":", "")
		if base == "" {
			return "club-controller-" + suffix
		}
		return base + "-" + suffix
	}
	return base
}

func randomLocalHex(bytesLen int) string {
	bytes := make([]byte, bytesLen)
	if _, err := rand.Read(bytes); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(bytes)
}

func resolveMigrationsDir(configPath string) string {
	if configured := strings.TrimSpace(os.Getenv("MIGRATIONS_DIR")); configured != "" {
		return resolvePathFromConfig(configured, configPath)
	}
	if executable, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(executable), "migrations")
		if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
			return candidate
		}
	}
	return "migrations"
}

func resolvePathFromConfig(value, configPath string) string {
	if filepath.IsAbs(value) {
		return value
	}
	if absoluteConfigPath, err := filepath.Abs(configPath); err == nil {
		return filepath.Join(filepath.Dir(absoluteConfigPath), value)
	}
	return value
}

func validateControllerNodeConfig(cfg config.Config) error {
	if !strings.EqualFold(cfg.NodeMode, "edge") && !strings.EqualFold(cfg.NodeMode, "manager") {
		return errors.New("NODE_MODE must be edge or manager for a local Controller Node")
	}
	if strings.TrimSpace(cfg.EdgeClubID) == "" {
		return errors.New("EDGE_CLUB_ID (or MANAGER_CLUB_ID) is required")
	}
	if strings.TrimSpace(cfg.CloudBaseURL) == "" {
		return errors.New("CLOUD_BASE_URL is required for initial synchronization")
	}
	if strings.TrimSpace(cfg.EdgeSyncToken) == "" {
		return errors.New("EDGE_SYNC_TOKEN is required for initial synchronization")
	}
	if strings.TrimSpace(cfg.WebDir) == "" {
		return errors.New("WEB_DIR is required; it must point to the packaged PWA folder")
	}
	return nil
}

func installWindowsControllerTask(configPath string) error {
	if runtime.GOOS != "windows" {
		return errors.New("--install is available only on Windows; use systemd on Linux")
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate executable: %w", err)
	}
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		return fmt.Errorf("resolve config path: %w", err)
	}
	command := fmt.Sprintf("\"%s\" --config \"%s\"", executable, configPath)
	result, err := exec.Command("schtasks.exe", "/Create", "/TN", "ClubPay Controller Node", "/SC", "ONSTART", "/RU", "SYSTEM", "/RL", "HIGHEST", "/TR", command, "/F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("create Windows startup task: %w: %s", err, strings.TrimSpace(string(result)))
	}
	// ONSTART covers reboot, but a process can also die while Windows stays up
	// (for example during a failed in-place update). Re-running an already
	// running scheduled task is harmless; when it is stopped, this brings the
	// node back within one minute without requiring somebody to open an RDP
	// session. The Controller itself keeps command delivery idempotent.
	watchdogCommand := `cmd.exe /c schtasks.exe /Run /TN "ClubPay Controller Node" >nul 2>&1`
	result, err = exec.Command("schtasks.exe", "/Create", "/TN", "ClubPay Controller Watchdog", "/SC", "MINUTE", "/MO", "1", "/RU", "SYSTEM", "/RL", "HIGHEST", "/TR", watchdogCommand, "/F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("create Windows Controller watchdog: %w: %s", err, strings.TrimSpace(string(result)))
	}
	return nil
}

func uninstallWindowsControllerTask() error {
	if runtime.GOOS != "windows" {
		return errors.New("--uninstall is available only on Windows")
	}
	result, err := exec.Command("schtasks.exe", "/Delete", "/TN", "ClubPay Controller Node", "/F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("remove Windows startup task: %w: %s", err, strings.TrimSpace(string(result)))
	}
	result, err = exec.Command("schtasks.exe", "/Delete", "/TN", "ClubPay Controller Watchdog", "/F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("remove Windows Controller watchdog: %w: %s", err, strings.TrimSpace(string(result)))
	}
	return nil
}

func connectDatabaseWithRetry(ctx context.Context, databaseURL string, timeout time.Duration) (*pgxpool.Pool, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		pool, err := db.Connect(ctx, databaseURL)
		if err == nil {
			return pool, nil
		}
		lastErr = err
		log.Printf("waiting for local PostgreSQL: %v", err)
		time.Sleep(2 * time.Second)
	}
	return nil, fmt.Errorf("connect database after %s: %w", timeout, lastErr)
}
