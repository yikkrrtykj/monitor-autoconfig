// Command monitor is the Monitor V2 modular monolith (V2.0-A isolated
// runtime). It listens only on loopback and never contacts production
// collection sources.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: monitor <command> [flags]

commands:
  serve            run the HTTP API (loopback only)
  migrate          apply schema migrations and print the schema version
  user-create      create a user (password read from stdin)
  user-grant       grant admin, or operator/viewer on a workspace
  workspace-create create an empty workspace with V2 defaults
  import-v1        import V1 event-config (+ DNS state) into a new workspace
  load-fixture     load a synthetic fixture into a new workspace
  backup-create    write an authenticated, verified SQLite backup
  backup-verify    verify a backup directory
  backup-restore   restore a backup to a new database path
  version          print the version`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, command string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if command == "version" {
		fmt.Fprintln(stdout, version)
		return nil
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to the JSON config file")
	username := fs.String("username", "", "username")
	role := fs.String("role", "", "admin, operator or viewer")
	wsID := fs.String("workspace", "", "workspace id")
	name := fs.String("name", "", "workspace name")
	eventConfig := fs.String("event-config", "", "V1 event-config.yml (read-only)")
	dnsState := fs.String("dns-state", "", "V1 custom-ping-dns.json (optional, read-only)")
	fixture := fs.String("file", "", "fixture JSON")
	dir := fs.String("dir", "", "backup directory")
	target := fs.String("target", "", "restore target database path (must not exist)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath, os.Getenv)
	if err != nil {
		return err
	}
	level, _ := logging.ParseLevel(cfg.LogLevel)
	logger := logging.New(stderr, level)

	mode, known := commandModes[command]
	if !known {
		fmt.Fprintln(stderr, usage)
		return fmt.Errorf("unknown command %q", command)
	}
	switch command {
	case "backup-verify", "backup-restore":
		a, err := app.Open(ctx, cfg, logger, mode)
		if err != nil {
			return err
		}
		defer a.Close()
		if *dir == "" {
			return errors.New("-dir is required")
		}
		var manifest storage.BackupManifest
		if command == "backup-verify" {
			manifest, err = storage.VerifyBackup(ctx, *dir, a.Keys, a.Store.MaxBackupBytes(), cfg.BackupDir())
		} else {
			if *target == "" {
				return errors.New("-target is required")
			}
			manifest, err = storage.RestoreIsolated(ctx, *dir, *target, a.Keys, a.Store.MaxBackupBytes(), cfg.BackupDir())
		}
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		_ = a.Auth.Audit(ctx, "cli", "", "instance."+strings.TrimPrefix(command, "backup-"), *dir, outcome, map[string]any{"target": *target})
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(manifest)
	}

	a, err := app.Open(ctx, cfg, logger, mode)
	if err != nil {
		return err
	}
	defer a.Close()
	switch command {
	case "serve":
		return a.Serve(ctx, nil)
	case "migrate":
		stats, err := a.Store.Stats(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "schema_version=%d\n", stats.SchemaVersion)
		return nil
	case "user-create":
		password, err := bufio.NewReader(io.LimitReader(stdin, 2048)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		id, err := a.Auth.CreateUser(ctx, "cli", *username, strings.TrimRight(password, "\r\n"))
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, id)
		return nil
	case "user-grant":
		var id string
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT id FROM principals WHERE kind='user' AND username=?`, strings.ToLower(*username)).Scan(&id); err != nil {
			return fmt.Errorf("user %q not found", *username)
		}
		return a.Auth.Grant(ctx, "cli", id, auth.Role(*role), *wsID)
	case "workspace-create":
		ws, err := a.Workspaces.Create(ctx, *wsID, *name, workspaceDefaults(), "cli", "cli", time.Now())
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(ws)
	case "import-v1":
		in := v1import.Inputs{}
		if in.EventConfig, err = readBounded(*eventConfig); err != nil {
			return err
		}
		if *dnsState != "" {
			if in.DNSState, err = readBounded(*dnsState); err != nil {
				return err
			}
		}
		plan, err := v1import.BuildPlan(in)
		if err != nil {
			return err
		}
		runID, err := v1import.Apply(ctx, a.Store, *wsID, *name, "cli", plan, time.Now())
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(map[string]any{"import_run": runID, "issues": plan.Issues, "wireless": plan.Wireless})
	case "load-fixture":
		raw, err := readBounded(*fixture)
		if err != nil {
			return err
		}
		id, err := a.LoadFixture(ctx, raw, time.Now())
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, id)
		return nil
	case "backup-create":
		manifest, path, err := a.Store.Backup(ctx, cfg.BackupDir(), a.Keys, time.Now())
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		_ = a.Auth.Audit(ctx, "cli", "", "instance.backup.create", path, outcome, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(map[string]any{"path": path, "manifest": manifest})
	}
	fmt.Fprintln(stderr, usage)
	return fmt.Errorf("unknown command %q", command)
}

// commandModes decides data directory ownership per command (R-01). Only
// serve and migrate may create or migrate the database; every other command
// runs alongside a server on the current schema. Ownership is taken before
// any side effect.
var commandModes = map[string]app.Mode{
	"serve":            app.ModeServe,
	"migrate":          app.ModeMigrate,
	"user-create":      app.ModeOnline,
	"user-grant":       app.ModeOnline,
	"workspace-create": app.ModeOnline,
	"import-v1":        app.ModeOnline,
	"load-fixture":     app.ModeOnline,
	"backup-create":    app.ModeOnline,
	"backup-verify":    app.ModeOnline,
	"backup-restore":   app.ModeOnline,
}

func readBounded(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("input file is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, v1import.MaxInputBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > v1import.MaxInputBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, v1import.MaxInputBytes)
	}
	return raw, nil
}

func workspaceDefaults() workspace.Settings { return workspace.DefaultSettings() }
