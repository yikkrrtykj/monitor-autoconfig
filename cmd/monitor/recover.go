package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/recoverylog"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

// recoverCommand runs backup-verify and backup-restore without the active
// database (R-07): they must work when it is missing, corrupt or on an
// older schema. They use only the existing backup keys (never created or
// rotated here) and the backup directory lock. The result is always
// recorded in the recovery log; the audit log in the active database is
// written in addition when that database is usable.
func recoverCommand(ctx context.Context, command string, cfg config.Config, logger *slog.Logger, dir, target, mode string, stdout io.Writer) error {
	if dir == "" {
		return errors.New("-dir is required")
	}
	rec := recoverylog.Record{Command: command, BackupDir: dir, Target: target}
	result, err := runRecovery(ctx, command, cfg, dir, target, mode, &rec)
	rec.Outcome = "success"
	if err != nil {
		rec.Outcome, rec.Error = "failure", err.Error()
	}
	rec.Audit = auditRecovery(ctx, cfg, logger, &rec)
	if logErr := recoverylog.Append(ctx, cfg.RecoveryDir(), rec); logErr != nil {
		// The operation's result stands; the missing record is reported.
		logger.Error("recovery log not written", "error", logErr.Error())
		if err == nil {
			return fmt.Errorf("%s succeeded but the recovery log could not be written: %w", command, logErr)
		}
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(result)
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
	if err := refuseActivePaths(cfg, target); err != nil {
		return nil, err
	}
	m, err := storage.RestoreIsolated(ctx, dir, target, keys, cfg.BackupMaxBytes, cfg.BackupDir())
	rec.BackupID, rec.PlainSHA256, rec.KeyID, rec.Verification = m.ID, m.PlainSHA256, m.KeyID, "streaming_authenticated+database_check_on_disk"
	if err != nil {
		return nil, err
	}
	return map[string]any{"manifest": m, "target": target,
		"note": "restored to an isolated path; promoting it to the active database is a separate, authorised step"}, nil
}

// refuseActivePaths keeps a restore away from the active database files,
// even when they are missing (restore never creates the active database).
func refuseActivePaths(cfg config.Config, target string) error {
	if !filepath.IsAbs(target) {
		return errors.New("restore target must be absolute")
	}
	clean := filepath.Clean(target)
	active := filepath.Clean(cfg.DatabasePath())
	for _, p := range []string{active, active + "-wal", active + "-shm", active + "-journal"} {
		if clean == p {
			return errors.New("restore target must not be the active database path; restore to an isolated path and promote it separately")
		}
	}
	if strings.HasPrefix(clean, filepath.Clean(cfg.KeyDir())+string(filepath.Separator)) {
		return errors.New("restore target must not be inside the key directory")
	}
	return nil
}

// auditRecovery writes the audit row when the active database is usable,
// and otherwise reports why not (the recovery log is the record then).
func auditRecovery(ctx context.Context, cfg config.Config, logger *slog.Logger, rec *recoverylog.Record) string {
	app.OwnershipWait = 2 * time.Second
	a, err := app.Open(ctx, cfg, logger, app.ModeOnline)
	if err != nil {
		return "unavailable: " + err.Error()
	}
	defer a.Close()
	result := "success"
	if rec.Outcome != "success" {
		result = "failure"
	}
	action := "instance." + strings.TrimPrefix(rec.Command, "backup-")
	if err := a.Auth.Audit(ctx, "cli", "", action, rec.BackupDir, result, map[string]any{
		"target": rec.Target, "backup_id": rec.BackupID, "verification": rec.Verification}); err != nil {
		return "failed: " + err.Error()
	}
	return "written"
}
