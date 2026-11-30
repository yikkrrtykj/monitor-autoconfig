// Package app wires the modular monolith: config, storage, services and the
// HTTP listener, with a bounded graceful shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// App is a running instance.
type App struct {
	Config     config.Config
	Logger     *slog.Logger
	Store      *storage.Store
	Keys       *backupkey.Keyring
	Auth       *auth.Service
	Workspaces *workspace.Service
	Inventory  *inventory.Repository
	Snapshots  *snapshot.Builder
	API        *httpapi.Server
	draining   atomic.Bool
}

// Open builds every service. A schema newer than the binary is refused here:
// the runtime does not serve a database it cannot write.
func Open(ctx context.Context, cfg config.Config, logger *slog.Logger) (*App, error) {
	store, err := storage.Open(ctx, cfg.DatabasePath(), storage.Options{
		BusyTimeout: cfg.BusyTimeout.D(), WriteTimeout: cfg.WriteTimeout.D(), ReadConnections: cfg.ReadConnections,
	})
	if err != nil {
		if store != nil {
			store.Close()
		}
		return nil, fmt.Errorf("open storage: %w", err)
	}
	keys, err := backupkey.Open(cfg.KeyDir(), cfg.BackupKeyID, cfg.RevokedBackupKeys)
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("open backup keys: %w", err)
	}
	authService, err := auth.NewService(store, auth.Options{
		IdleTimeout: cfg.SessionIdleTimeout.D(), AbsoluteTimeout: cfg.SessionAbsoluteTimeout.D(),
		KioskMaxTTL: cfg.KioskMaxTTL.D(), KioskSessionTTL: cfg.KioskSessionTTL.D(),
		MaxFailures: cfg.LoginMaxFailures, Lockout: cfg.LoginLockout.D(),
	})
	if err != nil {
		store.Close()
		return nil, err
	}
	a := &App{Config: cfg, Logger: logger, Store: store, Keys: keys, Auth: authService,
		Workspaces: workspace.New(store), Inventory: inventory.New(store)}
	a.Snapshots = snapshot.NewBuilder(store, a.Workspaces, cfg.SourceMaxAge.D(), cfg.SnapshotTTL.D(), nil)
	a.API = httpapi.New(httpapi.Deps{
		Store: store, Auth: authService, Workspaces: a.Workspaces, Inventory: a.Inventory, Snapshots: a.Snapshots,
		Logger: logger, AllowedOrigins: cfg.AllowedOrigins, SecureCookies: cfg.SecureCookies, Ready: a.ready,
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
	return checks
}

// Close releases resources.
func (a *App) Close() error { return a.Store.Close() }

// Serve listens on cfg.Listen until ctx ends, then drains within the shutdown
// timeout. ready is called with the bound address once listening.
func (a *App) Serve(ctx context.Context, ready func(addr string)) error {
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
		BaseContext:       func(net.Listener) context.Context { return ctx },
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
