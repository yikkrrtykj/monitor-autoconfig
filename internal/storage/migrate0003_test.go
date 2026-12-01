package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// F-05: upgrading a 0002 database re-scopes existing serial evidence with the
// vendor registry, detects collisions instead of merging, and never deletes
// history. Synthetic data only.
func TestMigration0003NormalisesVendorsAndRecordsCollisions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	all, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if err := applyMigrations(ctx, raw, all[:2], time.Now); err != nil {
		t.Fatal(err)
	}
	const at = "2026-01-01T00:00:00Z"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w', 'w', 'live', 'active', ?)`, at)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		exec(`INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES ('w', ?, 'switch', 'access', 'verified', 'active', ?, ?, ?)`, id, id, at, at)
	}
	serial := func(device, scope, value, from string) {
		exec(`INSERT INTO device_evidence (workspace_id, device_id, kind, scope, value, confidence, source, valid_from)
			VALUES ('w', ?, 'serial', ?, ?, 'strong', 'old', ?)`, device, scope, value, from)
	}
	serial("a", "Cisco Systems", "FOC1111", at) // collides with b after normalisation
	serial("b", "cisco", "FOC1111", at)
	serial("c", "Cisco Systems, Inc.", "FOC2222", at) // renamed to cisco
	serial("d", "Acme Widgets", "ACME0001", at)       // unknown vendor: weak history
	serial("e", "cisco", "FOC3333", at)               // same device, two spellings
	serial("e", "CISCO SYSTEMS", "FOC3333", "2026-01-02T00:00:00Z")
	if err := applyMigrations(ctx, raw, all, time.Now); err != nil {
		t.Fatal(err)
	}
	state := func(id string) string {
		var s string
		if err := raw.QueryRowContext(ctx, `SELECT identity_state FROM devices WHERE workspace_id='w' AND id=?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for id, want := range map[string]string{"a": "conflict", "b": "conflict", "c": "verified", "d": "provisional", "e": "verified"} {
		if got := state(id); got != want {
			t.Errorf("device %s: %s want %s", id, got, want)
		}
	}
	var reviews int
	var candidates string
	if err := raw.QueryRowContext(ctx, `SELECT count(*), max(candidates) FROM identity_reviews
		WHERE conflict_type='migration_collision' AND state='pending'`).Scan(&reviews, &candidates); err != nil {
		t.Fatal(err)
	}
	if reviews != 1 || candidates != `["a","b"]` {
		t.Fatalf("collision reviews %d candidates %s", reviews, candidates)
	}
	active := func(device string) (scopes []string) {
		rows, err := raw.QueryContext(ctx, `SELECT scope || '/' || confidence FROM device_evidence
			WHERE workspace_id='w' AND device_id=? AND kind='serial' AND valid_to IS NULL ORDER BY scope`, device)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			rows.Scan(&s)
			scopes = append(scopes, s)
		}
		return scopes
	}
	if got := active("c"); len(got) != 1 || got[0] != "cisco/strong" {
		t.Errorf("c: %v", got)
	}
	if got := active("d"); len(got) != 1 || got[0] != "Acme Widgets/weak" {
		t.Errorf("d: %v", got)
	}
	if got := active("e"); len(got) != 1 || got[0] != "cisco/strong" {
		t.Errorf("e: %v", got)
	}
	// Colliding rows keep their original scope; nothing was merged or deleted.
	var total int
	raw.QueryRowContext(ctx, `SELECT count(*) FROM device_evidence WHERE workspace_id='w'`).Scan(&total)
	if total != 6 {
		t.Fatalf("history rows %d want 6 (none deleted)", total)
	}
	var revision int
	if err := raw.QueryRowContext(ctx, `SELECT revision FROM workspace_state WHERE workspace_id='w'`).Scan(&revision); err != nil || revision < 1 {
		t.Fatalf("workspace_state seeded: %d %v", revision, err)
	}
}

// R-03: rows written before 0004 only kept an interface count; they are
// marked legacy_count_only, never reconstructed or deleted.
func TestMigration0004MarksLegacyObservations(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v3.db")
	if err := CreateAtVersion(ctx, path, 3); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w', 'w', 'live', 'active', 'now')`,
		`INSERT INTO device_observations (workspace_id, seq, observed_at, received_at, source, management_address, disposition, continuity, evidence, interface_count, review_id)
		 VALUES ('w', 1, 'now', 'now', 's', '192.0.2.1', 'isolated', 'none', '{}', 12, 'r')`,
	} {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := Migrations()
	if err := applyMigrations(ctx, raw, all, time.Now); err != nil {
		t.Fatal(err)
	}
	var state, itfs string
	var count int
	if err := raw.QueryRowContext(ctx, `SELECT detail_state, interfaces, interface_count FROM device_observations WHERE seq=1`).Scan(&state, &itfs, &count); err != nil {
		t.Fatal(err)
	}
	if state != "legacy_count_only" || itfs != "[]" || count != 12 {
		t.Fatalf("legacy observation after 0004: %s %s %d", state, itfs, count)
	}
}

// R-08: migration 0005 rewrites stored times to the fixed-width form
// without changing the instant, leaves non-time text and the append-only
// audit tables untouched, and keeps resolved reviews final.
func TestMigration0005NormalisesStoredTimes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v4.db")
	if err := CreateAtVersion(ctx, path, 4); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES ('w', 'w', 'live', 'active', '2026-12-01T10:00:00Z')`,
		`INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at, last_seen_at)
		 VALUES ('w', 'd', 'switch', 'access', 'verified', 'active', 'd', '2026-12-01T10:00:00.5Z', '2026-12-01T10:00:00.123456789Z', '2026-12-01T10:00:01Z')`,
		`INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at, conflict_type, evidence_key,
		 first_seen, last_seen, resolution, resolved_by, resolved_at)
		 VALUES ('w', 'r', 'device', 'x', '[]', '{}', 'resolved', '2026-12-01T10:00:00.25Z', 'legacy', 'k', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z',
		 'superseded', 'test', '2026-12-01T10:00:02Z')`,
		`INSERT INTO audit_log (at, actor, action, object, result, detail, prev_hash, entry_hash) VALUES ('2026-12-01T10:00:00.5Z', 'a', 'x', 'o', 'success', '{}', 'genesis', 'h')`,
	} {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := Migrations()
	if err := applyMigrations(ctx, raw, all, time.Now); err != nil {
		t.Fatal(err)
	}
	check := func(q, want string) {
		t.Helper()
		var got string
		if err := raw.QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %q (%v), want %q", q, got, err, want)
		}
	}
	check(`SELECT created_at FROM workspaces`, "2026-12-01T10:00:00.000000000Z")
	check(`SELECT created_at FROM devices`, "2026-12-01T10:00:00.500000000Z")
	check(`SELECT updated_at FROM devices`, "2026-12-01T10:00:00.123456789Z")
	check(`SELECT last_seen_at FROM devices`, "2026-12-01T10:00:01.000000000Z")
	check(`SELECT resolved_at FROM identity_reviews`, "2026-12-01T10:00:02.000000000Z")
	check(`SELECT display_name FROM devices`, "d")
	check(`SELECT at FROM audit_log`, "2026-12-01T10:00:00.5Z") // hash-chained: untouched
	// Resolved reviews are still final after the trigger was recreated.
	if _, err := raw.ExecContext(ctx, `UPDATE identity_reviews SET reason='changed'`); err == nil || !strings.Contains(err.Error(), "final") {
		t.Fatalf("resolved review must stay final: %v", err)
	}
	// Text order is now time order: the fractional value sorts after the
	// whole second it follows.
	var later string
	raw.QueryRowContext(ctx, `SELECT max(v) FROM (SELECT created_at AS v FROM devices UNION ALL SELECT created_at FROM workspaces)`).Scan(&later)
	if later != "2026-12-01T10:00:00.500000000Z" {
		t.Fatalf("text max %s", later)
	}
}
