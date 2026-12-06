package app

import (
	"context"
	"os"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

// applyMonitorFile re-reads the monitor file and applies it for the active
// Workspaces it names. A file that does not parse keeps the current plan.
func (a *App) applyMonitorFile(ctx context.Context) {
	f, err := os.Open(a.Config.MonitorFile)
	if err != nil {
		a.Logger.Warn("monitor file unreadable; keeping the current plan")
		return
	}
	cfgs, err := ping.ParseFile(f)
	_ = f.Close()
	if err != nil {
		a.Logger.Warn("monitor file rejected; keeping the current plan", "error", err.Error())
		return
	}
	active := collect.StoreChecker(a.Store.Reader())
	var keep []ping.Config
	for _, c := range cfgs {
		if ok, err := active(ctx, c.WorkspaceID); err == nil && ok {
			keep = append(keep, c)
		}
	}
	a.Ping.Apply(keep)
}

// runMonitor applies the monitor file at start and every reload interval
// and runs the Ping refresher until ctx ends.
func (a *App) runMonitor(ctx context.Context) {
	a.applyMonitorFile(ctx)
	go a.Ping.Run(ctx)
	tick := time.NewTicker(a.Config.CollectionReloadInterval.D())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			a.applyMonitorFile(ctx)
		}
	}
}

// newMonitor builds the B3 runtime: its own Prometheus client and limits
// (never the metrics API's), the custom target store and, only when a
// directory is configured, the custom target file publisher.
func (a *App) newMonitor() error {
	client, err := prom.NewClient(a.Config.PrometheusURL, infra.ClientLimits())
	if err != nil {
		return err
	}
	var dir *ping.TargetDir
	if a.Config.MonitorCustomTargetDir != "" {
		d, err := ping.OpenTargetDir(a.Config.MonitorCustomTargetDir)
		if err != nil {
			return err
		}
		dir = &d
	}
	a.Custom = &ping.CustomStore{Store: a.Store}
	a.History = ping.NewHistorian(client, a.Custom)
	a.Ping = ping.NewRuntime(ping.Options{Reader: client, Custom: a.Custom, TargetDir: dir,
		Interval: a.Config.MonitorRefreshInterval.D(), Logger: a.Logger})
	return nil
}
