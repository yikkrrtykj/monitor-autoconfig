package archive_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/archive"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/backupkey"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

func findPrometheusBin(t *testing.T) string {
	t.Helper()
	if rel := strings.TrimSpace(os.Getenv("MONITOR_V2_PROM_RELEASE")); rel != "" {
		cand := filepath.Join(rel, "prometheus")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	if bin := strings.TrimSpace(os.Getenv("MONITOR_V2_PROM_BIN")); bin != "" {
		if info, err := os.Stat(bin); err == nil && !info.IsDir() {
			return bin
		}
	}
	if p, err := exec.LookPath("prometheus"); err == nil {
		return p
	}
	return ""
}

var realJobs = []struct{ name, path string }{{"player-ping", "/player"}, {"infra-isp-ping", "/isp"}, {"firewall-snmp", "/snmp"}}

// startRealProm runs a real Prometheus scraping a local exporter through
// file_sd, relabelled exactly like the Standalone template: Workspace
// ownership comes from the publisher's __meta_workspace_id, never from the
// exporter. owners maps a job to its Workspace; a missing job is unlabelled.
func startRealProm(t *testing.T, ctx context.Context, promBin string, owners map[string]string) (string, string, func()) {
	t.Helper()
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		switch r.URL.Path {
		case "/player":
			fmt.Fprintln(w, `probe_success 1`)
			fmt.Fprintln(w, `probe_duration_seconds 0.002`)
		case "/isp":
			fmt.Fprintln(w, `probe_success 1`)
		case "/snmp":
			fmt.Fprintln(w, `ifHCInOctets{ifName="wan0",ifIndex="1"} 123456`)
			fmt.Fprintln(w, `ifHCOutOctets{ifName="wan0",ifIndex="1"} 654321`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(metricsSrv.Close)
	target := strings.TrimPrefix(metricsSrv.URL, "http://")
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	var cfg strings.Builder
	cfg.WriteString("global:\n  scrape_interval: 250ms\nscrape_configs:\n")
	for _, job := range realJobs {
		labels := map[string]string{"display_name": job.name}
		if ws, ok := owners[job.name]; ok {
			labels["__meta_workspace_id"] = ws
		}
		raw, _ := json.Marshal([]map[string]any{{"targets": []string{target}, "labels": labels}})
		sdFile := filepath.Join(dir, job.name+".json")
		if err := os.WriteFile(sdFile, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&cfg, "  - job_name: %q\n    metrics_path: %s\n    file_sd_configs:\n      - files: [%q]\n    relabel_configs:\n      - source_labels: [__meta_workspace_id]\n        target_label: workspace_id\n", job.name, job.path, sdFile)
	}
	cfgFile := filepath.Join(dir, "prometheus.yml")
	if err := os.WriteFile(cfgFile, []byte(cfg.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	var logBuf bytes.Buffer
	cmd := exec.CommandContext(ctx, promBin, "--config.file="+cfgFile, "--storage.tsdb.path="+data,
		"--web.listen-address="+addr, "--web.enable-admin-api", "--log.level=warn")
	cmd.Stdout, cmd.Stderr = &logBuf, &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if !stopped && cmd.Process != nil {
			stopped = true
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
		}
	}
	t.Cleanup(stop)
	hc := &http.Client{Timeout: 3 * time.Second}
	q := url.QueryEscape(`count(up{job=~"player-ping|infra-isp-ping|firewall-snmp"} == 1)`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("prometheus never scraped every job: %s", logBuf.String())
		}
		if resp, err := hc.Get("http://" + addr + "/api/v1/query?query=" + q); err == nil {
			var b bytes.Buffer
			_, _ = b.ReadFrom(resp.Body)
			_ = resp.Body.Close()
			if strings.Contains(b.String(), `,"3"]`) {
				break
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond) // a few more scrapes of history per job
	return "http://" + addr, data, stop
}

// disabledWorkspace returns a store holding one disabled Workspace "solo".
func disabledWorkspace(t *testing.T, ctx context.Context) (*storage.Store, *backupkey.Keyring, *workspace.Service) {
	t.Helper()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "solo")
	keys, err := backupkey.Open(filepath.Join(t.TempDir(), "keys"), "k1", nil)
	if err != nil {
		t.Fatal(err)
	}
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
	wsSvc := workspace.New(st)
	if _, err := wsSvc.Transition(ctx, authSvc.TrustedGuard(adm, auth.ActionWorkspaceManage), "solo", workspace.TransitionRequest{To: "disabled", ExpectedGeneration: 1}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return st, keys, wsSvc
}

func TestRealPrometheusArchiveTSDB(t *testing.T) {
	promBin := findPrometheusBin(t)
	if promBin == "" {
		t.Skip("prometheus binary not installed (set MONITOR_V2_PROM_RELEASE or MONITOR_V2_PROM_BIN in CI)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	st, keys, wsSvc := disabledWorkspace(t, ctx)
	all := map[string]string{"player-ping": "solo", "infra-isp-ping": "solo", "firewall-snmp": "solo"}
	promURL, promData, stop := startRealProm(t, ctx, promBin, all)

	archivesDir := filepath.Join(t.TempDir(), "archives")
	now := time.Now().UTC()
	opts := archive.Options{Actor: "admin", Now: now, DeployMode: "standalone", PrometheusURL: promURL, PrometheusDataDir: promData, RequireComplete: true}
	m, archDir, err := archive.Create(ctx, st, keys, "solo", archivesDir, opts)
	if err != nil {
		t.Fatalf("complete archive create failed: %v", err)
	}
	ev := m.Components.Metrics.Evidence
	if m.Completeness != archive.CompletenessComplete || !m.Components.Metrics.Included || ev == nil {
		t.Fatalf("expected complete archive with evidence: %+v", m)
	}
	for _, job := range realJobs {
		if ev.SeriesByJob[job.name] < 1 || ev.SamplesByJob[job.name] < 2 {
			t.Fatalf("evidence misses %s: %+v", job.name, ev)
		}
	}
	if ev.WANSeries != 2 || ev.MinTimeMS >= ev.MaxTimeMS || ev.Workspace != "solo" {
		t.Fatalf("evidence: %+v", ev)
	}
	if err := archive.Register(ctx, st, m, archDir); err != nil {
		t.Fatal(err)
	}
	stop()

	// The drill runs later on a fresh Prometheus over the restored TSDB; the
	// evidence is evaluated at the archived instant, so the result does not
	// depend on when the drill happens.
	time.Sleep(2 * time.Second)
	dres, err := archive.RestoreDrillWithOptions(ctx, archDir, keys, filepath.Join(t.TempDir(), "drill.db"), archive.DrillOptions{PrometheusBin: promBin})
	if err != nil {
		t.Fatalf("RestoreDrillWithOptions failed: %v", err)
	}
	if !dres.MetricsRestored || dres.Completeness != archive.CompletenessComplete || dres.MetricsQueries["wan_rx_tx_series"] != 2 {
		t.Fatalf("drill: %+v", dres)
	}
	for _, job := range realJobs {
		if dres.MetricsQueries[job.name] != ev.SeriesByJob[job.name] || dres.MetricsQueries[job.name+":samples"] != ev.SamplesByJob[job.name] {
			t.Fatalf("restored %s differs: %+v vs %+v", job.name, dres.MetricsQueries, ev)
		}
	}
	// Without a Prometheus binary the time series are never queried: the
	// drill fails instead of passing on file extraction alone.
	if _, err := archive.RestoreDrillWithOptions(ctx, archDir, keys, filepath.Join(t.TempDir(), "drill2.db"), archive.DrillOptions{}); !errors.Is(err, archive.ErrMetricsDrillNeedsPrometheus) {
		t.Fatalf("drill without prometheus: %v", err)
	}

	if err := archive.MarkVerified(ctx, st, m.ArchiveID, now); err != nil {
		t.Fatal(err)
	}
	if err := archive.MarkDrill(ctx, st, m.ArchiveID, true, now); err != nil {
		t.Fatal(err)
	}
	elig, err := wsSvc.Eligibility(ctx, "solo")
	if err != nil || !elig.Eligible || elig.Archive != m.ArchiveID || elig.ArchiveCompleteness != "complete" || !elig.MetricsArchived {
		t.Fatalf("complete archive failed to unlock eligibility: %+v err=%v", elig, err)
	}

	// A second non-template Workspace means the shared TSDB scope cannot be proven.
	testutil.Workspace(t, st, "second")
	opts.Now = now.Add(time.Minute)
	if _, _, err := archive.Create(ctx, st, keys, "solo", archivesDir, opts); !errors.Is(err, archive.ErrScopeUnproven) {
		t.Fatalf("expected ErrScopeUnproven with two workspaces, got %v", err)
	}
}

// Counter-examples on real scrapes: a series published for another
// Workspace, or one without Workspace ownership, blocks a complete archive.
// Before the relabel fix both passed: __meta_* never reached the stored
// series, so the scope check saw nothing.
func TestRealPrometheusArchiveScopeCounterExamples(t *testing.T) {
	promBin := findPrometheusBin(t)
	if promBin == "" {
		t.Skip("prometheus binary not installed (set MONITOR_V2_PROM_RELEASE or MONITOR_V2_PROM_BIN in CI)")
	}
	for name, c := range map[string]struct {
		owners map[string]string
		reason string
	}{
		"foreign":      {map[string]string{"player-ping": "solo", "infra-isp-ping": "other-ws", "firewall-snmp": "solo"}, "tsdb_foreign_workspace_series"},
		"unattributed": {map[string]string{"player-ping": "solo", "firewall-snmp": "solo"}, "tsdb_unattributed_series"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			st, keys, _ := disabledWorkspace(t, ctx)
			promURL, promData, _ := startRealProm(t, ctx, promBin, c.owners)
			_, _, err := archive.Create(ctx, st, keys, "solo", filepath.Join(t.TempDir(), "archives"), archive.Options{
				Actor: "admin", Now: time.Now().UTC(), DeployMode: "standalone", PrometheusURL: promURL, PrometheusDataDir: promData, RequireComplete: true,
			})
			if !errors.Is(err, archive.ErrScopeUnproven) || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("want %s, got %v", c.reason, err)
			}
		})
	}
}
