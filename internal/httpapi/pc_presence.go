package httpapi

import (
	"context"
	"strings"

	"clubpay/internal/core"
)

// Mock and HTTP adapters do not use the Agent WebSocket event stream.
func (s *Server) pcPresenceMode() string {
	if !strings.EqualFold(s.cfg.CoreMode, "ws") {
		return "cached"
	}
	if s.cloudNodeMode() {
		return "cloud"
	}
	return "local"
}

func (s *Server) pcWakeScope() []string {
	if s.wakePC == nil {
		return nil
	}
	if s.localNodeMode() {
		return []string{"*"}
	}
	if relay, ok := s.edgeWOLRelay.(*core.EdgeWOLRelay); ok {
		return relay.ConnectedClubs()
	}
	return nil
}

func (s *Server) listOperationalPCs(ctx context.Context, clubID string) ([]map[string]any, error) {
	pcs, err := s.queryMaps(ctx, `
		SELECT p.id, p.external_pc_id, p.number, p.label,
		       CASE WHEN z.status = 'maintenance' THEN 'maintenance' ELSE state.status END AS status,
		       z.id AS zone_id, z.name AS zone,
		       state.can_wake AND z.status = 'active' AS can_wake,
		       g.id AS active_grant_id,
		       COALESCE(GREATEST(FLOOR(EXTRACT(EPOCH FROM (g.effective_ends_at - now())))::int, 0), 0) AS remaining_seconds
		FROM pc_refs p
		JOIN zones z ON z.id = p.zone_id
		CROSS JOIN LATERAL pc_operational_state(p, $2, $3) state
		LEFT JOIN LATERAL (
			SELECT id, COALESCE(planned_ends_at, accepted_at + make_interval(secs => duration_seconds), accepted_at + make_interval(mins => duration_minutes)) AS effective_ends_at
			FROM game_access_grants
			WHERE pc_ref_id = p.id AND status = 'accepted'
			ORDER BY accepted_at DESC NULLS LAST, created_at DESC
			LIMIT 1
		) g ON z.status <> 'maintenance'
		WHERE p.club_id = $1 AND p.status_cache <> 'deleted' AND z.status <> 'deleted'
		ORDER BY p.number
	`, clubID, s.pcPresenceMode(), s.pcWakeScope())
	if pcs == nil {
		pcs = []map[string]any{}
	}
	return pcs, err
}
