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
	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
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
  schema-check     inspect database schema read-only without modifying files
  user-create      create a user (password read from stdin)
  user-grant       grant admin, or operator/viewer on a workspace
  workspace-create create an empty workspace with V2 defaults
  import-v1        import V1 event-config (+ DNS state) into a new workspace
  load-fixture     load a synthetic fixture into a new workspace
  user-revoke      revoke admin, or operator/viewer on a workspace
  review-list      list identity reviews of a workspace (-state pending|resolved)
  review-show      show one review with its evidence and candidates
  review-resolve   decide a review as a named user (-actor; rights checked)
  wal-status       show WAL size and maintenance state of the database
  observe          deliver one observation envelope through the intake contract
  backup-create    write an authenticated, verified SQLite backup
  backup-verify    verify a backup directory
  backup-restore   restore a backup to a new database path
  import-v1-incidents  import the V1 incident store read-only (-workspace -file)
  archive-create   archive one non-active Workspace (-workspace)
  archive-list     list the archives of a Workspace (-workspace)
  archive-verify   verify a registered archive (-id)
  archive-restore-drill  restore an archive into a new isolated database (-id -target)
  recovery-status  show recovery operations without a finished record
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
	allowMissing := fs.Bool("allow-missing", false, "schema-check: succeed when database file does not exist")
	username := fs.String("username", "", "username")
	role := fs.String("role", "", "admin, operator or viewer")
	wsID := fs.String("workspace", "", "workspace id")
	name := fs.String("name", "", "workspace name")
	eventConfig := fs.String("event-config", "", "V1 event-config.yml (read-only)")
	dnsState := fs.String("dns-state", "", "V1 custom-ping-dns.json (optional, read-only)")
	fixture := fs.String("file", "", "fixture JSON")
	dir := fs.String("dir", "", "backup directory")
	target := fs.String("target", "", "restore target database path (must not exist)")
	verifyMode := fs.String("mode", "auto", "backup-verify: auto, stream or deep")
	reviewID := fs.String("id", "", "review id or archive id")
	state := fs.String("state", "", "review state filter: pending or resolved")
	decision := fs.String("decision", "", "confirmed_same, confirmed_replacement, kept_separate or evidence_rejected")
	revision := fs.Int64("revision", 0, "review revision the decision is based on")
	targetDevice := fs.String("target-device", "", "candidate device id")
	targetPort := fs.String("target-port", "", "candidate port id")
	requestKey := fs.String("request-key", "", "idempotency key (8-128 characters)")
	actor := fs.String("actor", "", "username the decision is made as")
	promDataDir := fs.String("prom-data-dir", "", "archive-create: Standalone Prometheus data directory containing TSDB snapshots")
	requireComplete := fs.Bool("require-complete", false, "archive-create: fail unless Standalone TSDB snapshot can be included")
	promBin := fs.String("prom-bin", "", "archive-restore-drill: optional prometheus binary path to verify restored TSDB queries")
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
	case "schema-check":
		st, err := storage.InspectSchema(ctx, cfg.DatabasePath())
		if err != nil {
			return err
		}
		if err := json.NewEncoder(stdout).Encode(st); err != nil {
			return err
		}
		if !st.Exists {
			if *allowMissing {
				return nil
			}
			return fmt.Errorf("database %s does not exist", st.Path)
		}
		if st.SchemaTooNew {
			return apperr.New(apperr.CodeSchemaTooNew, fmt.Sprintf("database schema %d is newer than binary schema %d", st.SchemaVersion, st.BinarySchema))
		}
		return nil
	case "backup-verify", "backup-restore":
		return recoverCommand(ctx, command, cfg, logger, *dir, *target, *verifyMode, stdout, stderr)
	case "recovery-status":
		return recoveryStatus(cfg, stdout)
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
	case "user-revoke":
		id, err := a.Auth.UserByName(ctx, strings.ToLower(*username))
		if err != nil {
			return err
		}
		return a.Auth.Revoke(ctx, "cli", id, auth.Role(*role), *wsID)
	case "review-list":
		return reviewList(ctx, a, *wsID, *state, stdout)
	case "review-show":
		detail, err := a.Inventory.Review(ctx, *wsID, *reviewID)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(detail)
	case "review-resolve":
		if *actor == "" {
			return errors.New("-actor is required: decisions are made as a named user whose rights are checked")
		}
		principal, err := a.Auth.UserByName(ctx, strings.ToLower(*actor))
		if err != nil {
			return err
		}
		result, err := a.Inventory.ResolveReview(ctx, *wsID, *reviewID, inventory.ResolveRequest{Decision: *decision, ExpectedRevision: *revision,
			TargetDeviceID: *targetDevice, TargetPortID: *targetPort, RequestKey: *requestKey}, a.Auth.TrustedGuard(principal, auth.ActionReviewResolve))
		if err != nil {
			if apperr.As(err).Code == apperr.CodeForbidden {
				_ = a.Auth.AuditDenied(ctx, principal, *wsID, string(auth.ActionReviewResolve), "cli review-resolve", "rights checked in the decision transaction")
				_ = a.Auth.FlushAudit(ctx)
			}
			return err
		}
		return json.NewEncoder(stdout).Encode(result)
	case "observe":
		raw, err := readBounded(*fixture)
		if err != nil {
			return err
		}
		var env intake.Envelope
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&env); err != nil {
			return fmt.Errorf("observation envelope: %w", err)
		}
		result, err := intake.New(a.Inventory, intake.DefaultPolicy(), nil).Submit(ctx, env)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(result)
	case "wal-status":
		status, err := a.Store.WALStatus(ctx)
		if err != nil {
			return err
		}
		// Maintenance runs inside serve; this process reports the
		// configured policy and the current file sizes.
		status.Policy = a.WALPolicy()
		return json.NewEncoder(stdout).Encode(status)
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
	case "import-v1-incidents":
		// The V1 incident store is read only; nothing is written back.
		raw, err := readLimited(*fixture, v1import.MaxIncidentFileBytes)
		if err != nil {
			return err
		}
		rep, err := v1import.ImportIncidents(ctx, a.Store, *wsID, "cli", raw, time.Now())
		outcome := "success"
		if err != nil {
			outcome = "failure"
		}
		_ = a.Auth.Audit(ctx, "cli", *wsID, "workspace.v1_incidents.import", rep.SourceSHA256, outcome,
			map[string]any{"read": rep.Read, "imported": rep.Imported, "new_versions": rep.Versions, "unchanged": rep.Unchanged})
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(rep)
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
	case "archive-create", "archive-verify", "archive-restore-drill", "archive-list":
		return archiveCommand(ctx, a, command, *wsID, *reviewID, *target, archiveCmdOpts{
			PromDataDir:     *promDataDir,
			RequireComplete: *requireComplete,
			PromBin:         *promBin,
		}, stdout)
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
	"serve":               app.ModeServe,
	"migrate":             app.ModeMigrate,
	"user-create":         app.ModeOnline,
	"user-grant":          app.ModeOnline,
	"user-revoke":         app.ModeOnline,
	"review-list":         app.ModeOnline,
	"review-show":         app.ModeOnline,
	"review-resolve":      app.ModeOnline,
	"wal-status":          app.ModeOnline,
	"observe":             app.ModeOnline,
	"workspace-create":    app.ModeOnline,
	"import-v1":           app.ModeOnline,
	"import-v1-incidents": app.ModeOnline,
	"load-fixture":        app.ModeOnline,
	"backup-create":       app.ModeOnline,
	// Workspace archives (E4) run alongside a server; the restore drill
	// writes only a new isolated database.
	"archive-create":        app.ModeOnline,
	"archive-verify":        app.ModeOnline,
	"archive-restore-drill": app.ModeOnline,
	"archive-list":          app.ModeOnline,
	// Recovery commands do not open the active database at all (R-07);
	// they are listed only so that the command is known.
	"schema-check":    0,
	"backup-verify":   0,
	"backup-restore":  0,
	"recovery-status": 0,
}

func readBounded(path string) ([]byte, error) {
	return readLimited(path, v1import.MaxInputBytes)
}

func readLimited(path string, max int) ([]byte, error) {
	if path == "" {
		return nil, errors.New("input file is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > max {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, max)
	}
	return raw, nil
}

func workspaceDefaults() workspace.Settings { return workspace.DefaultSettings() }

// reviewList prints every review of a workspace, page by page (bounded by
// the page size; the number of reviews is bounded by MaxPendingReviews).
func reviewList(ctx context.Context, a *app.App, ws, state string, stdout io.Writer) error {
	all := []inventory.ReviewView{}
	page := inventory.Page{Limit: inventory.MaxPageSize}
	for {
		items, next, err := a.Inventory.ReviewsPage(ctx, ws, state, page)
		if err != nil {
			return err
		}
		all = append(all, items...)
		if next == "" {
			return json.NewEncoder(stdout).Encode(all)
		}
		page.After = next
	}
}
