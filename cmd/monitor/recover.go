package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/recoverylog"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

// recoverTestHook, set only by tests, is called at "started" (after the
// started record, before any work) and "committed" (after the operation
// succeeded, before the finished record).
var recoverTestHook func(stage string)

// recoverCommand runs backup-verify and backup-restore without the active
// database (R-07): they must work when it is missing, corrupt or on an
// older schema. They use only existing backup keys (never created or
// rotated, also not by the supplementary audit) and the backup directory
// lock. Each run writes a started record before doing anything (no record,
// no run) and a finished record afterwards; a run whose finished record is
// missing is reported by recovery-status and is never repeated
// automatically.
func recoverCommand(ctx context.Context, command string, cfg config.Config, logger *slog.Logger, dir, target, mode string, stdout, stderr io.Writer) error {
	if dir == "" {
		return errors.New("-dir is required")
	}
	logDir := cfg.RecoveryDir()
	if prior, err := recoverylog.Verify(logDir); err == nil {
		for _, u := range recoverylog.Unfinished(prior) {
			fmt.Fprintf(stderr, "warning: earlier %s %s (target %q) has no finished record; check it with recovery-status\n", u.Command, u.OpID, u.Target)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("recovery log does not verify (%w); not running %s", err, command)
	}
	opID, err := newOpID()
	if err != nil {
		return err
	}
	rec := recoverylog.Record{OpID: opID, Phase: recoverylog.PhaseStarted, Command: command, BackupDir: dir, Target: target}
	if err := recoverylog.Append(ctx, logDir, rec); err != nil {
		return fmt.Errorf("recovery log not writable; %s not started: %w", command, err)
	}
	if recoverTestHook != nil {
		recoverTestHook("started")
	}
	result, opErr := runRecovery(ctx, command, cfg, dir, target, mode, &rec)
	if opErr == nil && recoverTestHook != nil {
		recoverTestHook("committed")
	}
	rec.Phase, rec.At, rec.Outcome = recoverylog.PhaseFinished, "", "success"
	if opErr != nil {
		rec.Outcome, rec.Error = "failure", opErr.Error()
	}
	rec.Audit = auditRecovery(ctx, cfg, &rec)
	if logErr := recoverylog.Append(ctx, logDir, rec); logErr != nil {
		logger.Error("final recovery record not written", "op_id", opID, "error", logErr.Error())
		if opErr == nil {
			// The operation is committed; it must not be repeated.
			return fmt.Errorf("%s %s completed (target %q) but its finished record could not be written: %w; do not rerun, see recovery-status", command, opID, target, logErr)
		}
	}
	if opErr != nil {
		return opErr
	}
	result["op_id"] = opID
	return json.NewEncoder(stdout).Encode(result)
}

func newOpID() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return "rec_" + hex.EncodeToString(raw), nil
}

func runRecovery(ctx context.Context, command string, cfg config.Config, dir, target, mode string, rec *recoverylog.Record) (map[string]any, error) {
	keys, err := backupkey.OpenExisting(cfg.KeyDir(), cfg.RevokedBackupKeys)
	if err != nil {
		return nil, err
	}
	if command == "backup-verify" {
		m, how, err := storage.VerifyBackupMode(ctx, dir, keys, cfg.BackupMaxBytes, cfg.BackupDir(), mode)
		rec.BackupID, rec.PlainSHA256, rec.KeyID, rec.Verification = m.ID, m.PlainSHA256, m.KeyID, how
		if err != nil {
			return nil, err
		}
		return map[string]any{"manifest": m, "verification": how}, nil
	}
	if target == "" {
		return nil, errors.New("-target is required")
	}
	guard := func(path string) error { return refuseReservedTarget(cfg, dir, path) }
	m, err := storage.RestoreIsolated(ctx, dir, target, keys, cfg.BackupMaxBytes, cfg.BackupDir(), guard)
	rec.BackupID, rec.PlainSHA256, rec.KeyID, rec.Verification = m.ID, m.PlainSHA256, m.KeyID, "streaming_authenticated+database_check_on_disk"
	if err != nil {
		return nil, err
	}
	return map[string]any{"manifest": m, "target": target,
		"note": "restored to an isolated path; promoting it to the active database is a separate, authorised step"}, nil
}

// resolve returns path with every existing ancestor's symlinks resolved;
// components that do not exist yet are appended unchanged.
func resolve(path string) (string, error) {
	path = filepath.Clean(path)
	var rest []string
	cur := path
	for {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(rest) - 1; i >= 0; i-- {
				real = filepath.Join(real, rest[i])
			}
			return real, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path, nil
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

// hasDotDot reports whether the uncleaned path has a standalone ".."
// component.
func hasDotDot(path string) bool {
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." {
			return true
		}
	}
	return false
}

func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// refuseReservedTarget keeps a restore away from every path the program
// reserves, also through symlinked or bind-mounted aliases: the whole data
// directory (active database and its -wal/-shm/-journal, keys, backups,
// recovery log, lock files) and the backup being restored. It is checked
// before the restore and again right before the target is linked.
func refuseReservedTarget(cfg config.Config, backupDir, target string) error {
	if !filepath.IsAbs(target) {
		return errors.New("restore target must be absolute")
	}
	if strings.ContainsAny(target, "?#%") {
		return errors.New("restore target must not contain ?, # or %")
	}
	// Checked on the raw target: resolve cleans lexically, which would drop
	// "link/.." while the kernel follows link first and then "..".
	if hasDotDot(target) {
		return errors.New("restore target must not contain .. path components")
	}
	realTarget, err := resolve(target)
	if err != nil {
		return fmt.Errorf("resolve restore target: %w", err)
	}
	reserved := []struct{ path, what string }{
		{cfg.DataDir, "the data directory (active database, keys, backups, recovery log, locks)"},
		{backupDir, "the backup being restored"},
	}
	for _, r := range reserved {
		realDir, err := resolve(r.path)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", r.what, err)
		}
		if within(realTarget, realDir) {
			return fmt.Errorf("restore target must not be inside %s; restore to an isolated path and promote it separately", r.what)
		}
		// Same directory under another name (bind mount): compare the
		// existing ancestors of the target with the reserved directory.
		dirInfo, err := os.Stat(realDir)
		if err != nil {
			continue
		}
		for cur := filepath.Dir(realTarget); ; cur = filepath.Dir(cur) {
			if info, err := os.Stat(cur); err == nil && os.SameFile(info, dirInfo) {
				return fmt.Errorf("restore target must not be inside %s (reached through another path)", r.what)
			}
			if filepath.Dir(cur) == cur {
				break
			}
		}
	}
	return nil
}

// auditRecovery writes the audit row when the active database is usable,
// without opening the backup keyring, and otherwise reports why not (the
// recovery log is the record then).
func auditRecovery(ctx context.Context, cfg config.Config, rec *recoverylog.Record) string {
	app.OwnershipWait = 2 * time.Second
	svc, closeAudit, err := app.OpenRecoveryAudit(ctx, cfg)
	if err != nil {
		return "unavailable: " + err.Error()
	}
	defer closeAudit()
	result := "success"
	if rec.Outcome != "success" {
		result = "failure"
	}
	action := "instance." + strings.TrimPrefix(rec.Command, "backup-")
	if err := svc.Audit(ctx, "cli", "", action, rec.BackupDir, result, map[string]any{
		"target": rec.Target, "backup_id": rec.BackupID, "verification": rec.Verification, "op_id": rec.OpID}); err != nil {
		return "failed: " + err.Error()
	}
	return "written"
}

// recoveryStatus prints the recovery log's chain state and every operation
// without a finished record, with whether its restore target exists.
func recoveryStatus(cfg config.Config, stdout io.Writer) error {
	records, err := recoverylog.Verify(cfg.RecoveryDir())
	if errors.Is(err, os.ErrNotExist) {
		return json.NewEncoder(stdout).Encode(map[string]any{"records": 0, "unfinished": []any{}})
	}
	if err != nil {
		return err
	}
	unfinished := []map[string]any{}
	for _, u := range recoverylog.Unfinished(records) {
		entry := map[string]any{"op_id": u.OpID, "command": u.Command, "started_at": u.At, "backup_dir": u.BackupDir, "target": u.Target}
		if u.Target != "" {
			_, statErr := os.Lstat(u.Target)
			entry["target_exists"] = statErr == nil
		}
		unfinished = append(unfinished, entry)
	}
	return json.NewEncoder(stdout).Encode(map[string]any{"records": len(records), "chain": "ok", "unfinished": unfinished})
}
