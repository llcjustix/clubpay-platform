package httpapi

import (
	"clubpay/internal/core"
	"testing"
	"time"
)

func TestAgentUpdateConfirmationAndRetry(t *testing.T) {
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	idle := func() core.PCStatus {
		f := false
		return core.PCStatus{AgentOnline: true, AgentCritical: &f, Status: "blocked", AgentVersion: "0.4.1025"}
	}
	tests := []struct {
		name, want string
		change     func(*core.PCStatus)
	}{
		{"ACK is not installed", "schedule", func(s *core.PCStatus) { s.UpdateState = "failed"; s.UpdateVersion = "0.4.1026"; s.UpdateAttempt = 1 }},
		{"real version confirms", "installed_confirmed", func(s *core.PCStatus) { s.AgentVersion = "0.4.1026" }},
		{"never downgrade", "newer_installed", func(s *core.PCStatus) { s.AgentVersion = "0.4.1027" }},
		{"pending helper blocks", "in_progress_or_blocked", func(s *core.PCStatus) { v := true; s.AgentCritical = &v }},
		{"legacy unknown stays safe", "legacy_status_unverified", func(s *core.PCStatus) { s.AgentCritical = nil }},
		{"retry backoff", "retry_wait", func(s *core.PCStatus) {
			s.UpdateVersion = "0.4.1026"
			s.UpdateRetryAfter = now.Add(time.Minute).Format(time.RFC3339)
		}},
		{"retry bounded", "retry_exhausted", func(s *core.PCStatus) { s.UpdateVersion = "0.4.1026"; s.UpdateAttempt = 3 }},
		{"active paused session blocks", "session_active", func(s *core.PCStatus) { s.CurrentSessionID = "paused" }},
		{"offline cannot confirm", "offline", func(s *core.PCStatus) { s.AgentOnline = false; s.AgentVersion = "0.4.1026" }},
		{"bad retry receipt blocks", "invalid_retry_receipt", func(s *core.PCStatus) { s.UpdateVersion = "0.4.1026"; s.UpdateRetryAfter = "bad" }},
		{"unknown install blocks", "update_blocked", func(s *core.PCStatus) { s.UpdateState = "blocked" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := idle()
			tt.change(&s)
			if got := agentUpdateAction(s, "0.4.1026", now); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestCanaryRevisionDoesNotBlockNextStableAgent(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        int
	}{
		{"0.4.76.1024", "v0.4.76", 1}, {"0.4.76.1024", "v0.4.77", -1}, {"0.4.76.0", "v0.4.76", 0},
	} {
		got, ok := compareAgentVersion(tc.left, tc.right)
		if !ok || got != tc.want {
			t.Fatalf("%s vs %s: %d %v", tc.left, tc.right, got, ok)
		}
	}
}
