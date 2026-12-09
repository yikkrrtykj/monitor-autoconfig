package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/app"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/archive"
)

type archiveCmdOpts struct {
	PromDataDir     string
	RequireComplete bool
	PromBin         string
}

// archiveCommand runs archive-create, archive-verify, archive-restore-drill
// and archive-list (V2.0-E E4 / E-R04). Every result is audited; none of them
// deletes or changes Workspace history.
func archiveCommand(ctx context.Context, a *app.App, command, ws, id, target string, opt archiveCmdOpts, stdout io.Writer) error {
	now := time.Now()
	audit := func(action, object string, err error, detail map[string]any) {
		result := "success"
		if err != nil {
			result = "failure"
			if detail == nil {
				detail = map[string]any{}
			}
			detail["error"] = err.Error()
		}
		_ = a.Auth.Audit(ctx, "cli", ws, action, object, result, detail)
	}
	switch command {
	case "archive-create":
		if ws == "" {
			return errors.New("-workspace is required")
		}
		m, path, err := archive.Create(ctx, a.Store, a.Keys, ws, filepath.Join(a.Config.DataDir, "archives"), archive.Options{
			Actor:             "cli",
			Now:               now,
			DeployMode:        a.Config.EffectiveDeployMode(),
			PrometheusURL:     a.Config.PrometheusURL,
			PrometheusDataDir: opt.PromDataDir,
			RequireComplete:   opt.RequireComplete,
		})
		if err == nil {
			err = archive.Register(ctx, a.Store, m, path)
		}
		audit("workspace.archive.create", m.ArchiveID, err, map[string]any{"generation": m.LifecycleGeneration, "completeness": m.Completeness, "metrics_included": m.Components.Metrics.Included})
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(map[string]any{"path": path, "manifest": m})
	case "archive-list":
		list, err := archive.List(ctx, a.Store, ws)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(map[string]any{"archives": list})
	case "archive-verify", "archive-restore-drill":
		rec, err := archive.Lookup(ctx, a.Store, id)
		if err != nil {
			return err
		}
		ws = rec.WorkspaceID
		if err := archive.CheckRegistered(rec, rec.Path); err != nil {
			audit("workspace.archive.verify", id, err, nil)
			return err
		}
		if command == "archive-verify" {
			rep, err := archive.Verify(rec.Path, a.Keys, nil)
			if err == nil {
				err = archive.MarkVerified(ctx, a.Store, id, now)
			}
			audit("workspace.archive.verify", id, err, nil)
			if err != nil {
				return err
			}
			return json.NewEncoder(stdout).Encode(rep)
		}
		if target == "" {
			return errors.New("-target is required (a new database path)")
		}
		res, err := archive.RestoreDrillWithOptions(ctx, rec.Path, a.Keys, target, archive.DrillOptions{
			PrometheusBin: opt.PromBin,
		})
		if !errors.Is(err, archive.ErrTargetExist) {
			if merr := archive.MarkDrill(ctx, a.Store, id, err == nil, now); err == nil {
				err = merr
			}
			if err == nil {
				err = archive.MarkVerified(ctx, a.Store, id, now)
			}
		}
		audit("workspace.archive.restore_drill", id, err, map[string]any{"target": target, "completeness": res.Completeness, "metrics_restored": res.MetricsRestored})
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(res)
	}
	return errors.New("unknown archive command")
}
