package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/config"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/httpapi"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/players"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

func TestB3R06VersionCacheMonotonicBoundAndPrune(t *testing.T) {
	var vc versionCache
	calls := 0
	st, ok := vc.get("ws-1", 5, 2, func() (live.State, bool) {
		calls++
		return live.State{Version: 5, ConfigGeneration: 2, ValidUntil: time.Unix(100, 0).UTC()}, true
	})
	if !ok || calls != 1 || st.Version != 5 || st.ConfigGeneration != 2 {
		t.Fatalf("initial get unexpected: ok=%v calls=%d st=%+v", ok, calls, st)
	}

	// Regression attempts (older generation or older version) must NOT call build or regress.
	for _, tc := range []struct {
		ver int64
		gen int64
	}{{99, 1}, {4, 2}, {5, 2}} {
		got, ok := vc.get("ws-1", tc.ver, tc.gen, func() (live.State, bool) {
			calls++
			return live.State{Version: tc.ver, ConfigGeneration: tc.gen}, true
		})
		if !ok || calls != 1 || got.Version != 5 || got.ConfigGeneration != 2 {
			t.Fatalf("regression (%d,%d) leaked: calls=%d got=%+v", tc.ver, tc.gen, calls, got)
		}
	}

	// Newer version in same generation advances; newer generation with lower version also advances.
	got, ok := vc.get("ws-1", 6, 2, func() (live.State, bool) {
		calls++
		return live.State{Version: 6, ConfigGeneration: 2, ValidUntil: time.Unix(200, 0).UTC()}, true
	})
	if !ok || calls != 2 || got.Version != 6 {
		t.Fatalf("version advance failed: calls=%d got=%+v", calls, got)
	}
	got, ok = vc.get("ws-1", 1, 3, func() (live.State, bool) {
		calls++
		return live.State{Version: 1, ConfigGeneration: 3, ValidUntil: time.Unix(300, 0).UTC()}, true
	})
	if !ok || calls != 3 || got.ConfigGeneration != 3 || got.Version != 1 {
		t.Fatalf("generation advance failed: calls=%d got=%+v", calls, got)
	}

	// Bound capacity to maxVersionCache.
	for i := 0; i < maxVersionCache+50; i++ {
		ws := fmt.Sprintf("ws-cap-%04d", i)
		vu := time.Unix(int64(1000+i), 0).UTC()
		_, _ = vc.get(ws, 1, 1, func() (live.State, bool) {
			return live.State{Version: 1, ConfigGeneration: 1, ValidUntil: vu}, true
		})
	}
	vc.mu.Lock()
	n := len(vc.m)
	vc.mu.Unlock()
	if n != maxVersionCache {
		t.Fatalf("versionCache size=%d, want %d", n, maxVersionCache)
	}

	// Prune removes non-active workspaces.
	vc.Prune(map[string]bool{"ws-cap-1050": true, "ws-cap-1060": true})
	vc.mu.Lock()
	nAfter := len(vc.m)
	vc.mu.Unlock()
	if nAfter != 2 {
		t.Fatalf("after Prune size=%d, want 2", nAfter)
	}
}

func TestB3R06ZeroIOHealthSourceAndAsyncRefreshHealth(t *testing.T) {
	ctx := context.Background()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "demo")
	authSvc, err := auth.NewService(st, auth.Options{
		IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour,
		KioskMaxTTL: time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 5, Lockout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.CollectionConcurrency = 2
	cfg.CollectionQueueLimit = 8

	a := &App{
		Config:     cfg,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Store:      st,
		Auth:       authSvc,
		Workspaces: workspace.New(st),
		Inventory:  inventory.New(st),
		Players:    &players.Runtime{Store: st},
		healthWake: make(chan struct{}, 1),
	}
	a.API = httpapi.New(httpapi.Deps{
		Store: st, Auth: authSvc, Workspaces: a.Workspaces, Inventory: a.Inventory,
		Logger: a.Logger, Ready: a.ready,
	})
	a.Players.Apply(map[string]players.Config{"demo": {Enabled: true}})

	src := a.health.source()
	if _, ok := src("demo"); ok {
		t.Fatal("healthState.source must return false before RefreshHealth (no lazy DB I/O)")
	}

	a.health.SetWorkspaces([]string{"demo"})
	if _, ok := src("demo"); ok {
		t.Fatal("healthState.source must stay empty until async RefreshHealth runs")
	}

	for i := 0; i < 20; i++ {
		rr := httptest.NewRecorder()
		a.API.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/healthz", nil))
	}
	a.RefreshHealth(ctx)
	hs, ok := src("demo")
	if !ok {
		t.Fatal("expected cached health state after RefreshHealth")
	}
	var hb healthBody
	if err := json.Unmarshal(hs.Full, &hb); err != nil {
		t.Fatal(err)
	}
	if hb.Components["http_api"] == nil || hb.Components["sqlite"] == nil || hb.Components["player_publication"] == nil {
		t.Fatalf("missing expected components in healthBody: %+v", hb.Components)
	}
	// Enabled is not healthy: players enabled but never published is
	// unknown, Ping off is disabled; SQLite follows the WAL level.
	if cs := hb.ComponentStates; cs[live.DomainPlayers].State != "unknown" || cs[live.DomainPing].State != "disabled" || cs["sqlite"].State != "ok" {
		t.Fatalf("component states: %+v", cs)
	}
	sq, _ := hb.Components["sqlite"].(map[string]any)
	if sq["wal"] == nil || sq["writes"] == nil || sq["file"] == nil {
		t.Fatalf("sqlite health: %+v", sq)
	}
	if hb.Process.HeapAllocBytes == 0 || hb.Process.Goroutines == 0 || hb.Process.CPUUserSec == nil || hb.Process.CPUPercent != nil {
		t.Fatalf("process (no CPU percent on the first sample): %+v", hb.Process)
	}
	api, _ := hb.Components["http_api"].(map[string]any)
	hz, _ := api["routes"].(map[string]any)["GET /healthz"].(map[string]any)
	if hz["requests"] != float64(20) || hz["p50_ms"] == nil || hz["p95_ms"] == nil || hz["p99_ms"] == nil {
		t.Fatalf("route percentiles: %+v", hz)
	}
	if ro, _ := api["routes"].(map[string]any)["GET /readyz"].(map[string]any); ro["p95_ms"] != nil {
		t.Fatalf("a route without requests must have null percentiles: %+v", ro)
	}
	if hb.Capabilities["ap_target_publication_v2"] != false {
		t.Fatalf("ap_target_publication_v2 must remain false, got %v", hb.Capabilities["ap_target_publication_v2"])
	}
	if hb.Capabilities["player_discovery"] != "static_only" || hb.Capabilities["arp_source"] != false {
		t.Fatalf("expected static_only / arp_source=false without collection, got %+v", hb.Capabilities)
	}

	// Enable Collection: RefreshHealth exposes arp_cache and arp_fdb discovery while keeping ap_target_publication_v2=false.
	coll, _, err := a.newCollection()
	if err != nil {
		t.Fatal(err)
	}
	a.Collection = coll
	a.RefreshHealth(ctx)
	hs2, ok := src("demo")
	if !ok || hs2.Version <= hs.Version {
		t.Fatalf("expected newer health version after second RefreshHealth, got %+v vs %+v", hs2.Version, hs.Version)
	}
	var hb2 healthBody
	if err := json.Unmarshal(hs2.Full, &hb2); err != nil {
		t.Fatal(err)
	}
	if hb2.Process.CPUPercent == nil {
		t.Fatalf("second sample must give CPU percent: %+v", hb2.Process)
	}
	sc, _ := hb2.Components["snmp_collection"].(map[string]any)
	if sc == nil || sc["arp_cache"] == nil {
		t.Fatalf("expected snmp_collection.arp_cache in healthBody, got %+v", hb2.Components["snmp_collection"])
	}
	if hb2.Capabilities["player_discovery"] != "arp_fdb" || hb2.Capabilities["arp_source"] != true || hb2.Capabilities["ap_target_publication_v2"] != false {
		t.Fatalf("unexpected collection capabilities: %+v", hb2.Capabilities)
	}

	// Removing workspace prunes cached health state.
	a.health.SetWorkspaces(nil)
	if _, ok := src("demo"); ok {
		t.Fatal("expected removed workspace to be pruned from healthState")
	}
}
