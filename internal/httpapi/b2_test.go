package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// emptyReader answers every request with no series (a Prometheus that has
// none of the configured data) and counts requests.
type emptyReader struct{ calls atomic.Int64 }

func (r *emptyReader) QueryRawSamples(context.Context, string, time.Time) ([]prom.RawSeries, error) {
	r.calls.Add(1)
	return nil, nil
}

const infraFile = `{"workspaces":[{"workspace_id":"demo",
 "isp":{"auto_discovery":false,"lines":[{"name":"电信","metric_target":"192.0.2.1","metric_ifindex":3,"gateway":"203.0.113.1"}]},
 "firewall":{"name":"fw","vip":"192.0.2.1","ha_mode":"active_standby","units":[{"name":"fw-a","address":"192.0.2.11"},{"name":"fw-b","address":"192.0.2.12"}]},
 "gateways":[{"name":"core","kind":"core","address":"192.0.2.50"}]}]}`

func TestInfraRoute(t *testing.T) {
	e := setup(t)
	// Disabled: 503, never an empty "healthy" body.
	e.login("oper").do("GET", "/api/v2/workspaces/demo/infra", nil, 503)

	plan, err := infra.ParseFile(strings.NewReader(infraFile))
	if err != nil {
		t.Fatal(err)
	}
	rd := &emptyReader{}
	rt := infra.NewRuntime(infra.Options{Reader: rd})
	rt.Apply(plan)
	api := httpapi.New(httpapi.Deps{Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Infra: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	oper := e2.login("oper")
	oper.do("GET", "/api/v2/workspaces/demo/infra", nil, 503) // nothing published yet
	if err := rt.Refresh(context.Background(), "demo"); err != nil {
		t.Fatal(err)
	}
	calls := rd.calls.Load()
	full := data(oper.do("GET", "/api/v2/workspaces/demo/infra", nil, 200))
	snap := full["snapshot"].(map[string]any)
	sum := snap["summary"].(map[string]any)
	// No data: unknown, never healthy, never zero traffic.
	// The verdict is the read-time one on the view; the body carries the
	// per-domain verdicts only, so the two never contradict.
	if full["addresses_redacted"] != false || full["all_good"] != false || full["state"] == "healthy" ||
		full["monitoring_confidence"] == "complete" || sum["all_good"] != nil || sum["state"] != nil {
		t.Fatalf("summary %v / view %v %v %v", sum, full["state"], full["all_good"], full["monitoring_confidence"])
	}
	wan := snap["wan"].(map[string]any)
	if total := wan["total"].(map[string]any); total["in_bps"] != nil || total["complete"] != false {
		t.Fatalf("wan total %v", total)
	}
	raw, _ := json.Marshal(full)
	if !strings.Contains(string(raw), "192.0.2.11") {
		t.Fatal("operator view lacks addresses")
	}
	// Viewer: no management or MAC address anywhere.
	viewer := data(e2.login("viewer").do("GET", "/api/v2/workspaces/demo/infra", nil, 200))
	raw, _ = json.Marshal(viewer)
	if viewer["addresses_redacted"] != true || regexp.MustCompile(`\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}`).Match(raw) {
		t.Fatalf("viewer sees addresses: %s", raw)
	}
	// Other Workspace: not found; kiosk-only roles never reach it.
	e2.login("stranger").do("GET", "/api/v2/workspaces/demo/infra", nil, 404)
	if rd.calls.Load() != calls {
		t.Fatal("a GET queried Prometheus")
	}
}
