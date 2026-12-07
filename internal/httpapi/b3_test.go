package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/topology"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

var ipv4 = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)

// B3 routes over HTTP: Ping view, custom Ping writes, players view and the
// Kiosk tournament projection (RBAC, redaction, no I/O on a GET).
func TestB3PingAndPlayersRoutes(t *testing.T) {
	e := setup(t)
	e.login("oper").do("GET", "/api/v2/workspaces/demo/ping", nil, 503)
	e.login("oper").do("GET", "/api/v2/workspaces/demo/players", nil, 503)

	rd := &emptyReader{}
	pl := &players.Runtime{}
	custom := &ping.CustomStore{Store: e.store}
	rt := ping.NewRuntime(ping.Options{Reader: rd, Custom: custom, Players: pl})
	pl.Ping = rt
	pcfg, err := ping.Validate("demo", ping.WorkspaceFile{
		Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "192.0.2.50", Name: "core"}},
		Custom:  ping.CustomFile{Enabled: true},
		Players: json.RawMessage(`{"enabled":true,"layout":"tournament-64-332","static":["1-1=10.10.1.11"],"macs":{"10.10.1.11":"02:00:00:00:00:01"}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	plc, err := players.Parse(pcfg.Players)
	if err != nil {
		t.Fatal(err)
	}
	pl.Apply(map[string]players.Config{"demo": plc})
	rt.Apply([]ping.Config{pcfg})
	api := httpapi.New(httpapi.Deps{Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Ping: rt, Custom: custom, History: ping.NewHistorian(nil, custom), Players: pl, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	oper, viewer := e2.login("oper"), e2.login("viewer")
	oper.do("GET", "/api/v2/workspaces/demo/ping", nil, 503)
	ctx := context.Background()
	// C-R02: player targets are offered by the players refresh (after
	// validation), then the Ping refresh sees them.
	pl.Refresh(ctx)
	rt.Refresh(ctx, "demo")
	pl.Refresh(ctx)

	// Custom Ping: operator writes (CSRF), viewer cannot.
	change := map[string]any{"name": "dns", "group": "Remote", "kind": "ipv4", "address": "9.9.9.9", "enabled": true}
	viewer.do("POST", "/api/v2/workspaces/demo/ping/custom", change, 403, "X-CSRF-Token", viewer.csrf)
	oper.do("POST", "/api/v2/workspaces/demo/ping/custom", change, 403)
	created := data(oper.do("POST", "/api/v2/workspaces/demo/ping/custom", change, 201, "X-CSRF-Token", oper.csrf))
	id := created["id"].(string)
	oper.do("POST", "/api/v2/workspaces/demo/ping/custom", change, 409, "X-CSRF-Token", oper.csrf)
	bad := map[string]any{"name": "x", "group": "Remote", "kind": "ipv4", "address": "10.10.1.11", "enabled": true}
	// A player address is taken (V1: duplicate of the player network).
	if m := oper.do("POST", "/api/v2/workspaces/demo/ping/custom", bad, 409, "X-CSRF-Token", oper.csrf); !strings.Contains(m["error"].(map[string]any)["message"].(string), "duplicate_ip") {
		t.Fatalf("player address: %v", m)
	}
	bad["address"] = "not-an-ip"
	oper.do("POST", "/api/v2/workspaces/demo/ping/custom", bad, 400, "X-CSRF-Token", oper.csrf)
	oper.do("PATCH", "/api/v2/workspaces/demo/ping/custom/"+id, map[string]any{"expected_revision": 9, "change": change}, 409, "X-CSRF-Token", oper.csrf)
	rt.Refresh(ctx, "demo")
	pl.Refresh(ctx)

	calls := rd.calls.Load()
	full := data(oper.do("GET", "/api/v2/workspaces/demo/ping", nil, 200))
	raw, _ := json.Marshal(full)
	if !strings.Contains(string(raw), "192.0.2.50") || !strings.Contains(string(raw), "10.10.1.11") {
		t.Fatalf("operator view: %s", raw)
	}
	red := viewer.do("GET", "/api/v2/workspaces/demo/ping", nil, 200)
	raw, _ = json.Marshal(red)
	if ipv4.Match(raw) {
		t.Fatalf("viewer sees addresses: %s", raw)
	}
	pv := data(oper.do("GET", "/api/v2/workspaces/demo/players", nil, 200))
	if pv["layout"].(map[string]any)["id"] != "tournament-64-332" || len(pv["teams"].([]any)) != 16 {
		t.Fatalf("players: %v", pv["layout"])
	}
	raw, _ = json.Marshal(viewer.do("GET", "/api/v2/workspaces/demo/players", nil, 200))
	if ipv4.Match(raw) || strings.Contains(string(raw), "02:00:00:00:00:01") {
		t.Fatalf("viewer players view leaks identity values: %s", raw)
	}
	e2.login("stranger").do("GET", "/api/v2/workspaces/demo/players", nil, 404)
	// Kiosk: projection only.
	cred := data(oper.do("POST", "/api/v2/workspaces/demo/kiosk-credentials", map[string]int{"ttl_seconds": 3600}, 201, "X-CSRF-Token", oper.csrf))
	tv := &client{env: &e2}
	tv.do("POST", "/api/v2/auth/kiosk", map[string]string{"token": cred["token"].(string)}, 200)
	proj := tv.do("GET", "/api/v2/workspaces/demo/projections/tournament", nil, 200)
	raw, _ = json.Marshal(proj)
	if ipv4.Match(raw) || strings.Contains(string(raw), "02:00") || strings.Contains(string(raw), "evidence") || !strings.Contains(string(raw), `"rows"`) {
		t.Fatalf("kiosk projection: %s", raw)
	}
	tv.do("GET", "/api/v2/workspaces/demo/players", nil, 403)
	tv.do("GET", "/api/v2/workspaces/demo/ping", nil, 403)
	tv.do("POST", "/api/v2/workspaces/demo/ping/custom", change, 403)
	if rd.calls.Load() != calls {
		t.Fatal("a GET queried Prometheus")
	}
	// Delete with the expected revision.
	oper.do("DELETE", "/api/v2/workspaces/demo/ping/custom/"+id+"?expected_revision=1", nil, 204, "X-CSRF-Token", oper.csrf)
}

// B3-6 over HTTP: published topology, Inspector, change log, replay.
func TestB3TopologyRoutes(t *testing.T) {
	e := setup(t)
	rec := &topology.Recorder{Store: e.store}
	rt := &topology.Runtime{Store: e.store, Recorder: rec}
	rt.Apply(map[string]topology.Config{"demo": {Enabled: true, RefreshSeconds: 15}})
	api := httpapi.New(httpapi.Deps{Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Topology: rt, TopologyLog: rec, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	oper, viewer := e2.login("oper"), e2.login("viewer")
	oper.do("GET", "/api/v2/workspaces/demo/topology", nil, 503)
	if err := rt.RefreshOne(context.Background(), "demo"); err != nil {
		t.Fatal(err)
	}
	v := data(oper.do("GET", "/api/v2/workspaces/demo/topology", nil, 200))
	nodes := v["nodes"].([]any)
	if len(nodes) == 0 || v["seq"].(float64) < 1 {
		t.Fatalf("topology: %v", v)
	}
	for _, n := range nodes {
		if n.(map[string]any)["kind"] == "ap" {
			t.Fatal("AP node")
		}
	}
	id := nodes[0].(map[string]any)["id"].(string)
	in := data(oper.do("GET", "/api/v2/workspaces/demo/topology/nodes/"+id, nil, 200))
	if in["node"].(map[string]any)["id"] != id {
		t.Fatalf("inspector: %v", in)
	}
	oper.do("GET", "/api/v2/workspaces/demo/topology/nodes/nope", nil, 404)
	ch := data(viewer.do("GET", "/api/v2/workspaces/demo/topology/changes?after_seq=0", nil, 200))
	if len(ch["changes"].([]any)) == 0 {
		t.Fatal("empty change log")
	}
	viewer.do("GET", "/api/v2/workspaces/demo/topology/changes?after_seq=-1", nil, 400)
	at := data(viewer.do("GET", "/api/v2/workspaces/demo/topology/at?time="+time.Now().UTC().Format(time.RFC3339Nano), nil, 200))
	raw, _ := json.Marshal(at)
	if at["seq"].(float64) < 1 || ipv4.Match(raw) {
		t.Fatalf("replay: %s", raw)
	}
	viewer.do("GET", "/api/v2/workspaces/demo/topology/at?time=2000-01-01T00:00:00Z", nil, 404)
	viewer.do("GET", "/api/v2/workspaces/demo/topology/at?time=x", nil, 400)
	e2.login("stranger").do("GET", "/api/v2/workspaces/demo/topology", nil, 404)
}
