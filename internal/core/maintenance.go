package core

import (
	"context"
	"fmt"
)

// MaintenanceDispatcher exposes bounded station operations, never a remote shell.
type MaintenanceDispatcher interface {
	StationMaintenance(context.Context, string, string) (map[string]any, error)
}

func (c *WSController) StationMaintenance(ctx context.Context, pc, action string) (map[string]any, error) {
	if action != "shutdown" && action != "get_boot_diagnostics" {
		return nil, fmt.Errorf("unsupported maintenance action")
	}
	result, err := c.sendCommand(ctx, pc, action, action+"_"+safeCommandID(pc)+"_"+unixMillis(), map[string]any{"external_pc_id": pc})
	return result.Payload, err
}
