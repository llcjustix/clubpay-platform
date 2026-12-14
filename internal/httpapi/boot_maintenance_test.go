package httpapi

import (
	"clubpay/internal/config"
	"clubpay/internal/core"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMaintenanceRejectsBeforeDatabase(t *testing.T) {
	s := &Server{cfg: config.Config{BootGuardToken: "dedicated", BootGuardClubID: "club"}}
	for _, tc := range []struct {
		token, body string
		code        int
	}{
		{"wrong", `{}`, 401},
		{"dedicated", `{"club_id":"other","external_pc_id":"pc","action":"shutdown"}`, 403},
		{"dedicated", `{"club_id":"club","external_pc_id":"pc","action":"shell"}`, 400},
		{"dedicated", `{"club_id":"club","external_pc_id":"pc","action":"update_agent","version":"test","download_url":"http://evil"}`, 400},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		s.handleBootMaintenance(w, r)
		if w.Code != tc.code {
			t.Fatalf("got %d want %d", w.Code, tc.code)
		}
	}
}
func TestMaintenanceIdleRequiresExplicitEvidence(t *testing.T) {
	no, yes := false, true
	good := core.PCStatus{AgentOnline: true, AgentCritical: &no, Status: "blocked"}
	if !maintenanceIdle(good) {
		t.Fatal("idle rejected")
	}
	cases := []core.PCStatus{good, good, good, good, good, good}
	cases[0].AgentOnline = false
	cases[1].AgentCritical = nil
	cases[2].AgentCritical = &yes
	cases[3].CurrentSessionID = "session"
	cases[4].CurrentGrantID = "grant"
	cases[5].RemainingSeconds = 1
	for _, s := range cases {
		if maintenanceIdle(s) {
			t.Fatal("unsafe state accepted", s)
		}
	}
}
