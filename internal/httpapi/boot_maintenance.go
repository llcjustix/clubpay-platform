package httpapi

import (
	"clubpay/internal/core"
	"net/http"
	"net/url"
	"strings"
)

// Only explicitly enrolled CPB stations can receive maintenance commands.
// The dedicated CPB credential never grants access to payments or arbitrary execution.
func (s *Server) handleBootMaintenance(w http.ResponseWriter, r *http.Request) {
	if !s.bootAuth(w, r) {
		return
	}
	var q struct {
		ClubID       string `json:"club_id"`
		ExternalPCID string `json:"external_pc_id"`
		Action       string `json:"action"`
		Version      string `json:"version"`
		DownloadURL  string `json:"download_url"`
		ChecksumURL  string `json:"checksum_url"`
	}
	if !mobileDecode(w, r, &q) {
		return
	}
	if q.ClubID != s.cfg.BootGuardClubID || q.ExternalPCID == "" {
		writeError(w, 403, "station_scope")
		return
	}
	if q.Action != "shutdown" && q.Action != "get_boot_diagnostics" && q.Action != "update_agent" && q.Action != "get_update_status" {
		writeError(w, 400, "unsupported_action")
		return
	}
	if q.Action == "update_agent" && (q.Version == "" || !validMaintenanceArtifact(q.DownloadURL) || !validMaintenanceArtifact(q.ChecksumURL)) {
		writeError(w, 400, "invalid_artifact")
		return
	}
	var busy bool
	err := s.db.QueryRow(r.Context(), `SELECT
 EXISTS(SELECT 1 FROM game_access_grants WHERE pc_ref_id=p.id AND status IN ('pending','accepted')) OR
 EXISTS(SELECT 1 FROM mobile_reservations WHERE pc_ref_id=p.id AND status IN ('confirmed','checked_in','started') AND starts_at+make_interval(mins=>duration_minutes+15)>now() AND starts_at<now()+interval '30 minutes') OR
 EXISTS(SELECT 1 FROM boot_guard_leases WHERE pc_ref_id=p.id AND held)
 FROM boot_guard_stations b JOIN pc_refs p ON p.id=b.pc_ref_id WHERE p.club_id=$1 AND p.external_pc_id=$2 AND p.status_cache<>'deleted'`, q.ClubID, q.ExternalPCID).Scan(&busy)
	if err != nil {
		writeError(w, 503, "station_guard_unavailable")
		return
	}
	status, err := s.core.GetPCStatus(r.Context(), q.ExternalPCID)
	if err != nil || !status.AgentOnline {
		writeError(w, 503, "agent_unavailable")
		return
	}
	if q.Action == "get_update_status" {
		writeJSON(w, 200, status)
		return
	}
	if q.Action != "get_boot_diagnostics" && (busy || !maintenanceIdle(status)) {
		writeError(w, 409, "station_busy_or_critical")
		return
	}
	if q.Action == "update_agent" {
		err = s.dispatchAgentUpdate(r.Context(), q.ExternalPCID, core.AgentUpdateCommand{Version: q.Version, DownloadURL: q.DownloadURL, ChecksumURL: q.ChecksumURL})
		if err != nil {
			writeError(w, 409, "update_not_accepted: "+err.Error())
			return
		}
		writeJSON(w, 202, map[string]string{"status": "update_scheduled"})
		return
	}
	dispatcher, ok := s.core.(core.MaintenanceDispatcher)
	if !ok {
		writeError(w, 503, "maintenance_unavailable")
		return
	}
	result, err := dispatcher.StationMaintenance(r.Context(), q.ExternalPCID, q.Action)
	if err != nil {
		writeError(w, 409, "command_not_accepted: "+err.Error())
		return
	}
	writeJSON(w, 200, result)
}

func maintenanceIdle(s core.PCStatus) bool {
	return s.AgentOnline && s.AgentCritical != nil && !*s.AgentCritical && s.CurrentSessionID == "" && s.CurrentGrantID == "" && s.RemainingSeconds == 0 && (s.Status == "available" || s.Status == "blocked" || s.Status == "frozen")
}
func validMaintenanceArtifact(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && strings.HasPrefix(u.Path, "/llcjustix/clubpay-core-agent/releases/download/")
}
