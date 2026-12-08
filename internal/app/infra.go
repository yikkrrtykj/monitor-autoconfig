package app

import (
	"context"
	"os"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
)

// applyInfraFile re-reads the infra file and applies it, composed with the
// managed (database) sections, for the active Workspaces. A file that does
// not parse keeps its last parsed plan; managed sections still apply.
func (a *App) applyInfraFile(ctx context.Context) {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	file := a.last.infraFile
	if f, err := os.Open(a.Config.InfraFile); err != nil {
		a.Logger.Warn("infra file unreadable; keeping the current plan")
	} else {
		plan, err := infra.ParseFile(f)
		_ = f.Close()
		if err != nil {
			a.Logger.Warn("infra file rejected; keeping the current plan", "error", err.Error())
		} else {
			file = &plan
		}
	}
	var base infra.Plan
	if file != nil {
		base = *file
	}
	a.last.infraFile = file
	managed, ok := a.managedConfigs(ctx, "infra")
	if !ok {
		return
	}
	plan, revs, errs := a.composeInfra(base, managed)
	now := time.Now()
	active := collect.StoreChecker(a.Store.Reader())
	var keep infra.Plan
	for _, c := range plan.Workspaces {
		if ok, err := active(ctx, c.WorkspaceID); err == nil && ok {
			keep.Workspaces = append(keep.Workspaces, c)
		}
	}
	a.Infra.Apply(keep)
	if a.snmpTargetDir != nil {
		if err := a.snmpTargetDir.Sync(keep.Workspaces); err != nil {
			a.Logger.Warn("standalone snmp target publish failed", "error", err.Error())
		}
	}
	a.last.infra = map[string]infra.Config{}
	for _, c := range keep.Workspaces {
		a.last.infra[c.WorkspaceID] = c
	}
	configured := map[string]bool{}
	for _, c := range keep.Workspaces {
		configured[c.WorkspaceID] = true
	}
	a.track("infra", revs, configured, errs, now)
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
