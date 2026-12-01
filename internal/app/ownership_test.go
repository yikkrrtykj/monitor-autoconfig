package app_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

const ownerChildEnv = "MONITOR_V2_OWNER_CHILD"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// TestOwnerChild is a helper process: it opens the data directory in the
// given mode, signals readiness and holds ownership until killed.
func TestOwnerChild(t *testing.T) {
	spec := os.Getenv(ownerChildEnv)
	if spec == "" {
		t.Skip("helper process for the ownership tests")
	}
	parts := strings.Split(spec, "|")
	mode, _ := strconv.Atoi(parts[0])
	cfg := config.Default()
	cfg.DataDir = parts[1]
	a, err := app.Open(context.Background(), cfg, quiet, app.Mode(mode))
	if err != nil {
		os.WriteFile(parts[2]+".err", []byte(err.Error()), 0o600)
		os.Exit(3)
	}
	defer a.Close()
	os.WriteFile(parts[2], nil, 0o600)
	time.Sleep(2 * time.Minute)
}

type child struct{ cmd *exec.Cmd }

func startOwner(t *testing.T, mode app.Mode, dir string) *child {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run", "^TestOwnerChild$", "-test.timeout", "3m")
	cmd.Env = append(os.Environ(), ownerChildEnv+"="+strconv.Itoa(int(mode))+"|"+dir+"|"+ready)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c := &child{cmd: cmd}
	t.Cleanup(c.kill)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			return c
		}
		if raw, err := os.ReadFile(ready + ".err"); err == nil {
			t.Fatalf("owner child failed: %s", raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("owner child never became ready")
	return nil
}

func (c *child) kill() {
	if c.cmd.ProcessState == nil {
		c.cmd.Process.Signal(syscall.SIGKILL)
		c.cmd.Wait()
	}
}

func schemaVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func cfgFor(dir string) config.Config {
	cfg := config.Default()
	cfg.DataDir = dir
	return cfg
}

// R-01: ownership is decided across processes before any side effect.
func TestSecondServerIsRefusedBeforeAnySideEffect(t *testing.T) {
	dir := t.TempDir()
	server := startOwner(t, app.ModeServe, dir)
	// Evidence a refused second server must not touch: an in-progress
	// backup staging directory and the key directory permissions.
	staging := filepath.Join(dir, "backups", ".staging-20260101T000000Z-0123abcd")
	os.MkdirAll(staging, 0o700)
	start := time.Now()
	_, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeServe)
	if !errors.Is(err, app.ErrServerRunning) {
		t.Fatalf("second server must be refused: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("second server must be refused immediately, not after waiting")
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatal("a refused server cleaned the backup directory")
	}
	// migrate is refused while the server shares the schema.
	app.OwnershipWait = 300 * time.Millisecond
	defer func() { app.OwnershipWait = 10 * time.Second }()
	if _, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeMigrate); err == nil || !strings.Contains(err.Error(), "stop the server") {
		t.Fatalf("migrate during serve must be refused: %v", err)
	}
	// Online maintenance runs alongside the server.
	online, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeOnline)
	if err != nil {
		t.Fatalf("online command alongside the server: %v", err)
	}
	if _, err := online.Auth.CreateUser(context.Background(), "test", "alice", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	online.Close()
	// The server crashes (SIGKILL): the kernel releases its locks and a new
	// server takes over; it may now clean the abandoned staging directory.
	server.kill()
	a, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeServe)
	if err != nil {
		t.Fatalf("new server after a crash: %v", err)
	}
	defer a.Close()
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the new owner must remove the abandoned staging directory")
	}
}

// Online commands never create or migrate the database; a running online
// command blocks a migration instead of being migrated underneath.
func TestOnlineCommandsNeverMigrate(t *testing.T) {
	dir := t.TempDir()
	if _, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeOnline); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("online command on a missing database must ask for migrate: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "monitor.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an online command created the database")
	}
	// Build a schema-2 database (an older binary's).
	path := filepath.Join(dir, "monitor.db")
	if err := storage.CreateAtVersion(context.Background(), path, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeOnline); err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("online command on an old schema must refuse: %v", err)
	}
	if v := schemaVersion(t, path); v != 2 {
		t.Fatalf("online command migrated the database to %d", v)
	}
	// migrate upgrades it; an online command holding the schema blocks the
	// next migration.
	m, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeMigrate)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	if v := schemaVersion(t, path); v != storage.LatestSchemaVersion() {
		t.Fatalf("migrate left schema %d", v)
	}
	holder := startOwner(t, app.ModeOnline, dir)
	app.OwnershipWait = 300 * time.Millisecond
	defer func() { app.OwnershipWait = 10 * time.Second }()
	if _, err := app.Open(context.Background(), cfgFor(dir), quiet, app.ModeMigrate); err == nil {
		t.Fatal("migrate must not run while an online command uses the schema")
	}
	holder.kill()
	m, err = app.Open(context.Background(), cfgFor(dir), quiet, app.ModeMigrate)
	if err != nil {
		t.Fatalf("migrate after the command ended: %v", err)
	}
	m.Close()
}
