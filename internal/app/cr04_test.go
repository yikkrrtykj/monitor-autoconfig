package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// TestCR04V1ImportEndToEnd: redacted V1 files (event config, .env, custom
// Ping manifest, DNS state) -> disabled candidate + Schema 2 import draft
// -> redacted diff -> pre-flight (fails on the two Admin inputs the matrix
// names) -> Admin input -> pre-flight passes -> Apply -> enable -> the
// isolated runtimes run the imported ISP, Ping, player and layout
// configuration. Enabling before a reviewed Apply is refused; the V1 files
// are never modified; V1 DNS history stays history (closed, no new probe
// authorization); a template of the candidate carries no history,
// targets or windows.
func TestCR04V1ImportEndToEnd(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer prom.Close()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Listen = "127.0.0.1:0"
	cfg.ShutdownTimeout = config.Duration(5 * time.Second)
	cfg.PrometheusURL = prom.URL
	cfg.MonitorEnabled = true
	cfg.MonitorFile = write("monitor.json", `{"workspaces":{}}`)
	cfg.MonitorRefreshInterval = config.Duration(time.Second)
	cfg.InfraEnabled = true
	cfg.InfraFile = write("infra.json", `{"workspaces":[]}`)
	cfg.InfraRefreshInterval = config.Duration(time.Second)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a, err := Open(context.Background(), cfg, logging.New(io.Discard, slog.LevelWarn), ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan string, 1)
	go func() { done <- a.Serve(ctx, func(s string) { ready <- s }) }()
	<-ready
	defer func() {
		cancel()
		<-done
	}()

	// The V1 inputs (read only).
	v1dir := filepath.Join("..", "..", "fixtures", "v2", "v1-import", "full")
	names := []string{"event-config.yml", "v1.env", "custom-ping.json", "custom-ping-dns.json"}
	files, sums := map[string][]byte{}, map[string][32]byte{}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(v1dir, n))
		if err != nil {
			t.Fatal(err)
		}
		files[n], sums[n] = b, sha256.Sum256(b)
	}
	plan, err := v1import.BuildPlan(v1import.Inputs{EventConfig: files["event-config.yml"], Env: files["v1.env"],
		CustomPing: files["custom-ping.json"], DNSState: files["custom-ping-dns.json"]})
	if err != nil {
		t.Fatal(err)
	}

	adm, err := a.Auth.CreateUser(context.Background(), "test", "admin", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Auth.Grant(context.Background(), "test", adm, auth.RoleAdmin, ""); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	const ws = "v1-cand"
	importedAt := time.Now()
	cand, _, err := v1import.ApplyCandidate(bg, a.Workspaces, a.Auth.TrustedGuard(adm, auth.ActionWorkspaceCreate), ws, "V1 candidate", plan, importedAt)
	if err != nil {
		t.Fatal(err)
	}
	if cand.Status != "inactive" {
		t.Fatalf("candidate %+v", cand)
	}
	g := a.Auth.TrustedGuard(adm, auth.ActionConfigWrite).WithStates(workspace.StateActive, workspace.StateDisabled)
	base, rev, err := a.ConfigSvc.Active(bg, ws)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(wsconfig.FromV1(base, plan))
	d, err := a.ConfigSvc.SaveDraft(bg, g, ws, wsconfig.SaveDraftRequest{Body: body, BaseRevision: rev.Revision})
	if err != nil {
		t.Fatal(err)
	}

	// Enabling before a reviewed Apply is refused (critical rows).
	mg := a.Auth.TrustedGuard(adm, auth.ActionWorkspaceManage)
	if _, err := a.Workspaces.Transition(bg, mg, ws, workspace.TransitionRequest{To: workspace.StateActive, ExpectedGeneration: 1}, time.Now()); apperr.ReasonOf(err) != v1import.ReasonImportReviewRequired {
		t.Fatalf("enable before review: %v", err)
	}

	// The redacted diff and the draft carry no V1 credential.
	diff, err := a.ConfigSvc.DraftDiff(bg, ws, d.ID, adm)
	if err != nil {
		t.Fatal(err)
	}
	dj, _ := json.Marshal(map[string]any{"diff": diff, "draft": d})
	for _, s := range []string{"fixture-community", "fixture-fw-community", "fixture-password", "fixture-secret", "fixture-user"} {
		if strings.Contains(string(dj), s) {
			t.Fatalf("diff leaks %q", s)
		}
	}
	if !strings.Contains(string(dj), "203.0.113.1") || !strings.Contains(string(dj), "/infra") {
		t.Fatalf("diff misses converted sections: %.400s", dj)
	}

	// Pre-flight fails on exactly the Admin inputs the matrix names.
	pf, err := a.ConfigSvc.RunPreflight(bg, g, ws, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	failed := map[string]bool{}
	for _, c := range pf.Checks {
		if c.Status == wsconfig.CheckFail {
			failed[c.ID] = true
		}
	}
	if pf.OK || !failed["collection"] || !failed["infra"] || len(failed) != 2 {
		t.Fatalf("pre-flight before input: %+v", pf.Checks)
	}

	// Admin input: credentials provided in the environment, HA mode chosen.
	t.Setenv(v1import.CredentialEnv, "fixture-provided")
	t.Setenv(v1import.CredentialEnvFirewall, "fixture-provided-fw")
	cur, err := a.ConfigSvc.GetDraft(bg, ws, d.ID, adm)
	if err != nil {
		t.Fatal(err)
	}
	var inf map[string]any
	_ = json.Unmarshal(cur.Body.Infra, &inf)
	inf["firewall"].(map[string]any)["ha_mode"] = "active_standby"
	cur.Body.Infra, _ = json.Marshal(inf)
	body, _ = json.Marshal(cur.Body)
	d, err = a.ConfigSvc.SaveDraft(bg, g, ws, wsconfig.SaveDraftRequest{ID: d.ID, ExpectedVersion: cur.Version, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	pf, err = a.ConfigSvc.RunPreflight(bg, g, ws, d.ID)
	if err != nil || !pf.OK {
		t.Fatalf("pre-flight after input: %+v %v", pf.Checks, err)
	}
	op, _, err := a.ConfigSvc.Apply(bg, g, ws, wsconfig.ApplyRequest{DraftID: d.ID, PreflightID: pf.ID, ExpectedRevision: rev.Revision, RequestKey: "cr04-import-apply"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "import apply", func() bool {
		cur, err := a.ConfigSvc.GetOperation(bg, ws, op.ID)
		return err == nil && cur.State == wsconfig.OpApplied
	})

	// Enable: the gate passes; the runtimes load revision 2.
	lc, err := a.Workspaces.GetLifecycle(bg, ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Workspaces.Transition(bg, mg, ws, workspace.TransitionRequest{To: workspace.StateActive, ExpectedGeneration: lc.Generation}, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "imported runtimes", func() bool {
		pc, okP := a.Ping.Config(ws)
		pl, okL := a.Players.Get(ws)
		_, _, okI := a.Infra.GetPair(ws)
		li, _ := a.Loaded.Get("infra", ws)
		return okP && okL && okI && len(pc.Targets) > 0 && li.Revision == 2 && li.Error == "" && pl.Layout.ID != ""
	})
	pc, _ := a.Ping.Config(ws)
	jobs := map[string]string{}
	for _, tg := range pc.Targets {
		jobs[tg.Address] = tg.Job
	}
	if jobs["203.0.113.1"] != "infra-isp-ping" || jobs["192.0.2.34"] != "infra-fw-unit-ping" || pc.LossPct != 4 || pc.ThresholdSource != "configured" {
		t.Fatalf("ping runtime: %+v", pc)
	}
	pl, _ := a.Players.Get(ws)
	if pl.Layout.ID != "tournament-64-233" || pl.Order[0] != 2 || pl.Order[1] != 1 {
		t.Fatalf("players runtime layout/order: %+v %v", pl.Layout.ID, pl.Order)
	}
	full, _, _ := a.Infra.GetPair(ws)
	if raw := string(full.Body); !strings.Contains(raw, "Telecom") || !strings.Contains(raw, "192.0.2.34") {
		t.Fatalf("infra runtime lacks the imported ISP line / HA unit: %.600s", raw)
	}
	act, _, _ := a.ConfigSvc.Active(bg, ws)
	if act.Bigscreen.Layout != "tournament-64-233" || len(act.Bigscreen.StageGroups) != 3 || act.Basics.EventName != "Synthetic Full Event" {
		t.Fatalf("big screen: %+v", act.Bigscreen)
	}

	// V1 DNS history: imported closed, never an endpoint authorization;
	// imported custom targets stay disabled (no probe window).
	q := func(query string, args ...any) int {
		var n int
		if err := a.Store.Reader().QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := q(`SELECT count(*) FROM dns_generations WHERE workspace_id=?`, ws); n != 2 {
		t.Fatalf("dns history rows %d", n)
	}
	if n := q(`SELECT count(*) FROM dns_generations WHERE workspace_id=? AND ended_at IS NULL`, ws); n != 0 {
		t.Fatalf("open V1 generations %d", n)
	}
	if n := q(`SELECT count(*) FROM custom_ping_targets WHERE workspace_id=? AND enabled=0`, ws); n != 2 {
		t.Fatalf("disabled custom targets %d", n)
	}
	if n := q(`SELECT count(*) FROM custom_ping_endpoint_windows WHERE workspace_id=?`, ws); n != 0 {
		t.Fatalf("probe authorization from V1 history: %d windows", n)
	}
	if n := q(`SELECT last_generation FROM custom_ping_meta WHERE workspace_id=?`, ws); n != 3 {
		t.Fatalf("generation counter %d (new V2 generations must follow the imported ones)", n)
	}

	// A template of the candidate: configuration only.
	if _, err := a.ConfigSvc.SaveAsTemplate(bg, a.Workspaces, a.Auth.TrustedGuard(adm, auth.ActionWorkspaceCreate), wsconfig.CopyRequest{Source: ws, ID: "v1-tmpl", Name: "V1 template"}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"dns_generations", "dns_targets", "custom_ping_targets", "custom_ping_endpoint_windows", "ping_target_windows", "import_runs"} {
		if n := q(`SELECT count(*) FROM ` + table + ` WHERE workspace_id='v1-tmpl'`); n != 0 {
			t.Fatalf("template inherits %s (%d rows)", table, n)
		}
	}

	// The V1 inputs are unchanged.
	for _, n := range names {
		b, _ := os.ReadFile(filepath.Join(v1dir, n))
		if sha256.Sum256(b) != sums[n] {
			t.Fatalf("V1 input %s modified", n)
		}
	}
}

func waitUntil(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
