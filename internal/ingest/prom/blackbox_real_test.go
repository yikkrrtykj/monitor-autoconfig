package prom

import (
	"os"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
)

// TestRealBlackbox runs the B1 ICMP templates against a real, isolated
// Blackbox Exporter and Prometheus (loopback only) configured by
// tools/v2/blackbox_isolated.sh from the V1 generator
// (librenms+grafana/prometheus-gen-config.sh) with these targets:
//
//	infra-core-ping 127.0.0.1  replies
//	infra-fw-ping   192.0.2.1  TEST-NET-1, never replies (real ICMP loss)
//	infra-srv-ping  127.0.0.2  its Blackbox address is closed (exporter down)
//	app-http        127.0.0.3  http_2xx against a closed port (app failure)
//
// It needs MONITOR_V2_BLACKBOX_PROM_URL; CI asserts that it PASSes.
func TestRealBlackbox(t *testing.T) {
	base := os.Getenv("MONITOR_V2_BLACKBOX_PROM_URL")
	if base == "" {
		t.Skip("isolated Blackbox/Prometheus not provided")
	}
	limits := DefaultLimits()
	limits.Timeout = 5 * time.Second
	e := newTestEnv(t, limits)
	client, err := NewClient(base, limits)
	if err != nil {
		t.Fatal(err)
	}
	client.lookback = e.svc.opts.LookbackDelta
	e.svc.client = client
	now := time.Now().UTC().Truncate(time.Second)
	e.now = now
	from := now.Add(-time.Hour)
	e.device(t, "ws-new", "core", "127.0.0.1", from, nil)
	e.device(t, "ws-new", "fw", "192.0.2.1", from, nil)
	e.device(t, "ws-new", "srv", "127.0.0.2", from, nil)
	e.device(t, "ws-new", "app", "127.0.0.3", from, nil)
	svc, err := auth.NewServicePrincipal("b1-prom-adapter", "ws-new", auth.ActionMetricsRead)
	if err != nil {
		t.Fatal(err)
	}
	query := func(p auth.Principal, tpl, device string) *Result {
		t.Helper()
		r, err := e.svc.Query(ctx, p, "ws-new", Request{Template: tpl, DeviceID: device, Start: now.Add(-2 * time.Minute), End: now, Step: 15 * time.Second})
		if err != nil {
			t.Fatalf("%s %s: %v", tpl, device, err)
		}
		return r
	}
	values := func(r *Result, name string) (int, map[float64]int) {
		for _, s := range r.Series {
			if s.Name == name {
				m := map[float64]int{}
				for _, p := range s.Points {
					m[p.V]++
				}
				return len(s.Points), m
			}
		}
		t.Fatalf("series %s missing", name)
		return 0, nil
	}
	quality := func(r *Result, name string) string {
		for _, s := range r.Series {
			if s.Name == name {
				return s.Quality
			}
		}
		return ""
	}

	// Reply: every point 1, scrape 1, fresh source.
	r := query(svc, "icmp_core", "core")
	if n, m := values(r, "reply"); n == 0 || m[1] != n {
		t.Fatalf("core reply: %d points %v", n, m)
	}
	if n, m := values(r, "scrape"); n == 0 || m[1] != n {
		t.Fatalf("core scrape: %d points %v", n, m)
	}
	if q := quality(r, "reply"); q != "ok" {
		t.Fatalf("core reply quality %s", q)
	}
	// Real loss: the exporter answered (scrape 1) and the probe failed (0).
	// Some sandboxes answer every raw ICMP echo themselves; the script
	// checks the environment first and CI requires the verified line.
	r = query(svc, "icmp_fw", "fw")
	if n, m := values(r, "scrape"); n == 0 || m[1] != n {
		t.Fatalf("fw scrape: %d points %v", n, m)
	}
	if os.Getenv("MONITOR_V2_BLACKBOX_FAKE_ICMP") == "1" {
		t.Log("ICMP LOSS CASE NOT VERIFIED: this environment answers ICMP to TEST-NET-1")
	} else {
		if n, m := values(r, "reply"); n == 0 || m[0] != n {
			t.Fatalf("fw reply: %d points %v", n, m)
		}
		t.Log("ICMP LOSS CASE VERIFIED")
	}
	// Exporter down: no probe sample at all (Unknown), never a zero; the
	// scrape series says why.
	r = query(svc, "icmp_srv", "srv")
	if n, _ := values(r, "reply"); n != 0 || quality(r, "reply") != "no_data" {
		t.Fatalf("exporter down must be Unknown: %d points, quality %s", n, quality(r, "reply"))
	}
	if n, m := values(r, "scrape"); n == 0 || m[0] != n {
		t.Fatalf("srv scrape: %d points %v", n, m)
	}
	// Application probe failure: the http_2xx series exists with 0, but no
	// ICMP template reads it.
	raw, err := client.QueryInstant(ctx, `probe_success{job="app-http",target_ip="127.0.0.3"}`, now)
	if err != nil || len(raw) != 1 || raw[0].Samples[0].V != 0 {
		t.Fatalf("app probe fixture not present: %v %v", raw, err)
	}
	for _, tpl := range []string{"icmp_core", "icmp_dist", "icmp_fw", "icmp_fw_unit", "icmp_srv"} {
		r = query(svc, tpl, "app")
		if n, _ := values(r, "reply"); n != 0 {
			t.Fatalf("%s read the application probe as ICMP: %d points", tpl, n)
		}
	}
	// The display name in instance is not identity: binding by instance
	// would find nothing (V1 relabels instance to display_name).
	raw, err = client.QueryInstant(ctx, `probe_success{job="infra-core-ping",instance="127.0.0.1"}`, now)
	if err != nil || len(raw) != 0 {
		t.Fatalf("instance must carry the display name, not the address: %v %v", raw, err)
	}
	// The service principal is scoped to its Workspace.
	other, _ := auth.NewServicePrincipal("b1-prom-adapter", "ws-old", auth.ActionMetricsRead)
	_, err = e.svc.Query(ctx, other, "ws-new", Request{Template: "icmp_core", DeviceID: "core", Start: now.Add(-2 * time.Minute), End: now, Step: 15 * time.Second})
	wantCode(t, err, apperr.CodeForbidden)
}
