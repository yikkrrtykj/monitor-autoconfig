package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// B0: migration 0007 rebuilds identity_reviews without losing or changing
// a row, keeps the lifecycle triggers, and adds the B0 tables and columns
// with neutral values for existing rows.
func TestMigration0007KeepsReviewsAndTriggers(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v6.db")
	if err := CreateAtVersion(ctx, path, 6); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	ts := "2026-11-01T08:00:00.000000000Z"
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w', 'w', 'live', 'active', '` + ts + `')`,
		`INSERT INTO principals (id, kind, username, password_hash, created_at) VALUES ('u', 'user', 'old-user', 'h', '` + ts + `')`,
		`INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type, evidence_key, first_seen, last_seen, occurrences)
		 VALUES ('w', 'r1', 'device', 'pending one', '["d1"]', '{"hostname":"a"}', 'pending', '` + ts + `', 'weak_only_match', 'k1', '` + ts + `', '` + ts + `', 3)`,
		`INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type, evidence_key, first_seen, last_seen, occurrences, resolution, resolved_by, resolved_at, resolution_audit_seq)
		 VALUES ('w', 'r2', 'port', 'resolved one', '["p1"]', '{}', 'resolved', '` + ts + `', 'port_kind_conflict', 'k2', '` + ts + `', '` + ts + `', 1, 'kept_separate', 'u', '` + ts + `', 7)`,
		`INSERT INTO device_observations (workspace_id, seq, observed_at, received_at, source, management_address, disposition, continuity, evidence, interface_count, review_id)
		 VALUES ('w', 1, '` + ts + `', '` + ts + `', 's', '192.0.2.1', 'isolated', 'none', '{}', 0, 'r1')`,
	} {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	before := reviewRows(t, raw)
	all, _ := Migrations()
	if err := applyMigrations(ctx, raw, all, time.Now); err != nil {
		t.Fatal(err)
	}
	after := reviewRows(t, raw)
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("rows %d -> %d", len(before), len(after))
	}
	for id, row := range before {
		if after[id] != row+"|1" {
			t.Fatalf("review %s changed: %q -> %q", id, row, after[id])
		}
	}
	var version, fingerprint, quality string
	if err := raw.QueryRowContext(ctx, `SELECT authz_version FROM principals WHERE id='u'`).Scan(&version); err != nil || version != "1" {
		t.Fatalf("authz_version: %s %v", version, err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT fingerprint, quality FROM device_observations WHERE seq=1`).Scan(&fingerprint, &quality); err != nil || fingerprint != "" || quality != "unspecified" {
		t.Fatalf("observation defaults: %q %q %v", fingerprint, quality, err)
	}
	// The lifecycle triggers survived the rebuild.
	if _, err := raw.ExecContext(ctx, `UPDATE identity_reviews SET reason='x' WHERE id='r2'`); err == nil {
		t.Fatal("resolved reviews must stay final")
	}
	if _, err := raw.ExecContext(ctx, `UPDATE identity_reviews SET state='resolved' WHERE id='r1'`); err == nil {
		t.Fatal("resolution fields must match the state")
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, evidence_key)
		VALUES ('w', 'r3', 'device', 'dup', '[]', '{}', 'pending', 'x', 'k1')`); err == nil {
		t.Fatal("the pending dedup index must survive")
	}
	if err := integrityCheck(ctx, raw); err != nil {
		t.Fatal(err)
	}
}

func reviewRows(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	cols := `workspace_id||'|'||id||'|'||subject||'|'||reason||'|'||candidates||'|'||observation||'|'||state||'|'||created_at||'|'||conflict_type||'|'||evidence_key||'|'||
		ifnull(first_seen,'')||'|'||ifnull(last_seen,'')||'|'||occurrences||'|'||ifnull(resolution,'')||'|'||ifnull(resolved_by,'')||'|'||ifnull(resolved_at,'')||'|'||ifnull(resolution_audit_seq,'')`
	var hasRevision int
	db.QueryRow(`SELECT count(*) FROM pragma_table_info('identity_reviews') WHERE name='revision'`).Scan(&hasRevision)
	if hasRevision == 1 {
		cols += `||'|'||revision`
	}
	rows, err := db.Query(`SELECT id, ` + cols + ` FROM identity_reviews`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		out[id] = v
	}
	return out
}
