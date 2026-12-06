package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestMigration0014UpgradesFrom13AndBackfillsEndpointWindows(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v13.db")
	if err := CreateAtVersion(ctx, path, 13); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	ts1 := "2026-12-06T10:00:00.250000000Z"
	ts2 := "2026-12-06T10:05:00.500000000Z"
	id1 := "11111111-1111-4111-8111-111111111111"
	id2 := "22222222-2222-4222-8222-222222222222"
	id3 := "33333333-3333-4333-8333-333333333333"
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w', 'w', 'live', 'active', '` + ts1 + `')`,
		`INSERT INTO custom_ping_targets (workspace_id, id, name, grp, kind, address, private_cidrs, enabled, revision, endpoint_revision, created_at, updated_at)
		 VALUES ('w', '` + id1 + `', 'enabled-v4', 'Remote', 'ipv4', '192.0.2.10', '[]', 1, 2, 2, '` + ts1 + `', '` + ts2 + `')`,
		`INSERT INTO custom_ping_targets (workspace_id, id, name, grp, kind, address, private_cidrs, enabled, revision, endpoint_revision, created_at, updated_at)
		 VALUES ('w', '` + id2 + `', 'disabled-v4', 'Server', 'ipv4', '192.0.2.11', '[]', 0, 1, 1, '` + ts1 + `', '` + ts2 + `')`,
		`INSERT INTO custom_ping_targets (workspace_id, id, name, grp, kind, address, private_cidrs, enabled, revision, endpoint_revision, created_at, updated_at)
		 VALUES ('w', '` + id3 + `', 'renamed-v4', 'Other', 'ipv4', '192.0.2.12', '[]', 1, 2, 1, '` + ts1 + `', '` + ts2 + `')`,
	} {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	all, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigrations(ctx, raw, all, time.Now); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 12, 6, 10, 0, 0, 250000000, time.UTC)
	t2 := time.Date(2026, 12, 6, 10, 5, 0, 500000000, time.UTC)
	createdUnix := float64(t1.Unix()) + float64(t1.Nanosecond())/1e9
	updatedUnix := float64(t2.Unix()) + float64(t2.Nanosecond())/1e9
	near := func(a, b float64) bool {
		d := a - b
		if d < 0 {
			d = -d
		}
		return d <= 1e-6
	}
	var ended1 sql.NullFloat64
	var start1, snb1 float64
	if err := raw.QueryRowContext(ctx, `SELECT started_at, ended_at, sample_not_before FROM custom_ping_endpoint_windows WHERE workspace_id='w' AND target_id=?`, id1).
		Scan(&start1, &ended1, &snb1); err != nil {
		t.Fatal(err)
	}
	if ended1.Valid || !near(start1, updatedUnix) || !near(snb1, updatedUnix) {
		t.Fatalf("endpoint_revision>1 backfill unexpected: start=%v snb=%v want=%v ended=%v", start1, snb1, updatedUnix, ended1)
	}
	var start2 float64
	var ended2 sql.NullFloat64
	if err := raw.QueryRowContext(ctx, `SELECT started_at, ended_at FROM custom_ping_endpoint_windows WHERE workspace_id='w' AND target_id=?`, id2).
		Scan(&start2, &ended2); err != nil {
		t.Fatal(err)
	}
	if !ended2.Valid || !near(start2, createdUnix) || !near(ended2.Float64, updatedUnix) {
		t.Fatalf("disabled backfill unexpected: start=%v wantStart=%v ended=%v wantEnd=%v", start2, createdUnix, ended2, updatedUnix)
	}
	var start3, snb3 float64
	var ended3 sql.NullFloat64
	if err := raw.QueryRowContext(ctx, `SELECT started_at, ended_at, sample_not_before FROM custom_ping_endpoint_windows WHERE workspace_id='w' AND target_id=?`, id3).
		Scan(&start3, &ended3, &snb3); err != nil {
		t.Fatal(err)
	}
	if ended3.Valid || !near(start3, createdUnix) || !near(snb3, createdUnix) {
		t.Fatalf("renamed-only backfill unexpected: start=%v snb=%v want=%v ended=%v", start3, snb3, createdUnix, ended3)
	}
	// Deleting custom_ping_targets must retain endpoint history windows.
	if _, err := raw.ExecContext(ctx, `DELETE FROM custom_ping_targets WHERE workspace_id='w' AND id=?`, id1); err != nil {
		t.Fatal(err)
	}
	if n := count(t, raw, `SELECT count(*) FROM custom_ping_endpoint_windows WHERE workspace_id='w' AND target_id='`+id1+`'`); n != 1 {
		t.Fatalf("endpoint history deleted with target: %d", n)
	}
	if err := integrityCheck(ctx, raw); err != nil {
		t.Fatal(err)
	}
}
