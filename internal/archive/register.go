package archive

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Record is one row of the archive register.
type Record struct {
	ID                  string  `json:"id"`
	WorkspaceID         string  `json:"workspace_id"`
	Path                string  `json:"path"`
	LifecycleGeneration int64   `json:"lifecycle_generation"`
	LifecycleState      string  `json:"lifecycle_state"`
	Completeness        string  `json:"completeness"`
	MetricsIncluded     bool    `json:"metrics_included"`
	ManifestSHA256      string  `json:"manifest_sha256"`
	Rows                int64   `json:"rows"`
	CreatedAt           string  `json:"created_at"`
	CreatedBy           string  `json:"created_by"`
	VerifiedAt          *string `json:"verified_at"`
	DrillAt             *string `json:"drill_at"`
	DrillOutcome        *string `json:"drill_outcome"`
}

// Register records a created archive.
func Register(ctx context.Context, store *storage.Store, m Manifest, path string) error {
	sum, err := fileSum(filepath.Join(path, ManifestFile))
	if err != nil {
		return err
	}
	var rows int64
	for _, t := range m.Tables {
		rows += t.Rows
	}
	completeness := m.Completeness
	if completeness == "" {
		completeness = CompletenessPartial
	}
	metricsFlag := 0
	if m.Components.Metrics.Included {
		metricsFlag = 1
	}
	return store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO workspace_archives (id, workspace_id, path, lifecycle_generation, lifecycle_state, completeness, metrics_included, manifest_sha256, rows, created_at, created_by)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, m.ArchiveID, m.WorkspaceID, path, m.LifecycleGeneration, m.LifecycleState, completeness, metricsFlag, sum, rows, m.CreatedAt, m.CreatedBy)
		return err
	})
}

// MarkVerified records a successful verification of the archive id.
func MarkVerified(ctx context.Context, store *storage.Store, id string, now time.Time) error {
	return store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_archives SET verified_at=? WHERE id=?`, timefmt.Format(now), id)
		return err
	})
}

// MarkDrill records the outcome of a restore drill of the archive id.
func MarkDrill(ctx context.Context, store *storage.Store, id string, passed bool, now time.Time) error {
	outcome := "failed"
	if passed {
		outcome = "passed"
	}
	return store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_archives SET drill_at=?, drill_outcome=? WHERE id=?`, timefmt.Format(now), outcome, id)
		return err
	})
}

// List returns the archives of ws, newest first.
func List(ctx context.Context, store *storage.Store, ws string) ([]Record, error) {
	var out []Record
	err := store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, workspace_id, path, lifecycle_generation, lifecycle_state, completeness, metrics_included, manifest_sha256, rows, created_at, created_by, verified_at, drill_at, drill_outcome
			FROM workspace_archives WHERE workspace_id=? ORDER BY created_at DESC, id DESC LIMIT 100`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r Record
			var metricsInt int
			if err := rows.Scan(&r.ID, &r.WorkspaceID, &r.Path, &r.LifecycleGeneration, &r.LifecycleState, &r.Completeness, &metricsInt, &r.ManifestSHA256, &r.Rows, &r.CreatedAt, &r.CreatedBy, &r.VerifiedAt, &r.DrillAt, &r.DrillOutcome); err != nil {
				return err
			}
			r.MetricsIncluded = metricsInt != 0
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// Lookup returns one archive record.
func Lookup(ctx context.Context, store *storage.Store, id string) (Record, error) {
	var r Record
	err := store.Read(ctx, func(tx *sql.Tx) error {
		var metricsInt int
		err := tx.QueryRowContext(ctx, `SELECT id, workspace_id, path, lifecycle_generation, lifecycle_state, completeness, metrics_included, manifest_sha256, rows, created_at, created_by, verified_at, drill_at, drill_outcome
			FROM workspace_archives WHERE id=?`, id).Scan(&r.ID, &r.WorkspaceID, &r.Path, &r.LifecycleGeneration, &r.LifecycleState, &r.Completeness, &metricsInt, &r.ManifestSHA256, &r.Rows, &r.CreatedAt, &r.CreatedBy, &r.VerifiedAt, &r.DrillAt, &r.DrillOutcome)
		r.MetricsIncluded = metricsInt != 0
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return r, errors.New("archive not registered")
	}
	return r, err
}

// CheckRegistered verifies that the manifest in dir is the registered one
// (same id and manifest digest), so a replaced archive never inherits a
// register row.
func CheckRegistered(r Record, dir string) error {
	sum, err := fileSum(filepath.Join(dir, ManifestFile))
	if err != nil {
		return err
	}
	if sum != r.ManifestSHA256 {
		return ErrIntegrity
	}
	return nil
}
