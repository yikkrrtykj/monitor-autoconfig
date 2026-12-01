package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// B0-R11: migration 0009 rebuilds identity_reviews while identity_decisions
// references it: every review (revision included) and every decision is
// kept, the triggers survive, and the new conflict type is accepted.
func TestMigration0009KeepsReviewsDecisionsAndTriggers(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v8.db")
	if err := CreateAtVersion(ctx, path, 8); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	ts := "2026-11-01T08:00:00.000000000Z"
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w', 'w', 'live', 'active', '` + ts + `')`,
		`INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type, evidence_key, first_seen, last_seen, occurrences, revision)
		 VALUES ('w', 'r1', 'device', 'pending', '["d1"]', '{}', 'pending', '` + ts + `', 'weak_only_match', 'k1', '` + ts + `', '` + ts + `', 4, 4)`,
		`INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type, evidence_key, first_seen, last_seen, occurrences, resolution, resolved_by, resolved_at, resolution_audit_seq, revision)
		 VALUES ('w', 'r2', 'port', 'resolved', '["p1"]', '{}', 'resolved', '` + ts + `', 'port_kind_conflict', 'k2', '` + ts + `', '` + ts + `', 2, 'kept_separate', 'u', '` + ts + `', 7, 2)`,
		`INSERT INTO identity_decisions (workspace_id, id, review_id, request_key, request_hash, actor, decision, review_revision, result, audit_seq, decided_at)
		 VALUES ('w', 'dec1', 'r2', 'request-key-1', 'h', 'u', 'kept_separate', 2, '{}', 7, '` + ts + `')`,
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
	for id, row := range before {
		if after[id] != row {
			t.Fatalf("review %s changed: %q -> %q", id, row, after[id])
		}
	}
	if n := count(t, raw, `SELECT count(*) FROM identity_decisions WHERE review_id='r2'`); n != 1 {
		t.Fatalf("decisions after 0009: %d", n)
	}
	if _, err := raw.ExecContext(ctx, `DELETE FROM identity_decisions`); err == nil {
		t.Fatal("identity_decisions must stay append-only")
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO identity_decisions (workspace_id, id, review_id, request_key, request_hash, actor, decision, review_revision, result, audit_seq, decided_at)
		VALUES ('w', 'dec2', 'missing', 'request-key-2', 'h', 'u', 'kept_separate', 1, '{}', 8, 'x')`); err == nil {
		t.Fatal("the foreign key to identity_reviews must survive")
	}
	if _, err := raw.ExecContext(ctx, `UPDATE identity_reviews SET reason='x' WHERE id='r2'`); err == nil {
		t.Fatal("resolved reviews must stay final")
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type, evidence_key)
		VALUES ('w', 'r3', 'port', 'dup', '[]', '{}', 'pending', 'x', 'duplicate_if_index', 'k3')`); err != nil {
		t.Fatalf("new conflict type: %v", err)
	}
	if err := integrityCheck(ctx, raw); err != nil {
		t.Fatal(err)
	}
}
