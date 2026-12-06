package httpapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/topology"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

type staticPingReader struct{}

func (staticPingReader) QueryRawSamples(_ context.Context, _ string, at time.Time) ([]prom.RawSeries, error) {
	lbl := func(name string) map[string]string {
		m := map[string]string{"__name__": name, "job": "infra-core-ping", "target_ip": "192.0.2.1", "instance": "192.0.2.1"}
		if name == "probe_icmp_duration_seconds" {
			m["phase"] = "rtt"
		}
		return m
	}
	t0 := at.Add(-time.Minute)
	return []prom.RawSeries{
		{Labels: lbl("up"), Samples: []prom.Sample{{T: float64(t0.Unix()), V: 1}}},
		{Labels: lbl("probe_success"), Samples: []prom.Sample{{T: float64(t0.Unix()), V: 1}}},
		{Labels: lbl("probe_icmp_duration_seconds"), Samples: []prom.Sample{{T: float64(t0.Unix()), V: 0.004}}},
	}, nil
}

func (staticPingReader) QueryRange(context.Context, string, time.Time, time.Time, time.Duration) ([]prom.RawSeries, error) {
	return nil, nil
}

// B3-R01 HTTP: JSON and CSV history share post-query revalidation (auth/role/session
// revocation, workspace deactivation, ConfigGen change, and deleted target redaction).
func TestB3PingHTTPPostQueryRevalidationJSONAndCSV(t *testing.T) {
	e := setup(t)
	now := time.Now().UTC()
	cs := &ping.CustomStore{Store: e.store, Now: func() time.Time { return now }}

	var hook atomic.Value
	rt := ping.NewRuntime(ping.Options{
		Reader:          staticPingReader{},
		Custom:          cs,
		Attributor:      infra.StoreAttributor{Store: e.store},
		ActiveWorkspace: collect.StoreChecker(e.store.Reader()),
		Now:             func() time.Time { return now },
	})
	cfg, err := ping.Validate("demo", ping.WorkspaceFile{
		Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "192.0.2.1", Name: "core"}},
		Custom:  ping.CustomFile{Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt.Apply([]ping.Config{cfg})
	rt.Refresh(ctx, "demo")

	hist := &ping.Historian{
		Reader:     staticPingReader{},
		Windows:    cs,
		Custom:     cs,
		Attributor: infra.StoreAttributor{Store: e.store},
		Store:      e.store,
		Claims:     rt.TargetClaims,
		Retention:  ping.MaxHistorySpan,
		Timeout:    5 * time.Second,
		Now:        func() time.Time { return now },
	}
	hist.Init()

	api := httpapi.New(httpapi.Deps{
		Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Ping: rt, Custom: cs, History: hist,
		HistoryAfterReadHook: func() {
			if fn, ok := hook.Load().(func()); ok && fn != nil {
				fn()
			}
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
		Ready:  func(context.Context) map[string]string { return map[string]string{"storage": "ok"} },
	})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	oper, viewer := e2.login("oper"), e2.login("viewer")

	// Create and then delete a custom target via HTTP so viewer deleted-target history & redaction are exercised.
	created := data(oper.do("POST", "/api/v2/workspaces/demo/ping/custom", map[string]any{
		"name": "hist-del", "group": "Server", "kind": "ipv4", "address": "10.10.20.89", "enabled": true,
	}, 201, "X-CSRF-Token", oper.csrf))
	delID := created["id"].(string)
	now = now.Add(2 * time.Minute)
	oper.do("DELETE", fmt.Sprintf("/api/v2/workspaces/demo/ping/custom/%s?expected_revision=%d", delID, int64(created["revision"].(float64))), nil, 204, "X-CSRF-Token", oper.csrf)

	// Deleted custom target history works AND redacts IPv4 address for viewer!
	vHist := data(viewer.do("GET", "/api/v2/workspaces/demo/ping/history?target=custom:"+delID+"&range=1h", nil, 200))
	rawJSON, _ := json.Marshal(vHist)
	if strings.Contains(string(rawJSON), "10.10.20.89") {
		t.Fatalf("deleted custom history leaked unredacted IP to viewer: %s", rawJSON)
	}

	rawCSV := func(c *client, path string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", e2.server.URL+path, nil)
		req.AddCookie(c.cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	liveURL := "/api/v2/workspaces/demo/ping/history?target=infra-core-ping|192.0.2.1&range=1h"
	csvURL := "/api/v2/workspaces/demo/ping/history.csv?target=infra-core-ping|192.0.2.1&range=1h"

	// 1. Mid-query ConfigGen change -> 409 for BOTH JSON and CSV.
	var cfgStep atomic.Int64
	hook.Store(func() {
		cfg2 := cfg
		cfg2.RTTMs = 200 + float64(cfgStep.Add(1))*10
		rt.Apply([]ping.Config{cfg2})
		rt.Refresh(ctx, "demo")
	})
	oper.do("GET", liveURL, nil, 409)
	resp, body := rawCSV(oper, csvURL)
	if resp.StatusCode != 409 || strings.Contains(body, "infra-core-ping") {
		t.Fatalf("CSV config change mid-query: status=%d body=%s", resp.StatusCode, body)
	}

	// 2. Mid-query workspace deactivation -> 409 for BOTH JSON and CSV, then restore active.
	setWS := func(status string) {
		_ = e.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE workspaces SET status=? WHERE id='demo'`, status)
			return err
		})
	}
	hook.Store(func() { setWS("inactive") })
	oper.do("GET", liveURL, nil, 409)
	setWS("active")
	resp, body = rawCSV(oper, csvURL)
	if resp.StatusCode != 409 || strings.Contains(body, "infra-core-ping") {
		t.Fatalf("CSV ws inactive mid-query: status=%d body=%s", resp.StatusCode, body)
	}
	setWS("active")

	// 3. Mid-query session/role revocation -> 403 for BOTH JSON and CSV.
	vPing := data(viewer.do("GET", "/api/v2/workspaces/demo/ping", nil, 200))
	vKey := vPing["targets"].([]any)[0].(map[string]any)["key"].(string)
	viewerURL := "/api/v2/workspaces/demo/ping/history?target=" + url.QueryEscape(vKey) + "&range=1h"
	viewerCSV := "/api/v2/workspaces/demo/ping/history.csv?target=" + url.QueryEscape(vKey) + "&range=1h"
	var uid string
	if err := e.store.Reader().QueryRow(`SELECT id FROM principals WHERE username='viewer'`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	hook.Store(func() {
		if err := e.auth.Revoke(ctx, "test", uid, auth.RoleViewer, "demo"); err != nil {
			t.Errorf("revoke viewer: %v", err)
		}
	})
	viewer.do("GET", viewerURL, nil, 403)

	// Re-grant viewer, re-login cleanly, and verify CSV revokes mid-query as well.
	if err := e.auth.Grant(ctx, "test", uid, auth.RoleViewer, "demo"); err != nil {
		t.Fatal(err)
	}
	viewer2 := e2.login("viewer")
	hook.Store(func() {
		if err := e.auth.Revoke(ctx, "test", uid, auth.RoleViewer, "demo"); err != nil {
			t.Errorf("revoke viewer for csv: %v", err)
		}
	})
	resp, body = rawCSV(viewer2, viewerCSV)
	if resp.StatusCode != 403 || strings.Contains(body, "infra-core-ping") {
		t.Fatalf("CSV role revoke mid-query: status=%d body=%s", resp.StatusCode, body)
	}
}

// B3-R02 HTTP: creating a custom target holding another Workspace's B0 address is rejected.
func TestB3CustomPolicyCrossWSB0HolderRejected(t *testing.T) {
	e := setup(t)
	nowS := timefmt.Format(time.Now().UTC().Add(-time.Minute))
	err := e.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES ('other', 'other-dev', 'server', 'server', 'verified', 'active', 'other-dev', ?, ?)`, nowS, nowS); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to)
			VALUES ('other', 'other-dev', '10.10.20.77', 'snmp', ?, NULL)`, nowS)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	cs := &ping.CustomStore{Store: e.store}
	rt := ping.NewRuntime(ping.Options{Custom: cs, Attributor: infra.StoreAttributor{Store: e.store}})
	cfg, _ := ping.Validate("demo", ping.WorkspaceFile{Custom: ping.CustomFile{Enabled: true}})
	rt.Apply([]ping.Config{cfg})
	rt.Refresh(ctx, "demo")

	hist := &ping.Historian{Attributor: infra.StoreAttributor{Store: e.store}, Store: e.store}
	api := httpapi.New(httpapi.Deps{
		Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Ping: rt, Custom: cs, History: hist,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready:  func(context.Context) map[string]string { return map[string]string{"storage": "ok"} },
	})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	oper := e2.login("oper")
	oper.do("POST", "/api/v2/workspaces/demo/ping/custom", map[string]any{
		"name": "cross-ws-ip", "group": "Server", "kind": "ipv4", "address": "10.10.20.77",
	}, 409, "X-CSRF-Token", oper.csrf)
}

// B3-R06 HTTP: change-log redaction for principals without identity-value
// read, and per-route HTTP metrics including the unmatched 404 fallback.
func TestB3R06TopologyChangesRedactionAndHTTPStats(t *testing.T) {
	e := setup(t)
	nowS := timefmt.Format(time.Now().UTC().Add(-time.Minute))
	if err := e.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT OR REPLACE INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES ('demo', 'r06-core', 'switch', 'core', 'verified', 'active', 'core-10.40.50.60', ?, ?)`, nowS, nowS)
		return err
	}); err != nil {
		t.Fatal(err)
	}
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
	if err := rt.RefreshOne(context.Background(), "demo"); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(data(oper.do("GET", "/api/v2/workspaces/demo/topology/changes?after_seq=0", nil, 200)))
	if !strings.Contains(string(raw), "10.40.50.60") {
		t.Fatalf("operator change log lacks identity value: %s", raw)
	}
	raw, _ = json.Marshal(data(viewer.do("GET", "/api/v2/workspaces/demo/topology/changes?after_seq=0", nil, 200)))
	if strings.Contains(string(raw), "10.40.50.60") {
		t.Fatalf("viewer change log leaks identity value: %s", raw)
	}
	resp, err := http.Get(srv.URL + "/api/v2/does-not-exist-xyz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("unmatched status %d", resp.StatusCode)
	}
	st := api.HTTPStats()
	if len(st.Routes) != len(api.Routes()) {
		t.Fatalf("route metrics %d != routes %d", len(st.Routes), len(api.Routes()))
	}
	if st.Unmatched404 < 1 || st.Requests < 3 || st.Status4xx < 1 {
		t.Fatalf("stats: %+v", st)
	}
	if r, ok := st.Routes["GET /api/v2/workspaces/{ws}/topology/changes"]; !ok || r.Status2xx < 2 {
		t.Fatalf("changes route stats: %+v ok=%v", r, ok)
	}
}
