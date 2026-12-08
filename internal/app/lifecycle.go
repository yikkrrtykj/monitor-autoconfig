package app

import (
	"context"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// withdrawLifecycle runs after every committed Workspace lifecycle change
// (V2.0-C C1), before the next change can commit: each runtime re-applies
// its plan for the currently active Workspaces at once instead of at the
// next reload tick. A Workspace that left active is dropped from the
// collection, infrastructure and monitoring runtimes (which fence their
// in-flight work by their own config generation), its caches are pruned,
// its live snapshot and SSE subscribers are dropped, and its inventory
// snapshot is recomputed. The authorization windows were already closed in
// the lifecycle transaction; a re-enabled Workspace opens new ones at the
// re-enable time, so no sample of the previous generation is trusted.
func (a *App) withdrawLifecycle(ctx context.Context, lc workspace.Lifecycle) {
	if a.Collection != nil {
		a.applyCollectionFile(ctx)
	}
	if a.Infra != nil {
		a.applyInfraFile(ctx)
	}
	if a.Ping != nil {
		a.applyMonitorFile(ctx)
	}
	if a.DHCP != nil {
		a.DHCP.Invalidate(lc.WorkspaceID)
	}
	if a.Snapshots != nil {
		a.Snapshots.Notify(lc.WorkspaceID)
	}
	a.Logger.Info("workspace lifecycle applied to runtimes", "workspace", lc.WorkspaceID, "state", lc.State, "generation", lc.Generation)
}
