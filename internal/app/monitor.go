package app

import (
	"context"
	"os"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/topology"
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
	pcfgs := map[string]players.Config{}
	tcfgs := map[string]topology.Config{}
	for _, c := range cfgs {
		if ok, err := active(ctx, c.WorkspaceID); err == nil && ok {
			pc, err := players.Parse(c.Players)
			if err != nil {
				a.Logger.Warn("monitor file rejected; keeping the current plan", "error", err.Error())
				return
			}
			tc, err := topology.Parse(c.Topology)
			if err != nil {
				a.Logger.Warn("monitor file rejected; keeping the current plan", "error", err.Error())
				return
			}
			keep = append(keep, c)
			pcfgs[c.WorkspaceID] = pc
			tcfgs[c.WorkspaceID] = tc
		}
	}
	// Players first: the next Ping refresh probes the new player targets.
	a.Players.Apply(pcfgs)
	a.Ping.Apply(keep)
	a.Topology.Apply(tcfgs)
	ids := make([]string, 0, len(keep))
	for _, c := range keep {
		ids = append(ids, c.WorkspaceID)
	}
	a.Live.SetWorkspaces(ids)
}

// runMonitor applies the monitor file at start and every reload interval
// and runs the Ping refresher until ctx ends.
func (a *App) runMonitor(ctx context.Context) {
	a.applyMonitorFile(ctx)
	go a.Ping.Run(ctx)
	go a.Players.Run(ctx, a.Config.MonitorRefreshInterval.D())
	// Topology: each Workspace refreshes on its own period; the tick only
	// checks which are due.
	go a.Topology.Run(ctx, time.Second)
	go a.runLive(ctx)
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
	// Players derive from the published Ping view; the FDB lookup is
	// attached once collection runs (attachFDB).
	a.Players = &players.Runtime{Logger: a.Logger}
	a.Ping = ping.NewRuntime(ping.Options{Reader: client, Custom: a.Custom, TargetDir: dir, Players: a.Players,
		Interval: a.Config.MonitorRefreshInterval.D(), Logger: a.Logger})
	a.Players.Ping = a.Ping
	a.TopologyLog = &topology.Recorder{Store: a.Store}
	a.Topology = &topology.Runtime{Store: a.Store, Recorder: a.TopologyLog, Ping: a.Ping, Logger: a.Logger}
	a.Live = live.NewComposer(a.liveSources(), nil)
	return nil
}

// LiveComposeInterval is the unified snapshot composition tick: it only
// compares published versions, so it is cheap.
const LiveComposeInterval = 500 * time.Millisecond

// runLive composes the unified snapshot until ctx ends.
func (a *App) runLive(ctx context.Context) {
	t := time.NewTicker(LiveComposeInterval)
	defer t.Stop()
	for {
		a.Live.Compose()
		select {
		case <-ctx.Done():
			a.Live.Close()
			return
		case <-t.C:
		}
	}
}
