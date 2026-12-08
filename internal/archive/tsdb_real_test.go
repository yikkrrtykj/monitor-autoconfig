package archive_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestRealPrometheusArchiveTSDB(t *testing.T) {
	promBin := findPrometheusBin(t)
	if promBin == "" {
		t.Skip("prometheus binary not installed (set MONITOR_V2_PROM_RELEASE or MONITOR_V2_PROM_BIN in CI)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Mock scrape endpoint simulating player-ping, infra-isp-ping, and firewall-snmp.
	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		switch r.URL.Path {
		case "/player":
			fmt.Fprintln(w, `probe_success{workspace_id="solo",display_name="Seat-1"} 1`)
			fmt.Fprintln(w, `probe_duration_seconds{workspace_id="solo",display_name="Seat-1"} 0.002`)
		case "/isp":
			fmt.Fprintln(w, `probe_success{workspace_id="solo",display_name="ISP-A"} 1`)
		case "/snmp":
			fmt.Fprintln(w, `ifHCInOctets{workspace_id="solo",ifName="wan0",ifIndex="1"} 123456`)
			fmt.Fprintln(w, `ifHCOutOctets{workspace_id="solo",ifName="wan0",ifIndex="1"} 654321`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer metricsSrv.Close()

	metricsTarget := strings.TrimPrefix(metricsSrv.URL, "http://")
	promDir := t.TempDir()
	promData := filepath.Join(promDir, "data")
	if err := os.MkdirAll(promData, 0o700); err != nil {
		t.Fatal(err)
	}
	promCfg := fmt.Sprintf(`global:
  scrape_interval: 250ms
scrape_configs:
  - job_name: player-ping
    metrics_path: /player
    static_configs:
      - targets: [%q]
  - job_name: infra-isp-ping
    metrics_path: /isp
    static_configs:
      - targets: [%q]
  - job_name: firewall-snmp
    metrics_path: /snmp
    static_configs:
      - targets: [%q]
`, metricsTarget, metricsTarget, metricsTarget)
	promCfgFile := filepath.Join(promDir, "prometheus.yml")
	if err := os.WriteFile(promCfgFile, []byte(promCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	promAddr := ln.Addr().String()
	_ = ln.Close()
	promURL := "http://" + promAddr

	var promLog bytes.Buffer
	cmd := exec.CommandContext(ctx, promBin,
		"--config.file="+promCfgFile,
		"--storage.tsdb.path="+promData,
		"--web.listen-address="+promAddr,
		"--web.enable-admin-api",
		"--log.level=warn",
	)
	cmd.Stdout = &promLog
	cmd.Stderr = &promLog
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopProm := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
		}
	}
	defer stopProm()

	hc := &http.Client{Timeout: 3 * time.Second}
	deadline := time.Now().Add(30 * time.Second)
	scraped := false
	for time.Now().Before(deadline) {
		r1, err1 := hc.Get(promURL + `/api/v1/query?query=count({job="player-ping"})`)
		r2, err2 := hc.Get(promURL + `/api/v1/query?query=count({job="infra-isp-ping"})`)
		r3, err3 := hc.Get(promURL + `/api/v1/query?query=count({job="firewall-snmp",__name__=~"ifHCInOctets|ifHCOutOctets"})`)
		ok := func(resp *http.Response, err error) bool {
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(resp.Body)
			return resp.StatusCode == 200 && strings.Contains(buf.String(), `"value":[`)
		}
		if ok(r1, err1) && ok(r2, err2) && ok(r3, err3) {
			scraped = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !scraped {
		t.Fatalf("prometheus never scraped initial series: %s", promLog.String())
	}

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
	lc, err := wsSvc.Transition(ctx, authSvc.TrustedGuard(adm, auth.ActionWorkspaceManage), "solo", workspace.TransitionRequest{To: "disabled", ExpectedGeneration: 1}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	archivesDir := filepath.Join(t.TempDir(), "archives")
	now := time.Now().UTC()
	m, archDir, err := archive.Create(ctx, st, keys, "solo", archivesDir, archive.Options{
		Actor:             "admin",
		Now:               now,
		DeployMode:        "standalone",
		PrometheusURL:     promURL,
		PrometheusDataDir: promData,
		RequireComplete:   true,
	})
	if err != nil {
		t.Fatalf("complete archive create failed: %v", err)
	}
	if m.Completeness != archive.CompletenessComplete || !m.Components.Metrics.Included {
		t.Fatalf("expected complete archive: %+v", m)
	}
	if err := archive.Register(ctx, st, m, archDir); err != nil {
		t.Fatal(err)
	}
	stopProm()
	cmd.Process = nil

	// Verify + isolated restore drill using a fresh Prometheus process over restored TSDB.
	drillDB := filepath.Join(t.TempDir(), "drill.db")
	dres, err := archive.RestoreDrillWithOptions(ctx, archDir, keys, drillDB, archive.DrillOptions{
		PrometheusBin: promBin,
	})
	if err != nil {
		t.Fatalf("RestoreDrillWithOptions failed: %v", err)
	}
	if !dres.MetricsRestored || dres.Completeness != archive.CompletenessComplete {
		t.Fatalf("drill did not restore metrics: %+v", dres)
	}
	for _, key := range []string{"player-ping", "infra-isp-ping", "firewall-snmp", "firewall-snmp-wan"} {
		if dres.MetricsQueries[key] < 1 {
			t.Fatalf("restored TSDB missing metric query %s: %+v", key, dres.MetricsQueries)
		}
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

	// Adding a second non-template Workspace prevents proving Standalone single-Workspace TSDB scope.
	testutil.Workspace(t, st, "second")
	_, _, err = archive.Create(ctx, st, keys, "solo", archivesDir, archive.Options{
		Actor:             "admin",
		Now:               now.Add(time.Minute),
		DeployMode:        "standalone",
		PrometheusURL:     promURL,
		PrometheusDataDir: promData,
		RequireComplete:   true,
	})
	if !errors.Is(err, archive.ErrScopeUnproven) {
		t.Fatalf("expected ErrScopeUnproven with two workspaces (gen %d), got %v", lc.Generation, err)
	}
}
