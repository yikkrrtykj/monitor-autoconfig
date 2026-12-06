package app

import (
	"context"
	"os"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
)

// applyInfraFile re-reads the infra file and applies it for the active
// Workspaces it names. A file that does not parse keeps the current plan.
func (a *App) applyInfraFile(ctx context.Context) {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	f, err := os.Open(a.Config.InfraFile)
	if err != nil {
		a.Logger.Warn("infra file unreadable; keeping the current plan")
		return
	}
	plan, err := infra.ParseFile(f)
	_ = f.Close()
	if err != nil {
		a.Logger.Warn("infra file rejected; keeping the current plan", "error", err.Error())
		return
	}
	active := collect.StoreChecker(a.Store.Reader())
	var keep infra.Plan
	for _, c := range plan.Workspaces {
		if ok, err := active(ctx, c.WorkspaceID); err == nil && ok {
			keep.Workspaces = append(keep.Workspaces, c)
		}
	}
	a.Infra.Apply(keep)
}

// runInfra applies the infra file at start and every reload interval and
// runs the refresher until ctx ends.
func (a *App) runInfra(ctx context.Context) {
	a.applyInfraFile(ctx)
	go a.Infra.Run(ctx)
	tick := time.NewTicker(a.Config.CollectionReloadInterval.D())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			a.applyInfraFile(ctx)
		}
	}
}
