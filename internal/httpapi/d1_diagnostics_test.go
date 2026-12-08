package httpapi_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"golang.org/x/crypto/ssh"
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
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	advance := func(d time.Duration) { clkMu.Lock(); now = now.Add(d); clkMu.Unlock() }
	e := setupWith(t, func(d *httpapi.Deps) {
		d.DHCP = &dhcp.Service{
			Step:  2 * time.Second,
			Total: 5 * time.Second,
			Now:   func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now },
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

	// Immediate leases within 30 s cooldown must fail with HTTP 429 + Retry-After header.
	rl := op.do("POST", base+"/dhcp/leases", nil, 429, csrf(op)...)
	if errObj := rl["error"].(map[string]any); errObj["code"] != "rate_limited" || errObj["reason"] != dhcp.ErrRateLimited {
		t.Fatalf("expected 429 rate_limited reason, got %v", rl)
	}
	req429, _ := http.NewRequest("POST", e.server.URL+base+"/dhcp/leases", nil)
	req429.AddCookie(op.cookie)
	req429.Header.Set("X-CSRF-Token", op.csrf)
	resp429, err := e.server.Client().Do(req429)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp429.Body.Close()
	if resp429.StatusCode != 429 || resp429.Header.Get("Retry-After") != "30" {
		t.Fatalf("expected 429 Retry-After=30, got status=%d Retry-After=%q", resp429.StatusCode, resp429.Header.Get("Retry-After"))
	}

	advance(31 * time.Second)
	leases := data(op.do("POST", base+"/dhcp/leases", nil, 200, csrf(op)...))
	if b := leases["bindings"].([]any); len(b) != 1 || !strings.Contains(b[0].(map[string]any)["detail"].(string), "aa:bb:cc:dd:ee:ff") {
		t.Fatalf("leases: %v", leases)
	}
	advance(31 * time.Second)
	if res := data(root.do("POST", base+"/dhcp/test", nil, 200, csrf(root)...)); res["login"] != true {
		t.Fatalf("test: %v", res)
	}
	advance(31 * time.Second)
	if rf := data(op.do("POST", base+"/dhcp/refresh", nil, 200, csrf(op)...)); rf["cached"] != false {
		t.Fatalf("refresh: %v", rf)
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

	// The audit records who read leases, refresh, test and ran iPerf (no secrets).
	audit := list(root.do("GET", "/api/v2/system/audit?limit=200", nil, 200))
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.(map[string]any)["action"].(string)] = true
	}
	for _, want := range []string{"diagnostics.dhcp.refresh", "diagnostics.dhcp.leases", "diagnostics.dhcp.test", "diagnostics.iperf.start", "diagnostics.iperf.stop", "diagnostics.iperf.finish"} {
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

func startHTTPTestSSH(t *testing.T) (host string, port int, pubLine, fp string, authCount *atomic.Int32) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pub := signer.PublicKey()
	pubLine = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	fp = ssh.FingerprintSHA256(pub)
	authCount = &atomic.Int32{}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var sc ssh.ServerConfig
				sc.AddHostKey(signer)
				sc.PasswordCallback = func(m ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
					authCount.Add(1)
					if m.User() == "admin" && string(pass) == "ssh-secret" {
						return nil, nil
					}
					return nil, context.Canceled
				}
				sConn, chans, reqs, err := ssh.NewServerConn(conn, &sc)
				if err != nil {
					return
				}
				defer sConn.Close()
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, reqCh, err := nch.Accept()
					if err != nil {
						return
					}
					go func() {
						for req := range reqCh {
							if req.WantReply {
								_ = req.Reply(req.Type == "pty-req" || req.Type == "shell", nil)
							}
						}
					}()
					_, _ = io.WriteString(ch, "\r\nCoreSW# ")
					buf := make([]byte, 512)
					n, _ := ch.Read(buf)
					if strings.Contains(string(buf[:n]), "show privilege") {
						_, _ = io.WriteString(ch, "show privilege\r\nCurrent privilege level is 15\r\nCoreSW# ")
					}
					_ = ch.Close()
				}
			}(c)
		}
	}()
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	for _, ch := range pStr {
		port = port*10 + int(ch-'0')
	}
	return h, port, pubLine, fp, authCount
}

func TestD1DiagnosticsSSHHostKeyProbeAndErrors(t *testing.T) {
	host, port, pubLine, fp, authCount := startHTTPTestSSH(t)
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(otherPriv)
	otherFP := ssh.FingerprintSHA256(otherSigner.PublicKey())
	otherLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(otherSigner.PublicKey())))

	now := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	advance := func(d time.Duration) { clkMu.Lock(); now = now.Add(d); clkMu.Unlock() }

	var cfgMu sync.Mutex
	curKey := ""
	rev := 1
	e := setupWith(t, func(d *httpapi.Deps) {
		d.DHCP = &dhcp.Service{
			Step:  2 * time.Second,
			Total: 5 * time.Second,
			Now:   func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return now },
			Provider: func(_ context.Context, ws string) (dhcp.Config, string, error) {
				if ws != "demo" {
					return dhcp.Config{}, "", nil
				}
				cfgMu.Lock()
				defer cfgMu.Unlock()
				return dhcp.Config{
					Kind:       dhcp.KindCiscoSSH,
					Address:    host,
					Port:       port,
					SSHHostKey: curKey,
					Credentials: dhcp.Credentials{
						Username: "admin",
						Password: "ssh-secret",
					},
				}, "g1:r" + string(rune('0'+rev)), nil
			},
		}
	})
	op, viewer, root := e.login("oper"), e.login("viewer"), e.login("root")
	csrf := func(c *client) []string { return []string{"X-CSRF-Token", c.csrf} }
	base := "/api/v2/workspaces/demo/diagnostics"

	// RBAC & CSRF for probe endpoint (Viewer/Kiosk/no-CSRF refused).
	viewer.do("POST", base+"/dhcp/ssh-hostkey/probe", map[string]any{"address": host, "port": port}, 403, csrf(viewer)...)
	op.do("POST", base+"/dhcp/ssh-hostkey/probe", map[string]any{"address": host, "port": port}, 403)
	cred := data(op.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 600}, 201, csrf(op)...))
	tv := &client{env: e}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)
	tv.do("POST", base+"/dhcp/ssh-hostkey/probe", map[string]any{"address": host, "port": port}, 403)

	// Valid probe captures host key without authentication attempts.
	probe := data(op.do("POST", base+"/dhcp/ssh-hostkey/probe", map[string]any{"address": host, "port": port}, 200, csrf(op)...))
	if probe["status"] != "untrusted" || probe["fingerprint_sha256"] != fp || probe["public_key"] != pubLine || authCount.Load() != 0 {
		t.Fatalf("unexpected probe: %+v authCount=%d", probe, authCount.Load())
	}
	op.do("POST", base+"/dhcp/ssh-hostkey/probe", map[string]any{"address": "bad host!"}, 400, csrf(op)...)

	// Empty SSH host key fails fast cleanly with untrusted error without consuming cooldown or authenticating.
	advance(31 * time.Second)
	v := data(op.do("GET", base+"/dhcp", nil, 200))
	if v["state"] != "error" || v["ssh_host_key_status"] != "untrusted" || v["error"] != dhcp.ErrHostKeyUntrusted {
		t.Fatalf("expected untrusted view: %+v", v)
	}
	unt := op.do("POST", base+"/dhcp/test", nil, 503, csrf(op)...)
	if unt["error"].(map[string]any)["reason"] != dhcp.ErrHostKeyUntrusted || authCount.Load() != 0 {
		t.Fatalf("expected dhcp_host_key_untrusted, got %+v authCount=%d", unt, authCount.Load())
	}

	// Mismatched SSH host key returns 503 with expected/observed fingerprints and 0 auth attempts.
	cfgMu.Lock()
	curKey = otherLine
	rev++
	cfgMu.Unlock()
	mis := op.do("POST", base+"/dhcp/test", nil, 503, csrf(op)...)
	errObj := mis["error"].(map[string]any)
	params := errObj["params"].(map[string]any)
	if errObj["reason"] != dhcp.ErrHostKeyMismatch || params["expected_fingerprint"] != otherFP || params["observed_fingerprint"] != fp || authCount.Load() != 0 {
		t.Fatalf("expected mismatch params, got %+v authCount=%d", mis, authCount.Load())
	}

	// Trusted host key succeeds after 30 s cooldown.
	cfgMu.Lock()
	curKey = pubLine
	rev++
	cfgMu.Unlock()
	advance(31 * time.Second)
	okRes := data(root.do("POST", base+"/dhcp/test", nil, 200, csrf(root)...))
	if okRes["login"] != true || okRes["privileged"] != true || okRes["host_key_fingerprint"] != fp {
		t.Fatalf("expected ssh test success: %+v", okRes)
	}

	// Probe endpoint recorded in audit without secrets.
	audit := list(root.do("GET", "/api/v2/system/audit?limit=100", nil, 200))
	rawAudit, _ := json.Marshal(audit)
	if !strings.Contains(string(rawAudit), "diagnostics.dhcp.ssh_hostkey_probe") || strings.Contains(string(rawAudit), "ssh-secret") {
		t.Fatalf("audit check failed: %s", string(rawAudit))
	}
}

func TestD1DHCPHangDoesNotBlockCoreViews(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				once.Do(func() { close(started) })
				<-gate
			}(c)
		}
	}()
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p := 0
	for _, ch := range pStr {
		p = p*10 + int(ch-'0')
	}

	e := setup(t)
	f := &sseDomains{v: map[string]int64{live.DomainPing: 1, live.DomainPlayers: 1, live.DomainHealth: 1}}
	comp := live.NewComposer(f.sources(), nil)
	comp.SetWorkspaces([]string{"demo"})
	comp.ComposeOne("demo")
	api := httpapi.New(httpapi.Deps{
		Store:      e.store,
		Auth:       e.auth,
		Workspaces: workspace.New(e.store),
		Inventory:  e.inv,
		Snapshots:  e.hub,
		Live:       comp,
		SSE:        httpapi.SSEOptions{MaxPerPrincipal: 4, Revalidate: time.Second, Heartbeat: time.Hour, QueueSize: 2},
		DHCP: &dhcp.Service{
			Step:  2 * time.Second,
			Total: 5 * time.Second,
			Provider: func(_ context.Context, ws string) (dhcp.Config, string, error) {
				if ws != "demo" {
					return dhcp.Config{}, "", nil
				}
				return dhcp.Config{Kind: dhcp.KindCiscoTelnet, Address: h, Port: p, Credentials: dhcp.Credentials{Username: "admin", Password: "pw"}}, "g1:r1", nil
			},
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready:  func(context.Context) map[string]string { return map[string]string{"storage": "ok"} },
	})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	op, viewer := e2.login("oper"), e2.login("viewer")

	doneDHCP := make(chan struct{})
	go func() {
		defer close(doneDHCP)
		_ = op.do("GET", "/api/v2/workspaces/demo/diagnostics/dhcp", nil, 200)
	}()
	<-started

	start := time.Now()
	viewer.do("GET", "/healthz", nil, 200)
	viewer.do("GET", "/readyz", nil, 200)
	viewer.do("GET", "/api/v2/workspaces/demo/snapshot", nil, 200)
	viewer.do("GET", "/api/v2/workspaces/demo/live", nil, 200)
	resp, ch, stopSSE := stream(t, srv.URL+"/api/v2/workspaces/demo/stream", viewer)
	if resp.StatusCode != 200 {
		t.Fatalf("SSE status during DHCP hang: %d", resp.StatusCode)
	}
	_ = next(t, ch, "snapshot")
	stopSSE()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("core endpoints blocked while DHCP hung: %v", elapsed)
	}

	close(gate)
	<-doneDHCP
}
