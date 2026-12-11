CREATE INDEX IF NOT EXISTS core_events_pc_presence_idx
  ON core_events (
    external_pc_id,
    (LEAST(COALESCE(occurred_at, created_at), created_at)) DESC,
    created_at DESC
  )
  WHERE event_type IN (
    'agent_online', 'heartbeat', 'pc_status_changed', 'agent_offline', 'controller_offline',
    'edge_agent_online', 'edge_heartbeat', 'edge_pc_status_changed', 'edge_agent_offline', 'edge_controller_offline'
  );

-- Session state can be synchronized through snapshots. Presence must come from
-- an Agent event, since a snapshot can outlive both the Agent and Controller.
CREATE OR REPLACE FUNCTION pc_operational_state(pc pc_refs, presence_mode text, wake_scope text[])
RETURNS TABLE(status text, can_wake boolean)
LANGUAGE sql STABLE AS $$
  WITH evidence AS (
    SELECT
      LEAST(COALESCE(e.occurred_at, e.created_at), e.created_at) AS observed_at,
      COALESCE(e.payload->>'status', e.payload->>'pc_state', '') AS reported_status,
      e.event_type IN ('agent_offline', 'controller_offline', 'edge_agent_offline', 'edge_controller_offline')
        OR COALESCE(e.payload->>'status', e.payload->>'pc_state', '') = 'offline' AS disconnected,
      e.event_type IN ('agent_online', 'edge_agent_online')
        AND COALESCE(e.payload->>'status', e.payload->>'pc_state', '') = '' AS waiting_for_status,
      left(e.event_type, 5) = 'edge_' AS through_controller,
      e.payload->>'_controller_node_id' AS node_id
    FROM core_events e
    WHERE presence_mode <> 'cached'
      AND pc.status_cache NOT IN ('deleted', 'maintenance', 'blocked')
      AND e.external_pc_id = pc.external_pc_id
      AND e.created_at >= pc.created_at
      AND (e.club_id = pc.club_id OR (e.club_id IS NULL AND NOT EXISTS (
        SELECT 1 FROM pc_refs other
        WHERE other.external_pc_id = pc.external_pc_id AND other.club_id <> pc.club_id
          AND other.status_cache <> 'deleted'
      )))
      AND e.status <> 'failed'
      AND e.event_type IN (
        'agent_online', 'heartbeat', 'pc_status_changed', 'agent_offline', 'controller_offline',
        'edge_agent_online', 'edge_heartbeat', 'edge_pc_status_changed', 'edge_agent_offline', 'edge_controller_offline'
      )
    ORDER BY observed_at DESC, e.created_at DESC
    LIMIT 1
  ), previous_activity AS (
    SELECT COALESCE(e.payload->>'status', e.payload->>'pc_state', '') IN ('sleep', 'sleeping') AS slept
    FROM evidence last
    JOIN core_events e ON e.external_pc_id = pc.external_pc_id
    WHERE last.disconnected
      AND e.created_at >= pc.created_at
      AND (e.club_id = pc.club_id OR (e.club_id IS NULL AND NOT EXISTS (
        SELECT 1 FROM pc_refs other
        WHERE other.external_pc_id = pc.external_pc_id AND other.club_id <> pc.club_id
          AND other.status_cache <> 'deleted'
      )))
      AND e.status <> 'failed'
      AND e.event_type IN ('agent_online', 'heartbeat', 'pc_status_changed',
                           'edge_agent_online', 'edge_heartbeat', 'edge_pc_status_changed')
      AND COALESCE(e.payload->>'status', e.payload->>'pc_state', '') <> 'offline'
      AND LEAST(COALESCE(e.occurred_at, e.created_at), e.created_at) <= last.observed_at
    ORDER BY LEAST(COALESCE(e.occurred_at, e.created_at), e.created_at) DESC, e.created_at DESC
    LIMIT 1
  ), availability AS (
    SELECT last.observed_at IS NOT NULL AS ever_seen,
      COALESCE(last.reported_status IN ('sleep', 'sleeping') OR previous_activity.slept, false) AS asleep,
      COALESCE(last.waiting_for_status, false) AS waiting_for_status,
      COALESCE(NOT last.disconnected AND last.observed_at > now() - interval '75 seconds'
        AND (NOT last.through_controller OR EXISTS (
          SELECT 1 FROM controller_nodes n WHERE n.club_id = pc.club_id AND n.status = 'active'
            AND n.last_seen_at > now() - interval '15 seconds'
            AND (last.node_id IS NULL OR n.node_id = last.node_id)
        )), false) AS alive,
      COALESCE(pc.mac_address, '') <> '' AND COALESCE(
        '*' = ANY(wake_scope) OR pc.club_id::text = ANY(wake_scope), false
      ) AS wake_ready,
      (presence_mode <> 'cloud' OR NOT last.through_controller OR EXISTS (
        SELECT 1 FROM controller_nodes n WHERE n.club_id = pc.club_id AND n.status = 'active'
          AND n.last_seen_at > now() - interval '15 seconds'
      )) AS can_dispatch_after_wake
    FROM (VALUES (1)) AS base(dummy)
    LEFT JOIN evidence last ON true
    LEFT JOIN previous_activity ON true
  ), projected AS (
    SELECT CASE
      WHEN presence_mode = 'cached' OR pc.status_cache IN ('deleted', 'maintenance', 'blocked') THEN pc.status_cache
      WHEN NOT ever_seen THEN 'not_connected'
      WHEN asleep AND wake_ready AND can_dispatch_after_wake THEN 'sleeping'
      WHEN NOT alive OR asleep THEN 'offline'
      WHEN waiting_for_status THEN 'unknown'
      WHEN pc.status_cache = 'sleeping' THEN 'unknown'
      ELSE pc.status_cache
    END AS display_status, wake_ready
    FROM availability
  )
  SELECT display_status,
    CASE WHEN presence_mode = 'cached' THEN display_status IN ('sleeping', 'offline')
         ELSE wake_ready AND display_status IN ('sleeping', 'offline') END
  FROM projected
$$;
