package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
)

const iperfJSON = `{"start":{},"intervals":[{"sum":{"start":0,"end":1,"seconds":1,"bytes":3000000,"bits_per_second":24000000,"retransmits":0}}],
 "end":{"sum_sent":{"seconds":1,"bytes":3000000,"bits_per_second":24000000,"retransmits":1},"sum_received":{"seconds":1,"bytes":2900000,"bits_per_second":23200000}}}`

// keaStub is a minimal Kea Control Agent (basic auth kea/secret).
func keaStub(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "kea" || p != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Command string `json:"command"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Command {
		case "config-get":
			_, _ = w.Write([]byte(`[{"result":0,"arguments":{"Dhcp4":{"subnet4":[{"id":1,"subnet":"10.10.0.0/24","pools":[{"pool":"10.10.0.10 - 10.10.0.209"}],"user-context":{"name":"PLAYERS"}}]}}}]`))
		case "stat-lease4-get":
			_, _ = w.Write([]byte(`[{"result":0,"arguments":{"result-set":{"columns":["subnet-id","total-addresses","assigned-addresses","declined-addresses"],"rows":[[1,200,120,0]]}}}]`))
		case "lease4-get-all":
			_, _ = w.Write([]byte(`[{"result":0,"arguments":{"leases":[{"ip-address":"10.10.0.11","hw-address":"aa:bb:cc:dd:ee:ff","hostname":"pc-1","state":0,"cltt":1700000000,"valid-lft":3600}]}}]`))
		case "version-get":
			_, _ = w.Write([]byte(`[{"result":0,"text":"2.6.1"}]`))
		default:
			_, _ = w.Write([]byte(`[{"result":2,"text":"not supported"}]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestD1Diagnostics: the DHCP pool view is a metrics read; leases, the
// login test, a forced refresh and every iPerf action need
// diagnostics.run (Admin/Operator, CSRF); Kiosk gets none; another
// Workspace sees neither the configuration nor the tasks; iPerf targets
// come from the Workspace whitelist only.
func TestD1Diagnostics(t *testing.T) {
	kea := keaStub(t)
	release := make(chan struct{})
	var calls [][]string
	var mu sync.Mutex
	runner := &iperf.Runner{Path: "/usr/bin/iperf3",
		Resolve: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("23.249.58.14")}, nil
		},
		Exec: func(ctx context.Context, path string, args []string) ([]byte, []byte, error) {
			mu.Lock()
			calls = append(calls, append([]string{path}, args...))
			mu.Unlock()
			select { // a real process ends when its context does
			case <-release:
				return []byte(iperfJSON), nil, nil
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}}
	t.Cleanup(func() { close(release); runner.Shutdown() })
	settings := iperf.Settings{Enabled: true, Servers: []iperf.Server{{Label: "HK", Server: "iperf.example.net", Ports: "5201"}}}
	e := setupWith(t, func(d *httpapi.Deps) {
		d.DHCP = &dhcp.Service{Step: 2 * time.Second, Total: 5 * time.Second,
			Provider: func(_ context.Context, ws string) (dhcp.Config, string, error) {
				if ws != "demo" {
					return dhcp.Config{}, "", nil
				}
				return dhcp.Config{Kind: dhcp.KindKea, URL: kea, Credentials: dhcp.Credentials{Username: "kea", Password: "secret"}}, "r1", nil
			}}
		// As the app wires it: the runner audits start, stop and outcome.
		runner.Audit = func(ctx context.Context, actor, ws, action, object, result string, detail map[string]any) {
			_ = d.Auth.Audit(ctx, actor, ws, action, object, result, detail)
		}
		d.IPerf = runner
		d.IPerfSettings = func(_ context.Context, ws string) (iperf.Settings, error) {
			if ws != "demo" {
				return iperf.Settings{}, nil
			}
			return settings, nil
		}
	})
	root, op, viewer, stranger := e.login("root"), e.login("oper"), e.login("viewer"), e.login("stranger")
	csrf := func(c *client) []string { return []string{"X-CSRF-Token", c.csrf} }
	base := "/api/v2/workspaces/demo/diagnostics"

	// Pool view: a metrics read for every role with the Workspace.
	v := data(viewer.do("GET", base+"/dhcp", nil, 200))
	if v["state"] != "valid" || v["kind"] != "kea" {
		t.Fatalf("dhcp view: %v", v)
	}
	pools := v["dashboard"].(map[string]any)["pools"].([]any)
	if len(pools) != 1 || pools[0].(map[string]any)["name"] != "PLAYERS" || pools[0].(map[string]any)["leased"] != float64(120) {
		t.Fatalf("pools: %v", pools)
	}
	if again := data(viewer.do("GET", base+"/dhcp", nil, 200)); again["cached"] != true {
		t.Fatalf("second read must come from the cache: %v", again)
	}
	// Leases (addresses and MAC), test, refresh: Operator/Admin only.
	viewer.do("POST", base+"/dhcp/leases", nil, 403, csrf(viewer)...)
	viewer.do("POST", base+"/dhcp/test", nil, 403, csrf(viewer)...)
	viewer.do("POST", base+"/dhcp/refresh", nil, 403, csrf(viewer)...)
	op.do("POST", base+"/dhcp/leases", nil, 403) // no CSRF token
	leases := data(op.do("POST", base+"/dhcp/leases", nil, 200, csrf(op)...))
	if b := leases["bindings"].([]any); len(b) != 1 || !strings.Contains(b[0].(map[string]any)["detail"].(string), "aa:bb:cc:dd:ee:ff") {
		t.Fatalf("leases: %v", leases)
	}
	if res := data(root.do("POST", base+"/dhcp/test", nil, 200, csrf(root)...)); res["login"] != true {
		t.Fatalf("test: %v", res)
	}
	// Another Workspace: absent, or unconfigured in its own scope.
	stranger.do("GET", base+"/dhcp", nil, 404)
	if o := data(root.do("GET", "/api/v2/workspaces/other/diagnostics/dhcp", nil, 200)); o["state"] != "unconfigured" || o["dashboard"] != nil {
		t.Fatalf("other workspace view: %v", o)
	}

	// iPerf: never for Viewer; whitelist only; one task; isolation.
	viewer.do("GET", base+"/iperf", nil, 403)
	viewer.do("POST", base+"/iperf", map[string]any{"server": "iperf.example.net"}, 403, csrf(viewer)...)
	st := data(op.do("GET", base+"/iperf", nil, 200))
	if st["enabled"] != true || st["busy"] != false || len(st["servers"].([]any)) != 1 {
		t.Fatalf("iperf status: %v", st)
	}
	bad := op.do("POST", base+"/iperf", map[string]any{"server": "evil.example.org"}, 403, csrf(op)...)
	if bad["error"].(map[string]any)["reason"] != iperf.ErrTargetForbidden {
		t.Fatalf("custom target: %v", bad)
	}
	op.do("POST", base+"/iperf", map[string]any{"server": "iperf.example.net", "cmd": "; rm -rf /"}, 400, csrf(op)...)
	task := data(op.do("POST", base+"/iperf", map[string]any{"server": "iperf.example.net", "duration": 3, "direction": "upload"}, 202, csrf(op)...))
	id := task["task_id"].(string)
	busy := op.do("POST", base+"/iperf", map[string]any{"server": "iperf.example.net"}, 409, csrf(op)...)
	if busy["error"].(map[string]any)["reason"] != iperf.ErrBusy {
		t.Fatalf("second task: %v", busy)
	}
	root.do("GET", "/api/v2/workspaces/other/diagnostics/iperf/"+id, nil, 404)
	root.do("POST", "/api/v2/workspaces/other/diagnostics/iperf/"+id+"/stop", nil, 404, csrf(root)...)
	if o := data(root.do("GET", "/api/v2/workspaces/other/diagnostics/iperf", nil, 200)); o["busy_elsewhere"] != true || o["current"] != nil {
		t.Fatalf("other workspace iperf view: %v", o)
	}
	stopped := data(op.do("POST", base+"/iperf/"+id+"/stop", nil, 200, csrf(op)...))
	if stopped["task_id"] != id {
		t.Fatalf("stop: %v", stopped)
	}
	runner.Wait()
	got := data(op.do("GET", base+"/iperf/"+id, nil, 200))
	if got["state"] != iperf.StateCancelled {
		t.Fatalf("stopped task: %v", got)
	}
	mu.Lock()
	argv := strings.Join(calls[0], " ")
	mu.Unlock()
	if argv != "/usr/bin/iperf3 -c 23.249.58.14 -p 5201 --connect-timeout 3000 -t 3 -P 10 -J" { // V1 default: 10 streams
		t.Fatalf("argv: %s", argv)
	}

	// Kiosk: no diagnostics at all.
	cred := data(op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 600}, 201, csrf(op)...))
	tv := &client{env: e}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)
	tv.do("GET", base+"/dhcp", nil, 403)
	tv.do("GET", base+"/iperf", nil, 403)

	// The audit records who read leases and ran iPerf (no secrets).
	audit := list(root.do("GET", "/api/v2/system/audit?limit=200", nil, 200))
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.(map[string]any)["action"].(string)] = true
	}
	for _, want := range []string{"diagnostics.dhcp.leases", "diagnostics.dhcp.test", "diagnostics.iperf.start", "diagnostics.iperf.stop", "diagnostics.iperf.finish"} {
		if !seen[want] {
			t.Fatalf("audit lacks %s: %v", want, seen)
		}
	}
	raw, _ := json.Marshal(audit)
	if strings.Contains(string(raw), "secret") {
		t.Fatal("audit carries a credential")
	}
}

// Without the runtimes configured the routes answer 503, not a fake view.
func TestD1DiagnosticsDisabled(t *testing.T) {
	e := setup(t)
	op := e.login("oper")
	op.do("GET", "/api/v2/workspaces/demo/diagnostics/dhcp", nil, 503)
	op.do("GET", "/api/v2/workspaces/demo/diagnostics/iperf", nil, 503)
}

// TestD1WANHistoryRoute: a metrics read with validated ranges; the
// identity right decides whether keys and addresses are redacted; Kiosk
// and other Workspaces get nothing; disabled answers 503.
func TestD1WANHistoryRoute(t *testing.T) {
	type call struct {
		ws       string
		req      infra.WANHistoryRequest
		identity bool
	}
	var mu sync.Mutex
	var calls []call
	e := setupWith(t, func(d *httpapi.Deps) {
		d.WANHistory = func(_ context.Context, ws string, req infra.WANHistoryRequest, identity bool) (json.RawMessage, error) {
			mu.Lock()
			calls = append(calls, call{ws, req, identity})
			mu.Unlock()
			return json.RawMessage(`{"start":"s","end":"e","step_seconds":15,"rate_window_seconds":60,"source":"firewall-snmp","partial":false,"lines":[]}`), nil
		}
	})
	root, viewer, stranger := e.login("root"), e.login("viewer"), e.login("stranger")
	base := "/api/v2/workspaces/demo/infra/wan/history"
	viewer.do("GET", base+"?line=wan:a&line=wan:b&range=6h", nil, 200)
	root.do("GET", base+"?line=wan:a&start=2026-12-07T10:00:00Z&end=2026-12-07T11:00:00Z", nil, 200)
	viewer.do("GET", base+"?line=wan:a&range=2d", nil, 400)
	viewer.do("GET", base+"?range=1h", nil, 400)
	viewer.do("GET", base+"?line=1&line=2&line=3&line=4&line=5&range=1h", nil, 400)
	stranger.do("GET", base+"?line=wan:a&range=1h", nil, 404)
	mu.Lock()
	if len(calls) != 2 || calls[0].identity || !calls[1].identity || len(calls[0].req.LineIDs) != 2 || calls[0].req.End.Sub(calls[0].req.Start) != 6*time.Hour {
		t.Fatalf("calls: %+v", calls)
	}
	mu.Unlock()
	op := e.login("oper")
	cred := data(op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 600}, 201, "X-CSRF-Token", op.csrf))
	tv := &client{env: e}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)
	tv.do("GET", base+"?line=wan:a&range=1h", nil, 403)

	off := setup(t)
	off.login("viewer").do("GET", base+"?line=wan:a&range=1h", nil, 503)
}
