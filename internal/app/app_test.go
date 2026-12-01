package app_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
)

func testConfig(t *testing.T, dir string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Listen = "127.0.0.1:0"
	cfg.ShutdownTimeout = config.Duration(5 * time.Second)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The runtime starts, answers health and readiness, drains on cancel, and the
// persisted state is intact after restart.
func TestServeLifecycleAndRestartPersistence(t *testing.T) {
	dir := t.TempDir()
	var logs bytes.Buffer
	logger := logging.New(&logs, slog.LevelInfo)
	a, err := app.Open(context.Background(), testConfig(t, dir), logger, app.ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "v2", "demo", "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.LoadFixture(context.Background(), fixture, time.Now()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- a.Serve(ctx, func(s string) { addr <- s }) }()
	base := "http://" + <-addr
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("graceful shutdown did not finish")
	}
	if !strings.Contains(logs.String(), `"msg":"shutting down"`) {
		t.Fatal("shutdown not logged")
	}
	a.Close()

	reopened, err := app.Open(context.Background(), testConfig(t, dir), logger, app.ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	devices, _, err := reopened.Inventory.DevicesPage(context.Background(), "demo", inventory.Page{})
	if err != nil || len(devices) != 6 {
		t.Fatalf("state after restart: %d %v", len(devices), err)
	}
	if err := reopened.Store.IntegrityCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Synthetic-only fixture loading.
	if _, err := reopened.LoadFixture(context.Background(), []byte(`{"quality":"sanitized-real","workspace":{"id":"x","name":"x"}}`), time.Now()); err == nil {
		t.Fatal("non-synthetic fixture loaded")
	}
}

func TestBackupKeysLiveOutsideTheDatabaseWithPrivatePermissions(t *testing.T) {
	dir := t.TempDir()
	a, err := app.Open(context.Background(), testConfig(t, dir), logging.New(io.Discard, slog.LevelInfo), app.ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	info, err := os.Stat(filepath.Join(dir, "keys", "k1.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key permissions %v", info.Mode().Perm())
	}
	if err := os.Chmod(filepath.Join(dir, "keys", "k1.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if _, err := app.Open(context.Background(), testConfig(t, dir), logging.New(io.Discard, slog.LevelInfo), app.ModeServe); err == nil {
		t.Fatal("a world-readable backup key must be refused")
	}
}
