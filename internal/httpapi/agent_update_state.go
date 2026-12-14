package httpapi

import (
	"clubpay/internal/core"
	"strconv"
	"strings"
	"time"
)

func agentUpdateAction(s core.PCStatus, target string, now time.Time) string {
	if !s.AgentOnline {
		return "offline"
	}
	if s.AgentCritical == nil {
		return "legacy_status_unverified"
	}
	if *s.AgentCritical {
		return "in_progress_or_blocked"
	}
	if s.CurrentSessionID != "" || s.CurrentGrantID != "" || s.RemainingSeconds > 0 {
		return "session_active"
	}
	if s.Status != "available" && s.Status != "blocked" && s.Status != "frozen" {
		return "not_idle"
	}
	if cmp, ok := compareAgentVersion(s.AgentVersion, target); ok && cmp >= 0 {
		if cmp == 0 {
			return "installed_confirmed"
		}
		return "newer_installed"
	}
	if s.UpdateState == "blocked" {
		return "update_blocked"
	}
	if s.UpdateState == "scheduled" || s.UpdateState == "downloading" || s.UpdateState == "verifying" || s.UpdateState == "installing" {
		return "in_progress_or_blocked"
	}
	if strings.TrimPrefix(s.UpdateVersion, "v") == strings.TrimPrefix(target, "v") {
		if s.UpdateAttempt >= 3 {
			return "retry_exhausted"
		}
		if s.UpdateRetryAfter != "" {
			retry, err := time.Parse(time.RFC3339Nano, s.UpdateRetryAfter)
			if err != nil {
				return "invalid_retry_receipt"
			}
			if now.Before(retry) {
				return "retry_wait"
			}
		}
	}
	return "schedule"
}
func compareAgentVersion(a, b string) (int, bool) {
	parse := func(s string) ([4]int, bool) {
		var v [4]int
		fields := strings.Split(strings.TrimLeft(strings.TrimSpace(s), "vV"), ".")
		if len(fields) < 2 || len(fields) > 4 {
			return v, false
		}
		for i, f := range fields {
			n, err := strconv.Atoi(f)
			if err != nil || n < 0 {
				return v, false
			}
			v[i] = n
		}
		return v, true
	}
	x, ok := parse(a)
	if !ok {
		return 0, false
	}
	y, ok := parse(b)
	if !ok {
		return 0, false
	}
	for i := range x {
		if x[i] < y[i] {
			return -1, true
		}
		if x[i] > y[i] {
			return 1, true
		}
	}
	return 0, true
}
