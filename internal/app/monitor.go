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

// applyMonitorFile re-reads the monitor file and applies it, composed with
// the managed (database) sections, for the active Workspaces. A file that
// does not parse keeps its last parsed plan; managed sections still apply.
func (a *App) applyMonitorFile(ctx context.Context) {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	file := a.last.monitorFile
	if f, err := os.Open(a.Config.MonitorFile); err != nil {
		a.Logger.Warn("monitor file unreadable; keeping the current plan")
	} else {
		parsed, err := ping.ParseFile(f)
		_ = f.Close()
		if err != nil {
			a.Logger.Warn("monitor file rejected; keeping the current plan", "error", err.Error())
		} else {
			file = parsed
			if file == nil {
				file = []ping.Config{}
			}
		}
	}
	a.last.monitorFile = file
	managed, ok := a.managedConfigs(ctx, "ping", "players", "topology")
	if !ok {
		return
	}
	cfgs, revs, errs := a.composeMonitor(file, managed)
	now := time.Now()
	configured := map[string]map[string]bool{"ping": {}, "players": {}, "topology": {}}
	defer func() {
		for m, c := range configured {
			a.track(m, revs, c, errs, now)
		}
	}()
	active := collect.StoreChecker(a.Store.Reader())
	var keep []ping.Config
	pcfgs := map[string]players.Config{}
	tcfgs := map[string]topology.Config{}
	for _, c := range cfgs {
		if ok, err := active(ctx, c.WorkspaceID); err == nil && ok {
			pc, err := players.Parse(c.Players)
			if err != nil {
				a.Logger.Warn("monitor file rejected; keeping the current plan", "error", err.Error())
				for ws := range revs {
					errs[ws] = "monitor_plan_rejected"
				}
				return
			}
			tc, err := topology.Parse(c.Topology)
			if err != nil {
				a.Logger.Warn("monitor file rejected; keeping the current plan", "error", err.Error())
				for ws := range revs {
					errs[ws] = "monitor_plan_rejected"
				}
				return
			}
			keep = append(keep, c)
			pcfgs[c.WorkspaceID] = pc
			tcfgs[c.WorkspaceID] = tc
			configured["ping"][c.WorkspaceID] = true
			configured["players"][c.WorkspaceID] = pc.Enabled
			configured["topology"][c.WorkspaceID] = tc.Enabled
		}
	}
	// Authorization windows of the configured targets are persisted before
	// any target becomes effective (V2.0-C C5, fail-closed): when they
	// cannot be written, no new or changed target starts; each still
	// active Workspace keeps the targets it ran with (whose windows are
	// unchanged) and a Workspace that left active is still removed.
	// Retried on every reload.
	if err := a.syncTargetWindows(ctx, keep, time.Now()); err != nil {
		a.Logger.Warn("ping target windows not persisted; new targets withheld", "error", err.Error())
		for ws := range revs {
			errs[ws] = "window_sync_failed"
		}
		safe := keep[:0:0]
		for _, c := range keep {
			if prev, ok := a.last.monitor[c.WorkspaceID]; ok {
				safe = append(safe, prev)
			} else {
				delete(pcfgs, c.WorkspaceID)
				delete(tcfgs, c.WorkspaceID)
			}
		}
		keep = safe
		for _, c := range keep {
			pc, _ := players.Parse(c.Players)
			tc, _ := topology.Parse(c.Topology)
			pcfgs[c.WorkspaceID], tcfgs[c.WorkspaceID] = pc, tc
		}
	}
	// Players first: the next Ping refresh probes the new player targets.
	a.Players.Apply(pcfgs)
	a.Ping.Apply(keep)
	a.Topology.Apply(tcfgs)
	if a.infraPingDir != nil {
		if err := a.infraPingDir.Sync(keep); err != nil {
			a.Logger.Warn("standalone infra ping target publish failed", "error", err.Error())
		}
	}
	a.last.monitor = map[string]ping.Config{}
	for _, c := range keep {
		a.last.monitor[c.WorkspaceID] = c
	}
	ids := make([]string, 0, len(keep))
	activeSet := make(map[string]bool, len(keep))
	for _, c := range keep {
		ids = append(ids, c.WorkspaceID)
		activeSet[c.WorkspaceID] = true
	}
	a.invCache.Prune(activeSet)
	a.infraCache.Prune(activeSet)
	a.eventWANCache.Prune(activeSet)
	a.health.SetWorkspaces(ids)
	a.Live.SetWorkspaces(ids)
	a.signalHealth()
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
	go a.runHealth(ctx)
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
	if a.Config.MonitorInfraTargetDir != "" {
		id, err := ping.OpenInfraTargetDir(a.Config.MonitorInfraTargetDir)
		if err != nil {
			return err
		}
		a.infraPingDir = &id
	}
	a.Custom = &ping.CustomStore{Store: a.Store}
	var extraClaims func() map[string]map[string]bool
	if a.Infra != nil {
		extraClaims = a.Infra.TargetAddrClaims
	}
	a.Ping = ping.NewRuntime(ping.Options{
		Reader:          client,
		Custom:          a.Custom,
		TargetDir:       dir,
		Players:         a.Players,
		Attributor:      infra.StoreAttributor{Store: a.Store},
		ActiveWorkspace: collect.StoreChecker(a.Store.Reader()),
		ExtraClaims:     extraClaims,
		Store:           a.Store,
		Interval:        a.Config.MonitorRefreshInterval.D(),
		Logger:          a.Logger,
	})
	a.History = &ping.Historian{
		Reader:     client,
		Windows:    a.Custom,
		Custom:     a.Custom,
		Attributor: infra.StoreAttributor{Store: a.Store},
		Store:      a.Store,
		Claims:     a.Ping.TargetClaims,
		Retention:  ping.MaxHistorySpan,
		Timeout:    5 * time.Second,
		Now:        time.Now,
	}
	// Finish wiring Historian defaults cleanly.
	a.History.Init()
	var pdir *players.TargetDir
	if a.Config.MonitorPlayerTargetDir != "" {
		pd, err := players.OpenTargetDir(a.Config.MonitorPlayerTargetDir)
		if err != nil {
			return err
		}
		pdir = &pd
	}
	// Players derive from the published Ping view and discovery inputs; FDB/ARP
	// are attached once collection runs.
	a.Players = &players.Runtime{
		Store:           a.Store,
		TargetDir:       pdir,
		ActiveWorkspace: collect.StoreChecker(a.Store.Reader()),
		Logger:          a.Logger,
	}
	a.Ping.SetPlayers(a.Players)
	// Player targets are checked for occupancy before any file write.
	a.Players.Validator = a.Ping
	a.Players.Ping = a.Ping
	a.TopologyLog = &topology.Recorder{Store: a.Store}
	a.Topology = &topology.Runtime{Store: a.Store, Recorder: a.TopologyLog, Ping: a.Ping, Logger: a.Logger,
		// The Inspector excerpts the current-generation B2 snapshot (in
		// memory; nothing when B2 is off).
		Infra: func(ws string) (*infra.Snapshot, bool) {
			if a.Infra == nil {
				return nil, false
			}
			full, _, ok := a.Infra.GetPair(ws)
			return full.Snapshot, ok && full.Snapshot != nil
		},
		// C9 / C-R01: port counters read at the refresh and attributed
		// through the B0/B2 binding history (the Inspector GET only
		// serialises the published values).
		PortMetrics: infra.PortReader{Reader: client, Attributor: infra.StoreAttributor{Store: a.Store}}.Read}
	a.healthWake = make(chan struct{}, 1)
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
