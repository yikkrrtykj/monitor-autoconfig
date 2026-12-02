package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

type fakeCollection struct{}

func (fakeCollection) Status() collect.Status {
	return collect.Status{Enabled: true, Workspaces: []string{"demo"}, Targets: 1,
		Scheduler: sched.Snapshot{At: time.Now(), Tasks: 1, QueueLimit: 10, Global: 4, Workspaces: map[string]sched.WorkspaceStats{"demo": {Tasks: 1, NeverSucceeded: 1}}},
		Counters:  map[string]int64{}, Gaps: map[string]int64{}, EpochVerdict: map[string]int64{}, Qualities: map[string]int64{}, Dispositions: map[string]int64{},
		RefreshStale: map[string]int64{"device_changed": 1}, FDB: snmp.NewFDBCache(snmp.DefaultFDBLimits(), time.Minute).Stats(),
		Plan: collect.PlanStatus{Generation: 1, State: "applied", AppliedAt: time.Now().UTC().Format(time.RFC3339Nano)}}
}

func (fakeCollection) Targets(ws string) []sched.TargetStatus {
	if ws != "demo" {
		return nil
	}
	return []sched.TargetStatus{{Key: sched.Key{Workspace: "demo", Source: "snmp", Target: "192.0.2.10", Class: "inventory"},
		Period: 5 * time.Minute, NextDue: time.Now()}}
}

func TestCollectionRoutes(t *testing.T) {
	e := setup(t)
	// Disabled: an explicit enabled=false, not empty numbers.
	admin := e.login("root")
	if d := data(admin.do("GET", "/api/v2/system/collection", nil, 200)); d["enabled"] != false || len(d) != 1 {
		t.Fatalf("disabled status: %v", d)
	}
	e.login("viewer").do("GET", "/api/v2/system/collection", nil, 403)

	api := httpapi.New(httpapi.Deps{Store: e.store, Auth: e.auth, Workspaces: workspace.New(e.store), Inventory: e.inv, Snapshots: e.hub,
		Collection: fakeCollection{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Ready: func(context.Context) map[string]string { return map[string]string{"storage": "ok"} }})
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	e2 := *e
	e2.server = srv
	admin = e2.login("root")
	if d := data(admin.do("GET", "/api/v2/system/collection", nil, 200)); d["enabled"] != true || d["targets"] != float64(1) {
		t.Fatalf("status: %v", d)
	}
	// Targets are management addresses: identity value rights needed.
	e2.login("viewer").do("GET", "/api/v2/workspaces/demo/collection/targets", nil, 403)
	e2.login("stranger").do("GET", "/api/v2/workspaces/demo/collection/targets", nil, 404)
	got := data(e2.login("oper").do("GET", "/api/v2/workspaces/demo/collection/targets", nil, 200))
	if targets := got["targets"].([]any); len(targets) != 1 {
		t.Fatalf("targets: %v", got)
	}
}
