package app

import (
	"context"
	"os"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// newCollection builds the collection runtime when it is enabled (B1);
// nothing is scheduled until Serve applies the collection file.
func (a *App) newCollection() (*collect.Engine, *sched.Scheduler, error) {
	cfg := sched.DefaultConfig()
	cfg.Global, cfg.PerWorkspace, cfg.PerSource = a.Config.CollectionConcurrency, a.Config.CollectionConcurrency, a.Config.CollectionConcurrency
	cfg.QueueLimit = a.Config.CollectionQueueLimit
	cfg.MinPeriod = collect.MinPeriod
	s, err := sched.New(cfg)
	if err != nil {
		return nil, nil, err
	}
	e := collect.NewEngine(collect.Deps{Scheduler: s, Intake: intake.New(a.Inventory, intake.DefaultPolicy(), nil), Inventory: a.Inventory,
		Active: collect.StoreChecker(a.Store.Reader()), Limits: snmp.DefaultLimits(), MaxFDBRows: 50000, MaxNeighbors: 2000, MaxARPRows: 16384,
		FDB:    snmp.NewFDBCache(snmp.DefaultFDBLimits(), 15*time.Minute),
		ARP:    snmp.NewARPCache(snmp.DefaultARPLimits(), 15*time.Minute),
		Epochs: snmp.NewEpochTracker(4 * collect.MaxTargetsPerWorkspace)})
	if a.Infra != nil {
		e.SetWANSink(a.Infra)
	}
	return e, s, nil
}

// applyCollectionFile re-reads the collection file and applies it composed
// with the managed (database) sections of active Workspaces (C4). A file
// that does not parse keeps its last parsed plan (its error names no
// secret); managed sections still apply.
func (a *App) applyCollectionFile(ctx context.Context) {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	file := a.last.collectionFile
	if f, err := os.Open(a.Config.CollectionFile); err != nil {
		a.Logger.Warn("collection file unreadable; keeping the current plan", "error", err.Error())
		a.Collection.PlanRejected("collection file unreadable")
	} else {
		plan, err := collect.ParseFile(f, collect.OSEnv())
		_ = f.Close()
		if err != nil {
			a.Logger.Warn("collection file rejected; keeping the current plan", "error", err.Error())
			a.Collection.PlanRejected("collection file rejected")
		} else {
			file = &plan
		}
	}
	var base collect.Plan
	if file != nil {
		base = *file
	}
	a.last.collectionFile = file
	managed, ok := a.managedConfigs(ctx, "collection")
	if !ok {
		return
	}
	plan, revs, errs := a.composeCollection(base, managed)
	now := time.Now()
	if err := a.Collection.Apply(ctx, plan); err != nil {
		a.Logger.Warn("collection plan not applied", "error", err.Error())
		for ws := range revs {
			errs[ws] = "collection_plan_rejected"
		}
	} else {
		a.last.collection = map[string]collect.Workspace{}
		for _, w := range plan.Workspaces {
			a.last.collection[w.ID] = w
		}
	}
	configured := map[string]bool{}
	for _, w := range plan.Workspaces {
		configured[w.ID] = len(w.Targets) > 0
	}
	a.track("collection", revs, configured, errs, now)
}

// runCollection applies the file at start and on every reload interval
// (Workspace lifecycle changes take effect then), expires links whose
// evidence ran out, and stops the scheduler on shutdown.
func (a *App) runCollection(ctx context.Context) {
	a.collectionSched.Start()
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), a.Config.ShutdownTimeout.D())
		defer cancel()
		if err := a.collectionSched.Stop(stop); err != nil {
			a.Logger.Warn("collection runs cancelled at shutdown")
		}
	}()
	a.applyCollectionFile(ctx)
	tick := time.NewTicker(a.Config.CollectionReloadInterval.D())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			a.applyCollectionFile(ctx)
			a.Collection.ExpireLinks(ctx, now)
		}
	}
}
