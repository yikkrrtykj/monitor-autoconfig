package archive_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/archive"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

type fixture struct {
	st   *storage.Store
	keys *backupkey.Keyring
	ws   *workspace.Service
	auth *auth.Service
	adm  string
	now  time.Time
	dir  string
}

const secretBody = `{"notifications":{"feishu":{"webhook":{"$secret":{"kid":"k1","c":"Q0lQSEVSVEVYVA=="}}}},"name":"x"}`

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{st: testutil.Store(t), now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), dir: t.TempDir()}
	var err error
	if f.keys, err = backupkey.Open(filepath.Join(f.dir, "keys"), "k1", nil); err != nil {
		t.Fatal(err)
	}
	f.ws = workspace.New(f.st)
	if f.auth, err = auth.NewService(f.st, auth.Options{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: 12 * time.Hour,
		KioskMaxTTL: 24 * time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 3, Lockout: 15 * time.Minute,
		PasswordIterations: 1000, Now: func() time.Time { return f.now }}); err != nil {
		t.Fatal(err)
	}
	if f.adm, err = f.auth.CreateUser(ctx, "test", "admin", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if err := f.auth.Grant(ctx, "test", f.adm, auth.RoleAdmin, ""); err != nil {
		t.Fatal(err)
	}
	for _, ws := range []string{"alpha", "beta"} {
		testutil.Workspace(t, f.st, ws)
		f.exec(t, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES (?, 'sw1', 'switch', 'core', 'verified', 'active', ?, '2026-11-01T00:00:00.000000000Z', '2026-11-01T00:00:00.000000000Z')`, ws, "core-"+ws)
		f.exec(t, `INSERT INTO config_drafts (workspace_id, id, owner, base_revision, body, digest, version, created_at, updated_at)
			VALUES (?, 'draft-0001', 'admin', 1, ?, ?, 1, '2026-11-01T00:00:00.000000000Z', '2026-11-01T00:00:00.000000000Z')`, ws, secretBody, strings.Repeat("a", 64))
	}
	return f
}

func (f *fixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if err := f.st.Write(context.Background(), func(tx *sql.Tx) error { _, err := tx.Exec(q, args...); return err }); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) disable(t *testing.T, ws string) workspace.Lifecycle {
	t.Helper()
	ctx := context.Background()
	var lc workspace.Lifecycle
	if err := f.st.Read(ctx, func(tx *sql.Tx) error { var err error; lc, err = workspace.LoadLifecycleTx(ctx, tx, ws); return err }); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	out, err := f.ws.Transition(ctx, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceManage), ws, workspace.TransitionRequest{To: "disabled", ExpectedGeneration: lc.Generation}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *fixture) create(t *testing.T, ws string) (archive.Manifest, string) {
	t.Helper()
	f.now = f.now.Add(time.Minute)
	m, path, err := archive.Create(context.Background(), f.st, f.keys, ws, filepath.Join(f.dir, "archives"), archive.Options{Actor: "test", Now: f.now})
	if err != nil {
		t.Fatal(err)
	}
	return m, path
}

func TestActiveWorkspaceRefused(t *testing.T) {
	f := newFixture(t)
	_, _, err := archive.Create(context.Background(), f.st, f.keys, "alpha", filepath.Join(f.dir, "archives"), archive.Options{Now: f.now})
	if !errors.Is(err, archive.ErrActive) {
		t.Fatalf("active archive: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.dir, "archives")); len(entries) != 0 {
		t.Fatalf("partial archive left: %v", entries)
	}
}

func TestScopeSecretsAndMetrics(t *testing.T) {
	f := newFixture(t)
	f.disable(t, "alpha")
	m, path := f.create(t, "alpha")
	if m.Tables["devices"].Rows != 1 || m.Tables["config_drafts"].Rows != 1 || m.Tables["workspaces"].Rows != 1 {
		t.Fatalf("tables: %+v", m.Tables)
	}
	for _, banned := range []string{"principals", "sessions", "role_bindings", "kiosk_tokens", "backups", "snapshots", "workspace_archives"} {
		if _, ok := m.Tables[banned]; ok {
			t.Fatalf("instance table %s exported", banned)
		}
	}
	if !m.Tables["audit_log"].Evidence || m.Components.Metrics.Included || m.SecretsStripped != 1 {
		t.Fatalf("components: %+v stripped=%d", m.Components, m.SecretsStripped)
	}
	var seen []string
	rep, err := archive.Verify(path, f.keys, func(table string, row map[string]any) error {
		for k, v := range row {
			if s, ok := v.(string); ok && (s == "beta" || strings.Contains(s, "core-beta")) && k != "" {
				t.Fatalf("beta data in alpha archive: %s.%s=%v", table, k, v)
			}
			if s, ok := v.(string); ok && strings.Contains(s, "Q0lQSEVSVEVYVA") {
				t.Fatalf("sealed secret in archive: %s", s)
			}
		}
		seen = append(seen, table)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rows["devices"] != 1 || len(seen) == 0 {
		t.Fatalf("verify: %+v", rep)
	}
	raw, _ := os.ReadFile(filepath.Join(path, archive.DataFile))
	if strings.Contains(string(raw), "core-alpha") {
		t.Fatal("archive data is not encrypted")
	}
	info, _ := os.Stat(filepath.Join(path, archive.DataFile))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestTamperAndForeignKeyRejected(t *testing.T) {
	f := newFixture(t)
	f.disable(t, "alpha")
	_, path := f.create(t, "alpha")
	data := filepath.Join(path, archive.DataFile)
	orig, _ := os.ReadFile(data)
	bad := append([]byte{}, orig...)
	bad[len(bad)-1] ^= 1
	_ = os.WriteFile(data, bad, 0o600)
	if _, err := archive.Verify(path, f.keys, nil); !errors.Is(err, archive.ErrIntegrity) {
		t.Fatalf("flipped byte: %v", err)
	}
	_ = os.WriteFile(data, orig, 0o600)
	// A manifest edited with recomputed sums still fails the signature.
	mf := filepath.Join(path, archive.ManifestFile)
	mraw, _ := os.ReadFile(mf)
	_ = os.WriteFile(mf, []byte(strings.Replace(string(mraw), `"workspace_id": "alpha"`, `"workspace_id": "beta"`, 1)), 0o600)
	if _, err := archive.Verify(path, f.keys, nil); err == nil {
		t.Fatal("edited manifest accepted")
	}
	_ = os.WriteFile(mf, mraw, 0o600)
	// Another keyring cannot verify it.
	other, _ := backupkey.Open(filepath.Join(t.TempDir(), "keys"), "k1", nil)
	if _, err := archive.Verify(path, other, nil); !errors.Is(err, archive.ErrUntrusted) {
		t.Fatalf("foreign key: %v", err)
	}
	if _, err := archive.Verify(path, f.keys, nil); err != nil {
		t.Fatalf("restored files: %v", err)
	}
}

func TestRestoreDrillAndEligibility(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.disable(t, "alpha")
	e, err := f.ws.Eligibility(ctx, "alpha")
	if err != nil || !contains(e.Blockers, "archive_missing") {
		t.Fatalf("before archive: %+v %v", e, err)
	}
	// Requiring complete archive in a multi-workspace instance fails closed.
	if _, _, err := archive.Create(ctx, f.st, f.keys, "alpha", filepath.Join(f.dir, "archives"), archive.Options{
		Actor: "test", Now: f.now, DeployMode: "standalone", RequireComplete: true,
	}); !errors.Is(err, archive.ErrScopeUnproven) {
		t.Fatalf("expected ErrScopeUnproven for multi-workspace require-complete, got %v", err)
	}
	m, path := f.create(t, "alpha")
	if m.Completeness != archive.CompletenessPartial {
		t.Fatalf("expected partial completeness, got %q", m.Completeness)
	}
	if err := archive.Register(ctx, f.st, m, path); err != nil {
		t.Fatal(err)
	}
	// Registered but neither verified nor drilled: still blocked.
	if e, _ = f.ws.Eligibility(ctx, "alpha"); !contains(e.Blockers, "archive_missing") {
		t.Fatalf("undrilled archive unlocked: %+v", e)
	}
	target := filepath.Join(t.TempDir(), "drill.db")
	res, err := archive.RestoreDrill(ctx, path, f.keys, target)
	if err != nil {
		t.Fatal(err)
	}
	if res.Completeness != archive.CompletenessPartial || res.MetricsRestored || res.Restored["devices"] != 1 || res.Restored["workspaces"] != 1 || res.Restored["audit_log"] != 0 {
		t.Fatalf("drill: %+v", res)
	}
	if _, err := archive.RestoreDrill(ctx, path, f.keys, target); !errors.Is(err, archive.ErrTargetExist) {
		t.Fatalf("existing target: %v", err)
	}
	drill, err := storage.Open(ctx, target, storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	_ = drill.Reader().QueryRow(`SELECT count(*) FROM devices WHERE workspace_id='beta'`).Scan(&n)
	var state, body string
	_ = drill.Reader().QueryRow(`SELECT state FROM workspace_lifecycle WHERE workspace_id='alpha'`).Scan(&state)
	_ = drill.Reader().QueryRow(`SELECT body FROM config_drafts WHERE workspace_id='alpha'`).Scan(&body)
	drill.Close()
	if n != 0 || state != "disabled" || !strings.Contains(body, `"stripped":true`) {
		t.Fatalf("drill content: beta=%d state=%s body=%s", n, state, body)
	}
	if err := archive.MarkVerified(ctx, f.st, m.ArchiveID, f.now); err != nil {
		t.Fatal(err)
	}
	if err := archive.MarkDrill(ctx, f.st, m.ArchiveID, true, f.now); err != nil {
		t.Fatal(err)
	}
	// E-R04: partial SQLite-only archive records PartialArchive and removes
	// archive_missing, but keeps cleanup locked with archive_metrics_missing.
	e, err = f.ws.Eligibility(ctx, "alpha")
	if err != nil || e.Eligible || contains(e.Blockers, "archive_missing") || !contains(e.Blockers, "archive_metrics_missing") ||
		e.ArchiveCompleteness != "partial" || e.PartialArchive != m.ArchiveID || e.MetricsArchived {
		t.Fatalf("partial archive should block cleanup with archive_metrics_missing: %+v err=%v", e, err)
	}
	// The source database is untouched and beta keeps its archive gate.
	if e, _ = f.ws.Eligibility(ctx, "beta"); !contains(e.Blockers, "archive_missing") {
		t.Fatalf("beta unlocked by alpha archive: %+v", e)
	}
	// A later lifecycle change makes the archive stale.
	f.now = f.now.Add(time.Minute)
	var cur workspace.Lifecycle
	_ = f.st.Read(ctx, func(tx *sql.Tx) error {
		var err error
		cur, err = workspace.LoadLifecycleTx(ctx, tx, "alpha")
		return err
	})
	if _, err := f.ws.Transition(ctx, f.auth.TrustedGuard(f.adm, auth.ActionWorkspaceManage), "alpha", workspace.TransitionRequest{To: "archived", ExpectedGeneration: cur.Generation}, f.now); err != nil {
		t.Fatal(err)
	}
	if e, _ = f.ws.Eligibility(ctx, "alpha"); !contains(e.Blockers, "archive_missing") {
		t.Fatalf("stale archive accepted after transition: %+v", e)
	}
	// A replaced manifest never inherits the register row.
	rec, _ := archive.Lookup(ctx, f.st, m.ArchiveID)
	_ = os.WriteFile(filepath.Join(path, archive.ManifestFile), []byte("{}"), 0o600)
	if err := archive.CheckRegistered(rec, path); err == nil {
		t.Fatal("replaced manifest accepted")
	}
}

func TestCompleteStandaloneTSDBArchiveEligibilityAndGates(t *testing.T) {
	ctx := context.Background()
	st := testutil.Store(t)
	dir := t.TempDir()
	keys, err := backupkey.Open(filepath.Join(dir, "keys"), "k1", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	wsSvc := workspace.New(st)
	wsSvc.Now = func() time.Time { return now }
	authSvc, err := auth.NewService(st, auth.Options{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: time.Hour, KioskMaxTTL: time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 3, Lockout: time.Minute, PasswordIterations: 1000})
	if err != nil {
		t.Fatal(err)
	}
	adm, err := authSvc.CreateUser(ctx, "test", "admin", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := authSvc.Grant(ctx, "test", adm, auth.RoleAdmin, ""); err != nil {
		t.Fatal(err)
	}
	testutil.Workspace(t, st, "solo")
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES ('solo', 'sw1', 'switch', 'core', 'verified', 'active', 'core-solo', '2026-11-01T00:00:00.000000000Z', '2026-11-01T00:00:00.000000000Z')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wsSvc.Transition(ctx, authSvc.TrustedGuard(adm, auth.ActionWorkspaceManage), "solo", workspace.TransitionRequest{To: "disabled", ExpectedGeneration: 1}, now); err != nil {
		t.Fatal(err)
	}

	promData := filepath.Join(dir, "prom-data")
	if err := os.MkdirAll(filepath.Join(promData, "snapshots"), 0o700); err != nil {
		t.Fatal(err)
	}
	foreignLabel := ""
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/series":
			owner := "solo"
			if foreignLabel != "" {
				owner = foreignLabel
			}
			data := []map[string]string{
				{"__name__": "probe_success", "job": "player-ping", "workspace_id": "solo"},
				{"__name__": "probe_success", "job": "infra-isp-ping", "workspace_id": owner},
				{"__name__": "ifHCInOctets", "job": "firewall-snmp", "workspace_id": "solo"},
				{"__name__": "ifHCOutOctets", "job": "firewall-snmp", "workspace_id": "solo"},
				{"__name__": "up", "job": "prometheus"},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
		case "/api/v1/query":
			q := r.URL.Query().Get("query")
			res := []map[string]any{}
			switch {
			case strings.Contains(q, `"probe_success"`):
				res = append(res, map[string]any{"metric": map[string]string{"job": "player-ping"}, "value": []any{1765188000, "5"}},
					map[string]any{"metric": map[string]string{"job": "infra-isp-ping"}, "value": []any{1765188000, "5"}})
			case strings.Contains(q, `"ifHC`):
				res = append(res, map[string]any{"metric": map[string]string{"job": "firewall-snmp"}, "value": []any{1765188000, "5"}})
			case strings.Contains(q, `"up"`):
				res = append(res, map[string]any{"metric": map[string]string{"job": "prometheus"}, "value": []any{1765188000, "5"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": res}})
		case "/api/v1/admin/tsdb/snapshot":
			snapName := "20261208T100000Z-abc123"
			snapPath := filepath.Join(promData, "snapshots", snapName, "01TESTBLOCK")
			if err := os.MkdirAll(filepath.Join(snapPath, "chunks"), 0o700); err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(snapPath, "meta.json"), []byte(`{"ulid":"01TESTBLOCK","version":1,"minTime":1765187000000,"maxTime":1765188000000}`), 0o600)
			_ = os.WriteFile(filepath.Join(snapPath, "chunks", "000001"), []byte("tsdb-chunk-bytes"), 0o600)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"name": snapName}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer promSrv.Close()

	// Shadow mode cannot capture proven single-Workspace metrics.
	if _, _, err := archive.Create(ctx, st, keys, "solo", filepath.Join(dir, "archives"), archive.Options{
		Actor: "admin", Now: now, DeployMode: "shadow", PrometheusURL: promSrv.URL, PrometheusDataDir: promData, RequireComplete: true,
	}); !errors.Is(err, archive.ErrScopeUnproven) {
		t.Fatalf("shadow mode RequireComplete: %v", err)
	}

	// Foreign label in Prometheus also fails closed.
	foreignLabel = "other-ws"
	if _, _, err := archive.Create(ctx, st, keys, "solo", filepath.Join(dir, "archives"), archive.Options{
		Actor: "admin", Now: now, DeployMode: "standalone", PrometheusURL: promSrv.URL, PrometheusDataDir: promData, RequireComplete: true,
	}); !errors.Is(err, archive.ErrScopeUnproven) {
		t.Fatalf("foreign series RequireComplete: %v", err)
	}
	foreignLabel = ""

	// Happy path Standalone complete archive.
	m, archPath, err := archive.Create(ctx, st, keys, "solo", filepath.Join(dir, "archives"), archive.Options{
		Actor: "admin", Now: now, DeployMode: "standalone", PrometheusURL: promSrv.URL, PrometheusDataDir: promData, RequireComplete: true,
	})
	if err != nil {
		t.Fatalf("complete Create failed: %v", err)
	}
	if m.Completeness != archive.CompletenessComplete || !m.Components.Metrics.Included || m.Components.Metrics.File != archive.MetricsFile {
		t.Fatalf("unexpected complete manifest: %+v", m)
	}
	if snaps, _ := os.ReadDir(filepath.Join(promData, "snapshots")); len(snaps) != 0 {
		t.Fatalf("prometheus temp snapshot dir was not cleaned up: %v", snaps)
	}
	rep, err := archive.Verify(archPath, keys, nil)
	if err != nil {
		t.Fatalf("Verify complete failed: %v", err)
	}
	if sc := rep.Manifest.Components.Metrics.SeriesCounts; len(sc) != 4 || sc["firewall-snmp"] != 2 || sc["player-ping"] != 1 {
		t.Fatalf("series counts missing: %+v", sc)
	}
	if ev := rep.Manifest.Components.Metrics.Evidence; ev == nil || ev.WANSeries != 2 || ev.SamplesByJob["firewall-snmp"] != 10 || ev.MinTimeMS != 1765187000000 || ev.MaxTimeMS != 1765188000000 {
		t.Fatalf("evidence: %+v", ev)
	}
	// Without a Prometheus binary the drill cannot query the series and fails
	// closed; extract-only is an explicit file-level check, not a drill pass.
	if _, err := archive.RestoreDrillWithOptions(ctx, archPath, keys, filepath.Join(dir, "drill0.db"), archive.DrillOptions{}); !errors.Is(err, archive.ErrMetricsDrillNeedsPrometheus) {
		t.Fatalf("drill without prometheus: %v", err)
	}

	extractTSDB := filepath.Join(dir, "extracted-tsdb")
	dres, err := archive.RestoreDrillWithOptions(ctx, archPath, keys, filepath.Join(dir, "drill.db"), archive.DrillOptions{MetricsTargetDir: extractTSDB, ExtractOnly: true})
	if err != nil || !dres.MetricsRestored || dres.Completeness != archive.CompletenessComplete {
		t.Fatalf("RestoreDrillWithOptions: %+v err=%v", dres, err)
	}
	if body, err := os.ReadFile(filepath.Join(extractTSDB, "01TESTBLOCK", "chunks", "000001")); err != nil || string(body) != "tsdb-chunk-bytes" {
		t.Fatalf("extracted tsdb chunk mismatch: %q err=%v", string(body), err)
	}

	if err := archive.Register(ctx, st, m, archPath); err != nil {
		t.Fatal(err)
	}
	if err := archive.MarkVerified(ctx, st, m.ArchiveID, now); err != nil {
		t.Fatal(err)
	}
	if err := archive.MarkDrill(ctx, st, m.ArchiveID, true, now); err != nil {
		t.Fatal(err)
	}
	e, err := wsSvc.Eligibility(ctx, "solo")
	if err != nil || !e.Eligible || e.Archive != m.ArchiveID || e.ArchiveCompleteness != "complete" || !e.MetricsArchived {
		t.Fatalf("complete archive failed to unlock cleanup: %+v err=%v", e, err)
	}

	// Tamper tsdb.tar.gz.enc -> Verify fails with ErrIntegrity, Eligibility reports archive_tampered.
	tsdbEnc := filepath.Join(archPath, archive.MetricsFile)
	origTSDB, _ := os.ReadFile(tsdbEnc)
	badTSDB := append([]byte{}, origTSDB...)
	badTSDB[len(badTSDB)-1] ^= 1
	_ = os.WriteFile(tsdbEnc, badTSDB, 0o600)
	if _, err := archive.Verify(archPath, keys, nil); !errors.Is(err, archive.ErrIntegrity) {
		t.Fatalf("tampered tsdb Verify: %v", err)
	}
	if e, _ = wsSvc.Eligibility(ctx, "solo"); e.Eligible || !contains(e.Blockers, "archive_tampered") {
		t.Fatalf("tampered archive unlocked or wrong blocker: %+v", e)
	}

	// Remove tsdb.tar.gz.enc -> Eligibility reports archive_file_missing.
	_ = os.Remove(tsdbEnc)
	if e, _ = wsSvc.Eligibility(ctx, "solo"); e.Eligible || !contains(e.Blockers, "archive_file_missing") {
		t.Fatalf("missing archive file not caught: %+v", e)
	}
	_ = os.WriteFile(tsdbEnc, origTSDB, 0o600)

	// Expired verification (> 30d) -> Eligibility reports archive_verification_expired.
	now = now.Add(31 * 24 * time.Hour)
	if e, _ = wsSvc.Eligibility(ctx, "solo"); e.Eligible || !contains(e.Blockers, "archive_verification_expired") {
		t.Fatalf("expired verification not caught: %+v", e)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestSealedSecretNeverPassesVerify(t *testing.T) {
	f := newFixture(t)
	f.disable(t, "alpha")
	// Text that does not parse as JSON but names a secret is kept as is
	// by the writer; the verifier must refuse it rather than ship it.
	f.exec(t, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
		VALUES ('alpha', 'sw2', 'switch', 'core', 'verified', 'active', '{"$secret": broken', '2026-11-01T00:00:00.000000000Z', '2026-11-01T00:00:00.000000000Z')`)
	_, path := f.create(t, "alpha")
	if _, err := archive.Verify(path, f.keys, nil); !errors.Is(err, archive.ErrIntegrity) {
		t.Fatalf("unstrippable secret accepted: %v", err)
	}
}
