// Package app wires the modular monolith: config, storage, services and the
// HTTP listener, with a bounded graceful shutdown.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/topology"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
	"github.com/yikkrrtykj/monitor-autoconfig/web"
)

// App is a running instance.
type App struct {
	// applyMu serialises plan re-applies (periodic reload and the
	// lifecycle hook).
	applyMu    sync.Mutex
	Config     config.Config
	Logger     *slog.Logger
	Store      *storage.Store
	Keys       *backupkey.Keyring
	Auth       *auth.Service
	Workspaces *workspace.Service
	Inventory  *inventory.Repository
	Snapshots  *snapshot.Hub
	Metrics    *prom.Service
	API        *httpapi.Server
	// Collection is the B1 collection runtime (nil unless enabled).
	Collection *collect.Engine
	// Infra is the B2 infrastructure runtime (nil unless enabled).
	Infra *infra.Runtime
	// Ping is the B3 Ping runtime and Custom its target store (nil unless
	// monitor_enabled).
	Ping        *ping.Runtime
	Custom      *ping.CustomStore
	History     *ping.Historian
	Players     *players.Runtime
	Topology    *topology.Runtime
	TopologyLog *topology.Recorder
	// Live composes the unified snapshot and feeds SSE (B3-7/8).
	Live *live.Composer
	// ConfigSvc and Exec are the configuration transactions (V2.0-C
	// C2-C4); Loaded tracks the revision each runtime module loaded.
	ConfigSvc *wsconfig.Service
	Exec      *wsconfig.Executor
	// DHCP and IPerf are the operator diagnostics (V2.0-D F01; IPerf nil
	// when iperf_path is empty).
	DHCP  *dhcp.Service
	IPerf *iperf.Runner
	// Notify evaluates alerts and delivers Feishu notifications (V2.0-E).
	Notify          *notify.Service
	Loaded          wsconfig.Tracker
	last            lastApplied
	infraPingDir    *ping.InfraTargetDir
	snmpTargetDir   *infra.SNMPTargetDir
	windowSync      func(context.Context, []ping.Config, time.Time) error
	invCache        versionCache
	infraCache      versionCache
	eventWANCache   versionCache
	health          healthState
	healthWake      chan struct{}
	collectionSched *sched.Scheduler
	draining        atomic.Bool
	mode            Mode
	owner           *ownership
}

// Open takes ownership of the data directory for mode (before any side
// effect), then builds every service. A schema newer than the binary is
// refused: the runtime does not serve a database it cannot write. Only the
// server and migrate may create or migrate the database.
func Open(ctx context.Context, cfg config.Config, logger *slog.Logger, mode Mode) (*App, error) {
	owner, err := acquire(ctx, cfg.DataDir, mode)
	if err != nil {
		return nil, err
	}
	if mode == ModeServe {
		// Residue of a crashed backup is removed only by the owner and only
		// when no backup holds the backup directory lock (R-02).
		if removed, err := storage.CleanupIncompleteBackups(ctx, cfg.BackupDir()); err != nil {
			logger.Warn("incomplete backup cleanup skipped", "error", err.Error())
		} else if len(removed) > 0 {
			logger.Warn("removed incomplete backups", "count", len(removed))
		}
	}
	store, err := storage.Open(ctx, cfg.DatabasePath(), storage.Options{
		BusyTimeout: cfg.BusyTimeout.D(), WriteTimeout: cfg.WriteTimeout.D(), ReadConnections: cfg.ReadConnections,
		MaxBackupBytes: cfg.BackupMaxBytes, RequireCurrentSchema: mode == ModeOnline, JournalSizeLimit: cfg.WALJournalSizeLimit,
	})
	if err != nil {
		if store != nil {
			store.Close()
		}
		owner.release()
		return nil, fmt.Errorf("open storage: %w", err)
	}
	if mode == ModeServe {
		if err := owner.settle(); err != nil {
			store.Close()
			owner.release()
			return nil, err
		}
	}
	closeAll := func() {
		store.Close()
		owner.release()
	}
	keys, err := backupkey.Open(cfg.KeyDir(), cfg.BackupKeyID, cfg.RevokedBackupKeys)
	if err != nil {
		store.Close()
		owner.release()
		return nil, fmt.Errorf("open backup keys: %w", err)
	}
	authService, err := auth.NewService(store, auth.Options{
		IdleTimeout: cfg.SessionIdleTimeout.D(), AbsoluteTimeout: cfg.SessionAbsoluteTimeout.D(),
		KioskMaxTTL: cfg.KioskMaxTTL.D(), KioskSessionTTL: cfg.KioskSessionTTL.D(),
		MaxFailures: cfg.LoginMaxFailures, Lockout: cfg.LoginLockout.D(),
		Guard: auth.GuardOptions{ClientBurst: cfg.LoginClientBurst, ClientRefill: cfg.LoginClientRefill.D()},
	})
	if err != nil {
		closeAll()
		return nil, err
	}
	a := &App{Config: cfg, Logger: logger, Store: store, Keys: keys, Auth: authService,
		Workspaces: workspace.New(store), Inventory: inventory.New(store), mode: mode, owner: owner}
	a.Snapshots = snapshot.NewHub(snapshot.NewBuilder(store, cfg.SourceMaxAge.D(), nil), store, cfg.SnapshotTTL.D(), nil)
	if cfg.PrometheusURL != "" {
		limits := prom.DefaultLimits()
		limits.Timeout, limits.MaxConcurrency, limits.MaxResponseBytes = cfg.PrometheusTimeout.D(), cfg.PrometheusMaxConcurrency, cfg.PrometheusMaxResponseBytes
		limits.MaxFlights, limits.MaxWaiters, limits.MaxRequests = cfg.MetricsMaxFlights, cfg.MetricsMaxWaiters, cfg.MetricsMaxRequests
		client, err := prom.NewClient(cfg.PrometheusURL, limits)
		if err != nil {
			closeAll()
			return nil, err
		}
		if a.Metrics, err = prom.New(client, store, authService, prom.Options{Limits: limits, CacheTTL: cfg.MetricsCacheTTL.D(), CacheBytes: cfg.MetricsCacheMaxBytes,
			Labels:        prom.LabelContract{Target: cfg.PrometheusTargetLabel, IfIndex: cfg.PrometheusInterfaceIdxLabel},
			LookbackDelta: cfg.PrometheusLookbackDelta.D(), SourceMaxAge: cfg.MetricsSourceMaxAge.D()}); err != nil {
			closeAll()
			return nil, err
		}
		if cfg.InfraEnabled && mode == ModeServe {
			// B2: its own client and limits (never the metrics API's);
			// reads of /infra never reach it.
			infraClient, err := prom.NewClient(cfg.PrometheusURL, infra.ClientLimits())
			if err != nil {
				closeAll()
				return nil, err
			}
			var targetDir *infra.TargetDir
			if cfg.InfraAPTargetDir != "" {
				d, err := infra.OpenTargetDir(cfg.InfraAPTargetDir)
				if err != nil {
					closeAll()
					return nil, err
				}
				targetDir = &d
			}
			var snmpDir *infra.SNMPTargetDir
			if cfg.InfraSNMPTargetDir != "" {
				sd, err := infra.OpenSNMPTargetDir(cfg.InfraSNMPTargetDir)
				if err != nil {
					closeAll()
					return nil, err
				}
				snmpDir = &sd
			}
			// WAN history (D-F01) has its own client: a 7 d read never
			// takes a refresh's request slots.
			historyClient, err := prom.NewClient(cfg.PrometheusURL, infra.ClientLimits())
			if err != nil {
				closeAll()
				return nil, err
			}
			a.snmpTargetDir = snmpDir
			a.Infra = infra.NewRuntime(infra.Options{Reader: infraClient, History: historyClient, Store: infra.InventoryStore{Store: store},
				Attributor: infra.StoreAttributor{Store: store}, TargetDir: targetDir,
				Interval: cfg.InfraRefreshInterval.D(), Logger: logger})
		}
		if cfg.MonitorEnabled && mode == ModeServe {
			if err := a.newMonitor(); err != nil {
				closeAll()
				return nil, err
			}
		}
	}
	if cfg.CollectionEnabled && mode == ModeServe {
		if a.Collection, a.collectionSched, err = a.newCollection(); err != nil {
			closeAll()
			return nil, err
		}
	}
	if a.Players != nil && a.Collection != nil {
		a.Players.FDB = a.Collection
		a.Players.ARP = a.Collection
		a.Players.SeatPorts = a.Collection
	}
	if a.Topology != nil && a.Collection != nil {
		a.Topology.ARP = a.Collection
		a.Topology.FDB = a.Collection
	}
	a.newConfig()
	a.newDiagnostics()
	a.newNotify()
	a.Exec.Drivers = a.configDrivers()
	var playersView httpapi.PlayersView
	if a.Players != nil {
		playersView = a.Players
	}
	var topoView httpapi.TopologyView
	var topoLog httpapi.TopologyLog
	if a.Topology != nil {
		topoView, topoLog = a.Topology, a.TopologyLog
	}
	var infraView httpapi.InfraView
	var wanHistory func(context.Context, string, infra.WANHistoryRequest, bool) (json.RawMessage, error)
	if a.Infra != nil {
		infraView, wanHistory = a.Infra, a.Infra.WANHistory
	}
	var pingView httpapi.PingView
	if a.Ping != nil {
		pingView = a.Ping
	}
	var collection httpapi.CollectionView
	if a.Collection != nil {
		collection = a.Collection
	}
	a.API = httpapi.New(httpapi.Deps{
		Web:   web.Dist(),
		Store: store, Auth: authService, Workspaces: a.Workspaces, Inventory: a.Inventory, Snapshots: a.Snapshots, Metrics: a.Metrics,
		Logger: logger, AllowedOrigins: cfg.AllowedOrigins, AllowedHosts: cfg.AllowedHosts, SecureCookies: cfg.SecureCookies,
		Ready: a.ready, Collection: collection, Infra: infraView, Ping: pingView, Custom: a.Custom, History: a.History,
		Players: playersView, Topology: topoView, TopologyLog: topoLog, Config: a.ConfigSvc,
		DHCP: a.DHCP, IPerf: a.IPerf, IPerfSettings: a.iperfSettings, WANHistory: wanHistory, Notify: a.Notify,
		Live: a.Live, SSE: httpapi.SSEOptions{
			MaxConnections: cfg.SSEMaxConnections, MaxPerPrincipal: cfg.SSEMaxPerPrincipal,
			MaxPerWorkspace: cfg.SSEMaxPerWorkspace, MaxEventBytes: cfg.SSEMaxEventBytes,
			Heartbeat: cfg.SSEHeartbeat.D(), Revalidate: cfg.SSERevalidateInterval.D()},
	})
	return a, nil
}

func (a *App) ready(ctx context.Context) map[string]string {
	checks := map[string]string{"storage": "ok", "schema": "ok", "draining": "ok"}
	if a.draining.Load() {
		checks["draining"] = "shutting_down"
	}
	stats, err := a.Store.Stats(ctx)
	if err != nil {
		checks["storage"] = "unavailable"
	} else if stats.SchemaVersion != storage.LatestSchemaVersion() || stats.ReadOnly {
		checks["schema"] = "mismatch"
	}
	checks["snapshots"] = "ok"
	if a.Snapshots != nil {
		for _, st := range a.Snapshots.Statuses() {
			if st.Version == 0 || st.LastError != "" {
				checks["snapshots"] = "degraded"
			}
		}
	}
	return checks
}

// Close releases the database, then the data directory ownership.
func (a *App) Close() error {
	err := a.Store.Close()
	a.owner.release()
	a.owner = nil
	return err
}

// Serve listens on cfg.Listen until ctx ends, then drains within the shutdown
// timeout. ready is called with the bound address once listening.
func (a *App) Serve(ctx context.Context, ready func(addr string)) error {
	if a.mode != ModeServe {
		return errors.New("serve requires an app opened in ModeServe")
	}
	// Publish snapshots before accepting requests: the last durable version
	// first (restart), then a fresh computation.
	if err := a.Snapshots.Restore(ctx); err != nil {
		return fmt.Errorf("restore snapshots: %w", err)
	}
	if err := a.Snapshots.RefreshAll(ctx); err != nil {
		a.Logger.Warn("initial snapshot refresh failed", "error", err.Error())
	}
	background, stopBackground := context.WithCancel(ctx)
	a.Workspaces.OnLifecycle(func(_ context.Context, lc workspace.Lifecycle) { a.withdrawLifecycle(background, lc) })
	var workers sync.WaitGroup
	workers.Add(4)
	go func() {
		defer workers.Done()
		// C4: configuration operations resume by Operation ID after a
		// restart; the runtimes load their plans first.
		a.Exec.Run(background, time.Second)
	}()
	if a.Collection != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			a.runCollection(background)
		}()
	}
	if a.Infra != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			a.runInfra(background)
		}()
	}
	if a.Ping != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			a.runMonitor(background)
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		a.runNotify(background)
	}()
	go func() {
		defer workers.Done()
		// B0-2: the only checkpointer; commits never checkpoint.
		a.Store.RunWALMaintenance(background, a.WALPolicy(), func(msg string, args ...any) { a.Logger.Warn(msg, args...) })
	}()
	go func() {
		defer workers.Done()
		a.Snapshots.Run(background, a.Config.SnapshotRefreshInterval.D(), func(err error) {
			a.Logger.Warn("snapshot refresh failed", "error", err.Error())
		})
	}()
	go func() {
		defer workers.Done()
		a.maintain(background)
	}()
	defer func() {
		stopBackground()
		workers.Wait()
		// Counted audit summaries are written before exit.
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.Auth.FlushAudit(flush); err != nil {
			a.Logger.Warn("final audit flush failed", "error", err.Error())
		}
		if run := a.Store.FinalCheckpoint(flush); run.Error != "" || run.Busy {
			a.Logger.Warn("final WAL checkpoint incomplete", "busy", run.Busy, "error", run.Error)
		}
	}()
	listener, err := net.Listen("tcp", a.Config.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	server := &http.Server{
		Handler:           a.API.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(a.Logger.Handler(), slog.LevelWarn),
		// Requests must not be cancelled the moment shutdown starts: they
		// drain within shutdown_timeout instead.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()
	a.Logger.Info("listening", "address", listener.Addr().String())
	if ready != nil {
		ready(listener.Addr().String())
	}
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	a.draining.Store(true)
	a.Logger.Info("shutting down")
	if a.Live != nil {
		// End the event streams first: Shutdown waits for active requests.
		a.Live.Close()
	}
	if a.IPerf != nil {
		a.IPerf.Shutdown() // a running test is stopped, never left behind
	}
	shutdown, cancel := context.WithTimeout(context.Background(), a.Config.ShutdownTimeout.D())
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-errs; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// maintain runs bounded housekeeping: audit summaries every minute, audit and
// observation retention every hour.
func (a *App) maintain(ctx context.Context) {
	flush := time.NewTicker(time.Minute)
	prune := time.NewTicker(time.Hour)
	defer flush.Stop()
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-flush.C:
			if err := a.Auth.FlushAudit(ctx); err != nil && ctx.Err() == nil {
				a.Logger.Warn("audit flush failed; counts kept for the next flush", "error", err.Error())
			}
		case <-prune.C:
			a.prune(ctx)
		}
	}
}

func (a *App) prune(ctx context.Context) {
	if n, err := a.Auth.PruneAudit(ctx, a.Config.AuditMaxRows, a.Config.AuditMaxAge.D()); err != nil {
		a.Logger.Warn("audit retention failed", "error", err.Error())
	} else if n > 0 {
		a.Logger.Info("audit retention", "pruned_rows", n)
	}
	list, err := a.Workspaces.List(ctx, nil)
	if err != nil {
		a.Logger.Warn("observation retention: list workspaces", "error", err.Error())
		return
	}
	for _, ws := range list {
		if _, err := a.Inventory.PruneObservations(ctx, ws.ID); err != nil {
			a.Logger.Warn("observation retention failed", "workspace", ws.ID, "error", err.Error())
		}
		if _, err := a.Notify.Prune(ctx, ws.ID, a.Config.AlertMaxRows); err != nil {
			a.Logger.Warn("alert retention failed", "workspace", ws.ID, "error", err.Error())
		}
	}
}

// OpenRecoveryAudit opens only what appending an audit row needs, for the
// recovery commands (R-07): online ownership, the store (current schema
// required; never created or migrated) and the auth service. No backup
// keyring is opened, so a missing active key is never created. close
// releases everything.
func OpenRecoveryAudit(ctx context.Context, cfg config.Config) (*auth.Service, func(), error) {
	owner, err := acquire(ctx, cfg.DataDir, ModeOnline)
	if err != nil {
		return nil, nil, err
	}
	store, err := storage.Open(ctx, cfg.DatabasePath(), storage.Options{
		BusyTimeout: cfg.BusyTimeout.D(), WriteTimeout: cfg.WriteTimeout.D(), ReadConnections: 1, RequireCurrentSchema: true,
	})
	if err != nil {
		if store != nil {
			store.Close()
		}
		owner.release()
		return nil, nil, err
	}
	svc, err := auth.NewService(store, auth.Options{
		IdleTimeout: cfg.SessionIdleTimeout.D(), AbsoluteTimeout: cfg.SessionAbsoluteTimeout.D(),
		KioskMaxTTL: cfg.KioskMaxTTL.D(), KioskSessionTTL: cfg.KioskSessionTTL.D(),
		MaxFailures: cfg.LoginMaxFailures, Lockout: cfg.LoginLockout.D(),
	})
	if err != nil {
		store.Close()
		owner.release()
		return nil, nil, err
	}
	return svc, func() { store.Close(); owner.release() }, nil
}

// WALPolicy is the configured WAL maintenance policy.
func (a *App) WALPolicy() storage.WALPolicy {
	return storage.WALPolicy{Interval: a.Config.WALCheckpointInterval.D(), TruncateBytes: a.Config.WALTruncateBytes,
		HardLimitBytes: a.Config.WALHardLimitBytes, MaxBackoff: a.Config.WALMaxBackoff.D(), BlockedWarn: a.Config.WALBlockedWarn.D(),
		TruncateWait: a.Config.WALTruncateWait.D()}
}
