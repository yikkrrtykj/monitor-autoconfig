package httpapi_test

import (
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// B0-1 over HTTP: detail and decision routes, server-side authorisation,
// CSRF, revision conflicts and idempotent repeats; every response is
// validated against the OpenAPI document.
func TestReviewDecisionOverHTTP(t *testing.T) {
	e := setup(t)
	obs := func(minute int, host string) identity.Observation {
		return identity.Observation{ObservedAt: time.Date(2026, 11, 2, 8, minute, 0, 0, time.UTC), Source: "snmp", ManagementAddress: "192.0.2.199",
			Hostname: host, BootEpoch: "b1", Kind: "switch", Role: "access"}
	}
	first, err := e.inv.Ingest(ctx, "demo", obs(0, "edge-199"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.inv.Ingest(ctx, "demo", obs(5, "edge-199-b"))
	if err != nil || second.ReviewID == "" {
		t.Fatalf("expected a review: %+v %v", second, err)
	}
	path := "/api/v2/workspaces/demo/identity-reviews/" + second.ReviewID
	body := map[string]any{"decision": "confirmed_same", "expected_revision": 1, "target_device_id": first.Decision.DeviceID, "request_key": "http-req-0001"}

	viewer := e.login("viewer")
	viewer.do("GET", path, nil, 403)
	viewer.do("POST", path+"/decisions", body, 403, "X-CSRF-Token", viewer.csrf)
	stranger := e.login("stranger")
	stranger.do("GET", path, nil, 404)
	stranger.do("POST", path+"/decisions", body, 404, "X-CSRF-Token", stranger.csrf)

	op := e.login("oper")
	detail := data(op.do("GET", path, nil, 200))
	if detail["revision"].(float64) != 1 || detail["evidence"].(map[string]any)["hostname"] != "edge-199-b" {
		t.Fatalf("detail: %v", detail)
	}
	op.do("POST", path+"/decisions", body, 403) // no CSRF token
	stale := map[string]any{"decision": "confirmed_same", "expected_revision": 2, "target_device_id": first.Decision.DeviceID, "request_key": "http-req-0002"}
	op.do("POST", path+"/decisions", stale, 409, "X-CSRF-Token", op.csrf)
	res := data(op.do("POST", path+"/decisions", body, 200, "X-CSRF-Token", op.csrf))
	if res["repeated"] != false || res["device_id"] != first.Decision.DeviceID {
		t.Fatalf("decision: %v", res)
	}
	again := data(op.do("POST", path+"/decisions", body, 200, "X-CSRF-Token", op.csrf))
	if again["repeated"] != true || again["decision_id"] != res["decision_id"] {
		t.Fatalf("repeat: %v", again)
	}
	after := data(op.do("GET", path, nil, 200))
	if after["state"] != "resolved" || after["decision"] == nil || len(after["available_decisions"].([]any)) != 0 {
		t.Fatalf("resolved detail: %v", after)
	}
	var denied int
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE result='denied'`).Scan(&denied); err != nil || denied == 0 {
		t.Fatalf("denials must be audited: %d %v", denied, err)
	}
}

// B0-4 over HTTP: no PromQL or matcher parameter is accepted; without a
// configured source the route reports unavailable, never empty data.
func TestMetricsRouteRefusesPromQLAndReportsUnavailable(t *testing.T) {
	e := setup(t)
	viewer := e.login("viewer")
	base := "/api/v2/workspaces/demo/metrics/device_scrape_up?device=x&start=2026-11-20T08:00:00Z&end=2026-11-20T09:00:00Z&step=60"
	viewer.do("GET", base, nil, 503)
	viewer.do("GET", base+"&query=up", nil, 400)
	viewer.do("GET", base+"&match%5B%5D=up", nil, 400)
	e.login("stranger").do("GET", base, nil, 404)
}
