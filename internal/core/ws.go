package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type EventMessage struct {
	Type          string         `json:"type"`
	Name          string         `json:"name"`
	EventID       string         `json:"event_id"`
	TS            string         `json:"ts"`
	ClubID        string         `json:"club_id,omitempty"`
	ExternalPCID  string         `json:"external_pc_id,omitempty"`
	CoreSessionID string         `json:"core_session_id,omitempty"`
	GrantID       string         `json:"grant_id,omitempty"`
	Payload       map[string]any `json:"payload,omitempty"`
}

type EventHandler func(context.Context, EventMessage) error
type WakeHandler func(context.Context, string) error

type WSController struct {
	commandGate    func(context.Context, string, string) (func(), error)
	token          string
	timeout        time.Duration
	statusSequence atomic.Uint64

	// Agents publish an application heartbeat every 30 seconds.  A TCP
	// connection can remain open when a VM is paused or a machine loses power,
	// so connection-close alone is not sufficient presence information.
	heartbeatTimeout time.Duration

	upgrader websocket.Upgrader

	mu       sync.RWMutex
	clients  map[string]*wsClient
	pending  map[string]chan commandResult
	events   EventHandler
	wake     WakeHandler
	wakeWait time.Duration
}

// SetWakeHandler enables the real Controller flow for a sleeping PC: issue
// WOL locally, wait until the Agent reconnects, and only then send start_session.
func (c *WSController) SetWakeHandler(handler WakeHandler, wait time.Duration) {
	if wait <= 0 {
		wait = 60 * time.Second
	}
	c.mu.Lock()
	c.wake = handler
	c.wakeWait = wait
	c.mu.Unlock()
}

type wsClient struct {
	controller   *WSController
	conn         *websocket.Conn
	externalPCID string
	send         chan any
	done         chan struct{}
	lastSeenUnix atomic.Int64
}

type commandMessage struct {
	Type      string         `json:"type"`
	Name      string         `json:"name"`
	CommandID string         `json:"command_id"`
	TS        string         `json:"ts"`
	Payload   map[string]any `json:"payload"`
}

type commandResult struct {
	Type      string         `json:"type"`
	CommandID string         `json:"command_id"`
	Status    string         `json:"status"`
	ErrorCode string         `json:"error_code,omitempty"`
	Message   string         `json:"message,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
}

type wsInbound struct {
	Type      string         `json:"type"`
	Name      string         `json:"name"`
	CommandID string         `json:"command_id"`
	EventID   string         `json:"event_id"`
	TS        string         `json:"ts"`
	Status    string         `json:"status"`
	ErrorCode string         `json:"error_code"`
	Message   string         `json:"message"`
	Payload   map[string]any `json:"payload"`
}

func NewWSController(token string, timeout time.Duration) *WSController {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &WSController{
		token:            strings.TrimSpace(token),
		timeout:          timeout,
		heartbeatTimeout: 75 * time.Second,
		upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool { return true },
		},
		clients: make(map[string]*wsClient),
		pending: make(map[string]chan commandResult),
	}
}

func (c *WSController) SetCommandGate(gate func(context.Context, string, string) (func(), error)) {
	c.commandGate = gate
}

func (c *WSController) SetEventHandler(handler EventHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = handler
}

func (c *WSController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if c.token != "" && tokenFromRequest(r) != c.token {
		http.Error(w, "core token required", http.StatusUnauthorized)
		return
	}

	conn, err := c.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	client := &wsClient{
		controller:   c,
		conn:         conn,
		externalPCID: strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("external_pc_id"), r.URL.Query().Get("pc_id"))),
		send:         make(chan any, 16),
		done:         make(chan struct{}),
	}
	client.markSeen()
	if client.externalPCID != "" {
		c.registerClient(client.externalPCID, client)
	}

	go client.writeLoop()
	go client.watchdog()
	client.readLoop()
}

func (c *WSController) GetPCStatus(ctx context.Context, externalPCID string) (PCStatus, error) {
	// Guard and UI polls may start within the same millisecond. Each needs its
	// own pending reply; a timestamp alone can overwrite another poll's waiter.
	commandID := fmt.Sprintf("status_%s_%s_%d", safeCommandID(externalPCID), unixMillis(), c.statusSequence.Add(1))
	result, err := c.sendCommand(ctx, externalPCID, "get_status", commandID, map[string]any{
		"external_pc_id": externalPCID,
	})
	if err != nil {
		if errors.Is(err, ErrAgentOffline) {
			return PCStatus{ExternalPCID: externalPCID, Status: "offline", AgentOnline: false, ControllerOnline: true}, nil
		}
		return PCStatus{}, err
	}
	payload := result.Payload
	var critical *bool
	if v, ok := payload["agent_critical"].(bool); ok {
		critical = &v
	}
	status := normalizePCState(stringValue(payload, "pc_state", "status"))
	if status == "" {
		status = "unknown"
	}
	lastSeen := time.Now().UTC()
	return PCStatus{
		AgentCritical:    critical,
		AgentVersion:     stringValue(payload, "agent_version"),
		UpdateState:      stringValue(payload, "update_state"),
		UpdateVersion:    stringValue(payload, "update_version"),
		UpdateError:      stringValue(payload, "update_error"),
		UpdateAttempt:    intValue(payload, "update_attempt"),
		UpdateRetryAfter: stringValue(payload, "update_retry_after"),
		ExternalPCID:     firstNonEmpty(stringValue(payload, "external_pc_id"), externalPCID),
		Status:           status,
		CurrentSessionID: stringValue(payload, "core_session_id", "current_session_id"),
		CurrentGrantID:   stringValue(payload, "grant_id", "current_grant_id"),
		RemainingSeconds: intValue(payload, "remaining_seconds"),
		AgentOnline:      true,
		ControllerOnline: true,
		LastSeenAt:       &lastSeen,
	}, nil
}

func (c *WSController) StartSession(ctx context.Context, cmd StartSessionCommand) (StartSessionResult, error) {
	if strings.TrimSpace(cmd.PCExternalID) == "" {
		return StartSessionResult{}, fmt.Errorf("external_pc_id is required")
	}
	duration := cmd.DurationSeconds
	if duration <= 0 {
		duration = cmd.DurationMinutes * 60
	}
	now := time.Now().UTC()
	endsAt := now.Add(time.Duration(duration) * time.Second)
	payload := map[string]any{
		"external_pc_id":   cmd.PCExternalID,
		"grant_id":         cmd.GrantID,
		"payment_order_id": cmd.PaymentOrderID,
		"granted_seconds":  duration,
		"duration_seconds": duration,
		"duration_minutes": cmd.DurationMinutes,
		"grace_seconds":    cmd.GraceSeconds,
		"ends_at":          endsAt.Format(time.RFC3339),
		"start_at":         now.Format(time.RFC3339),
		"source":           cmd.Source,
		"invoice_id":       cmd.InvoiceID,
		"extend_url":       cmd.ExtendURL,
	}
	client, err := c.clientForStart(ctx, cmd.PCExternalID)
	if err != nil {
		return StartSessionResult{}, err
	}
	result, err := c.sendCommandToClient(ctx, client, "start_session", defaultString(cmd.RequestID, "start_"+cmd.GrantID), payload)
	if err != nil {
		return StartSessionResult{}, err
	}
	resultPayload := result.Payload
	startedAt := timeValue(resultPayload, "started_at", "start_at")
	if startedAt == nil {
		startedAt = &now
	}
	resultEndsAt := timeValue(resultPayload, "ends_at", "planned_ends_at")
	if resultEndsAt == nil {
		resultEndsAt = &endsAt
	}
	return StartSessionResult{
		Status:        "accepted",
		CoreSessionID: stringValue(resultPayload, "core_session_id", "session_id"),
		ExternalPCID:  firstNonEmpty(stringValue(resultPayload, "external_pc_id"), cmd.PCExternalID),
		GrantID:       firstNonEmpty(stringValue(resultPayload, "grant_id"), cmd.GrantID),
		StartedAt:     startedAt,
		EndsAt:        resultEndsAt,
	}, nil
}

func (c *WSController) ExtendSession(ctx context.Context, coreSessionID string, cmd ExtendSessionCommand) (ExtendSessionResult, error) {
	if coreSessionID == "" {
		return ExtendSessionResult{}, fmt.Errorf("core_session_id is required")
	}
	result, err := c.sendCommand(ctx, cmd.ExternalPCID, "extend_session", defaultString(cmd.RequestID, "extend_"+cmd.GrantID), map[string]any{
		"core_session_id":  coreSessionID,
		"external_pc_id":   cmd.ExternalPCID,
		"grant_id":         cmd.GrantID,
		"payment_order_id": cmd.PaymentOrderID,
		"added_seconds":    cmd.AddSeconds,
		"add_seconds":      cmd.AddSeconds,
		"source":           cmd.Source,
		"invoice_id":       cmd.InvoiceID,
	})
	if err != nil {
		return ExtendSessionResult{}, err
	}
	payload := result.Payload
	return ExtendSessionResult{
		Status:           "accepted",
		CoreSessionID:    firstNonEmpty(stringValue(payload, "core_session_id"), coreSessionID),
		GrantID:          firstNonEmpty(stringValue(payload, "grant_id"), cmd.GrantID),
		OldEndsAt:        timeValue(payload, "old_ends_at"),
		NewEndsAt:        timeValue(payload, "new_ends_at", "ends_at", "planned_ends_at"),
		RemainingSeconds: intValue(payload, "remaining_seconds"),
	}, nil
}

func (c *WSController) EndSession(ctx context.Context, coreSessionID string, cmd EndSessionCommand) (EndSessionResult, error) {
	if coreSessionID == "" {
		return EndSessionResult{}, fmt.Errorf("core_session_id is required")
	}
	commandPayload := map[string]any{
		"core_session_id": coreSessionID,
		"external_pc_id":  cmd.ExternalPCID,
		"reason":          cmd.Reason,
		"ended_by":        cmd.EndedBy,
	}
	result, err := c.sendCommandToSession(ctx, coreSessionID, "end_session", defaultString(cmd.RequestID, "end_"+coreSessionID), commandPayload)
	if err != nil {
		return EndSessionResult{}, err
	}
	payload := result.Payload
	return EndSessionResult{
		Status:           "ended",
		CoreSessionID:    firstNonEmpty(stringValue(payload, "core_session_id"), coreSessionID),
		ExternalPCID:     stringValue(payload, "external_pc_id"),
		StartedAt:        timeValue(payload, "started_at"),
		EndedAt:          timeValue(payload, "ended_at"),
		PlannedEndsAt:    timeValue(payload, "planned_ends_at", "ends_at"),
		RemainingSeconds: intValue(payload, "remaining_seconds"),
	}, nil
}

func (c *WSController) Lock(ctx context.Context, externalPCID, reason string) error {
	_, err := c.sendCommand(ctx, externalPCID, "lock", "lock_"+safeCommandID(externalPCID)+"_"+unixMillis(), map[string]any{
		"external_pc_id": externalPCID,
		"reason":         reason,
	})
	return err
}

func (c *WSController) Unlock(ctx context.Context, externalPCID, reason string) error {
	_, err := c.sendCommand(ctx, externalPCID, "unlock", "unlock_"+safeCommandID(externalPCID)+"_"+unixMillis(), map[string]any{
		"external_pc_id": externalPCID,
		"reason":         reason,
	})
	return err
}

func (c *WSController) Wake(ctx context.Context, externalPCID string) error {
	client, err := c.clientForStart(ctx, externalPCID)
	if err != nil {
		return err
	}
	_, err = c.sendCommandToClient(ctx, client, "wake", "wake_"+safeCommandID(externalPCID)+"_"+unixMillis(), map[string]any{
		"external_pc_id": externalPCID,
	})
	return err
}

func (c *WSController) Sleep(ctx context.Context, externalPCID string) error {
	_, err := c.sendCommand(ctx, externalPCID, "sleep", "sleep_"+safeCommandID(externalPCID)+"_"+unixMillis(), map[string]any{
		"external_pc_id": externalPCID,
	})
	return err
}

func (c *WSController) SetRepair(ctx context.Context, externalPCID string, on bool) error {
	_, err := c.sendCommand(ctx, externalPCID, "set_repair", "repair_"+safeCommandID(externalPCID)+"_"+unixMillis(), map[string]any{
		"external_pc_id": externalPCID,
		"on":             on,
	})
	return err
}

// UpdateAgent schedules an Agent-side update. The Agent immediately ACKs the
// scheduling decision and performs replacement in a detached helper so the
// WebSocket reply is not interrupted by its own process restart.
func (c *WSController) UpdateAgent(ctx context.Context, externalPCID string, cmd AgentUpdateCommand) error {
	if strings.TrimSpace(cmd.Version) == "" || strings.TrimSpace(cmd.DownloadURL) == "" || strings.TrimSpace(cmd.ChecksumURL) == "" {
		return fmt.Errorf("agent update artifact is incomplete")
	}
	result, err := c.sendCommand(ctx, externalPCID, "update_agent", "update_"+safeCommandID(externalPCID)+"_"+unixMillis(), map[string]any{
		"version":      cmd.Version,
		"download_url": cmd.DownloadURL,
		"checksum_url": cmd.ChecksumURL,
	})
	if err != nil {
		return err
	}
	switch stringValue(result.Payload, "status") {
	case "failed", "retry_exhausted", "retry_deferred":
		return fmt.Errorf("agent_update_%s", stringValue(result.Payload, "status"))
	}
	return nil
}

var ErrAgentOffline = errors.New("agent_offline")

func (c *WSController) clientForStart(ctx context.Context, externalPCID string) (*wsClient, error) {
	externalPCID = strings.TrimSpace(externalPCID)
	if externalPCID == "" {
		return nil, fmt.Errorf("external_pc_id is required")
	}
	if client := c.clientForPC(externalPCID); client != nil {
		return client, nil
	}
	c.mu.RLock()
	wake, wait := c.wake, c.wakeWait
	c.mu.RUnlock()
	if wake == nil {
		return nil, ErrAgentOffline
	}
	if err := wake(ctx, externalPCID); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "wol_failed") {
			return nil, err
		}
		return nil, fmt.Errorf("wol_failed: %w", err)
	}
	if wait <= 0 {
		wait = 60 * time.Second
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if client := c.clientForPC(externalPCID); client != nil {
			return client, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("wol_failed: agent did not reconnect within %s", wait)
		case <-ticker.C:
		}
	}
}

func (c *WSController) sendCommand(ctx context.Context, externalPCID, name, commandID string, payload map[string]any) (commandResult, error) {
	externalPCID = strings.TrimSpace(externalPCID)
	if externalPCID == "" {
		return commandResult{}, fmt.Errorf("external_pc_id is required")
	}
	client := c.clientForPC(externalPCID)
	if client == nil {
		return commandResult{}, ErrAgentOffline
	}
	return c.sendCommandToClient(ctx, client, name, commandID, payload)
}

func (c *WSController) sendCommandToSession(ctx context.Context, coreSessionID, name, commandID string, payload map[string]any) (commandResult, error) {
	if externalPCID := stringValue(payload, "external_pc_id"); externalPCID != "" {
		return c.sendCommand(ctx, externalPCID, name, commandID, payload)
	}
	c.mu.RLock()
	var chosen *wsClient
	for _, client := range c.clients {
		chosen = client
		break
	}
	c.mu.RUnlock()
	if chosen == nil {
		return commandResult{}, ErrAgentOffline
	}
	return c.sendCommandToClient(ctx, chosen, name, commandID, payload)
}

func (c *WSController) sendCommandToClient(ctx context.Context, client *wsClient, name, commandID string, payload map[string]any) (commandResult, error) {
	if c.commandGate != nil {
		finish, err := c.commandGate(ctx, client.externalPCID, name)
		if err != nil {
			return commandResult{}, err
		}
		defer finish()
	}
	if commandID == "" {
		commandID = name + "_" + unixMillis()
	}
	resultCh := make(chan commandResult, 1)
	c.mu.Lock()
	c.pending[commandID] = resultCh
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, commandID)
		c.mu.Unlock()
	}()

	msg := commandMessage{
		Type:      "command",
		Name:      name,
		CommandID: commandID,
		TS:        time.Now().UTC().Format(time.RFC3339),
		Payload:   payload,
	}
	select {
	case client.send <- msg:
	case <-ctx.Done():
		return commandResult{}, ctx.Err()
	case <-client.done:
		return commandResult{}, ErrAgentOffline
	}

	timeout := time.NewTimer(c.timeout)
	defer timeout.Stop()
	select {
	case result := <-resultCh:
		if !strings.EqualFold(result.Status, "ok") && !strings.EqualFold(result.Status, "accepted") {
			code := defaultString(result.ErrorCode, "internal_error")
			message := defaultString(result.Message, code)
			return result, fmt.Errorf("%s: %s", code, message)
		}
		return result, nil
	case <-timeout.C:
		return commandResult{}, fmt.Errorf("command_timeout: %s", commandID)
	case <-ctx.Done():
		return commandResult{}, ctx.Err()
	case <-client.done:
		return commandResult{}, ErrAgentOffline
	}
}

func (c *WSController) clientForPC(externalPCID string) *wsClient {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.clients[externalPCID]
}

func (c *WSController) HasConnectedAgent(externalPCID string) bool {
	client := c.clientForPC(externalPCID)
	if client == nil {
		return false
	}
	select {
	case <-client.done:
		return false
	default:
		return true
	}
}

func (c *WSController) registerClient(externalPCID string, client *wsClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if previous := c.clients[externalPCID]; previous != nil && previous != client {
		previous.close()
	}
	client.externalPCID = externalPCID
	c.clients[externalPCID] = client
}

func (c *WSController) unregisterClient(client *wsClient) {
	externalPCID := client.externalPCID
	if externalPCID == "" {
		return
	}

	c.mu.Lock()
	wasCurrentClient := c.clients[externalPCID] == client
	if wasCurrentClient {
		delete(c.clients, externalPCID)
	}
	c.mu.Unlock()
	if !wasCurrentClient {
		return
	}

	// A WebSocket close is authoritative presence information. Without this
	// event, a saved VM or powered-off PC stayed marked as available until some
	// unrelated state update reached the Controller.
	go c.handleEvent(EventMessage{
		Name:         "agent_offline",
		EventID:      "agent_offline_" + safeCommandID(externalPCID) + "_" + unixMillis(),
		TS:           time.Now().UTC().Format(time.RFC3339Nano),
		ExternalPCID: externalPCID,
		Payload:      map[string]any{"external_pc_id": externalPCID},
	})
}

func (client *wsClient) readLoop() {
	defer func() {
		client.controller.unregisterClient(client)
		client.close()
		_ = client.conn.Close()
	}()
	for {
		var msg wsInbound
		if err := client.conn.ReadJSON(&msg); err != nil {
			return
		}
		client.markSeen()
		if msg.Payload == nil {
			msg.Payload = map[string]any{}
		}
		externalPCID := firstNonEmpty(msg.ExternalPCID(), stringValue(msg.Payload, "external_pc_id"))
		if externalPCID != "" && client.externalPCID == "" {
			client.controller.registerClient(externalPCID, client)
		}
		switch msg.Type {
		case "command_result":
			client.controller.completeCommand(commandResult{
				Type:      msg.Type,
				CommandID: msg.CommandID,
				Status:    msg.Status,
				ErrorCode: msg.ErrorCode,
				Message:   msg.Message,
				Payload:   msg.Payload,
			})
		case "event":
			client.controller.handleEvent(EventMessage{
				Type:          msg.Type,
				Name:          msg.Name,
				EventID:       msg.EventID,
				TS:            msg.TS,
				ExternalPCID:  externalPCID,
				CoreSessionID: firstNonEmpty(stringValue(msg.Payload, "core_session_id"), stringValue(msg.Payload, "session_id")),
				GrantID:       stringValue(msg.Payload, "grant_id"),
				ClubID:        stringValue(msg.Payload, "club_id"),
				Payload:       msg.Payload,
			})
		}
	}
}

func (client *wsClient) markSeen() {
	client.lastSeenUnix.Store(time.Now().UnixNano())
}

func (client *wsClient) watchdog() {
	timeout := client.controller.heartbeatTimeout
	if timeout <= 0 {
		return
	}
	interval := timeout / 3
	if interval > 5*time.Second {
		interval = 5 * time.Second
	}
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-client.done:
			return
		case <-ticker.C:
			lastSeen := time.Unix(0, client.lastSeenUnix.Load())
			if time.Since(lastSeen) <= timeout {
				continue
			}
			// Closing the socket unblocks ReadJSON, which in turn unregisters the
			// Agent and emits agent_offline to the platform.
			client.close()
			_ = client.conn.Close()
			return
		}
	}
}

func (client *wsClient) writeLoop() {
	defer func() {
		client.close()
		_ = client.conn.Close()
	}()
	for {
		select {
		case msg := <-client.send:
			if err := client.conn.WriteJSON(msg); err != nil {
				return
			}
		case <-client.done:
			return
		}
	}
}

func (client *wsClient) close() {
	select {
	case <-client.done:
	default:
		close(client.done)
	}
}

func (c *WSController) completeCommand(result commandResult) {
	c.mu.RLock()
	ch := c.pending[result.CommandID]
	c.mu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- result:
	default:
	}
}

func (c *WSController) handleEvent(event EventMessage) {
	c.mu.RLock()
	handler := c.events
	c.mu.RUnlock()
	if handler == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = handler(ctx, event)
}

func (msg wsInbound) ExternalPCID() string {
	return firstNonEmpty(stringValue(msg.Payload, "external_pc_id"), stringValue(msg.Payload, "pc_external_id"))
}

func tokenFromRequest(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(value), "bearer ") {
		return strings.TrimSpace(value[7:])
	}
	if value := strings.TrimSpace(r.Header.Get("X-Agent-Token")); value != "" {
		return value
	}
	if value := strings.TrimSpace(r.URL.Query().Get("agent_token")); value != "" {
		return value
	}
	return strings.TrimSpace(r.URL.Query().Get("token"))
}

func normalizePCState(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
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
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func stringValue(payload map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case string:
			if strings.TrimSpace(typed) != "" {
				return strings.TrimSpace(typed)
			}
		case fmt.Stringer:
			if strings.TrimSpace(typed.String()) != "" {
				return strings.TrimSpace(typed.String())
			}
		}
	}
	return ""
}

func intValue(payload map[string]any, keys ...string) int {
	for _, key := range keys {
		value, ok := payload[key]
		if !ok || value == nil {
			continue
		}
		switch typed := value.(type) {
		case int:
			return typed
		case int64:
			return int(typed)
		case float64:
			return int(typed)
		case string:
			var result int
			if _, err := fmt.Sscanf(typed, "%d", &result); err == nil {
				return result
			}
		}
	}
	return 0
}

func timeValue(payload map[string]any, keys ...string) *time.Time {
	for _, key := range keys {
		value := stringValue(payload, key)
		if value == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			return &parsed
		}
	}
	return nil
}

func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func safeCommandID(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	replacer := strings.NewReplacer(" ", "_", "/", "_", "\\", "_", ":", "_")
	return replacer.Replace(value)
}

func unixMillis() string {
	return fmt.Sprintf("%d", time.Now().UTC().UnixMilli())
}
