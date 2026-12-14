package core

import (
	"context"
	"testing"
	"time"
)

func TestWSAgentUpdateOutcome(t *testing.T) {
	for _, state := range []string{"failed", "retry_exhausted", "retry_deferred", "scheduled", "current"} {
		t.Run(state, func(t *testing.T) {
			c := NewWSController("test", time.Second)
			cl := &wsClient{externalPCID: "pc", send: make(chan any, 1), done: make(chan struct{})}
			c.registerClient("pc", cl)
			done := make(chan error, 1)
			go func() {
				done <- c.UpdateAgent(context.Background(), "pc", AgentUpdateCommand{Version: "0.4.1026", DownloadURL: "https://example.test/a", ChecksumURL: "https://example.test/s"})
			}()
			cmd := (<-cl.send).(commandMessage)
			c.completeCommand(commandResult{CommandID: cmd.CommandID, Status: "ok", Payload: map[string]any{"status": state}})
			err := <-done
			wantErr := state == "failed" || state == "retry_exhausted" || state == "retry_deferred"
			if (err != nil) != wantErr {
				t.Fatalf("state=%s error=%v", state, err)
			}
		})
	}
}
func TestWSStatusCarriesInstalledUpdateEvidence(t *testing.T) {
	c := NewWSController("test", time.Second)
	cl := &wsClient{externalPCID: "pc", send: make(chan any, 1), done: make(chan struct{})}
	c.registerClient("pc", cl)
	go func() {
		cmd := (<-cl.send).(commandMessage)
		c.completeCommand(commandResult{CommandID: cmd.CommandID, Status: "ok", Payload: map[string]any{"pc_state": "FREE", "agent_critical": false, "agent_version": "0.4.1025", "update_version": "0.4.1026", "update_state": "failed", "update_error": "downloading_failed", "update_attempt": float64(2), "update_retry_after": "2026-10-24T12:00:00Z"}})
	}()
	s, err := c.GetPCStatus(context.Background(), "pc")
	if err != nil {
		t.Fatal(err)
	}
	if s.AgentVersion != "0.4.1025" || s.UpdateVersion != "0.4.1026" || s.UpdateState != "failed" || s.UpdateError != "downloading_failed" || s.UpdateAttempt != 2 || s.UpdateRetryAfter == "" {
		t.Fatalf("lost update evidence: %+v", s)
	}
}
