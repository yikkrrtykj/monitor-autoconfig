package ping

import (
	"context"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

type fixedPlayers map[string][]Target

func (f fixedPlayers) PingTargets(ws string) []Target { return f[ws] }

func playerTarget(addr string) Target {
	return Target{Key: "player-ping|" + addr, Job: "player-ping", Category: CategoryPlayer, Address: addr, Origin: OriginPlayer, Scope: "ok"}
}

// B3-R2-1: before publication, player targets occupied by a configured
// target of the same Workspace, a dynamic claim or a player target of
// another Workspace are dropped with their reason.
func TestB3R2ValidatePlayerTargetsOccupancy(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	a, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "10.10.1.1", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Validate("ws-b", WorkspaceFile{})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: &promqlFake{}, Now: func() time.Time { return now },
		Players:     fixedPlayers{"ws-b": {playerTarget("10.10.1.4")}},
		ExtraClaims: func() map[string]map[string]bool { return map[string]map[string]bool{"10.10.1.3": {"ws-b": true}} }})
	rt.Apply([]Config{a, b})
	in := []Target{playerTarget("10.10.1.1"), playerTarget("10.10.1.2"), playerTarget("10.10.1.3"), playerTarget("10.10.1.4")}
	out, dropped, err := rt.ValidatePlayerTargets(context.Background(), "ws-a", in)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Address != "10.10.1.2" {
		t.Fatalf("free targets: %+v", out)
	}
	want := map[string]string{"10.10.1.1": PlayerOccupiedConfigured, "10.10.1.3": PlayerOccupiedOtherWS, "10.10.1.4": PlayerOccupiedOtherWS}
	for addr, why := range want {
		if dropped[addr] != why {
			t.Fatalf("%s dropped as %q, want %q (%v)", addr, dropped[addr], why, dropped)
		}
	}
	// Inactive Workspace: nothing is verified.
	rt2 := NewRuntime(Options{Reader: &promqlFake{}, Now: func() time.Time { return now },
		ActiveWorkspace: func(context.Context, string) (bool, error) { return false, nil }})
	rt2.Apply([]Config{a})
	if _, _, err := rt2.ValidatePlayerTargets(context.Background(), "ws-a", in); err == nil {
		t.Fatal("inactive Workspace validated")
	}
}

// B3-R2-1: a player target on an address a B0 device holds (this Workspace
// or another) is never published.
func TestB3R2ValidatePlayerTargetsDeviceHolders(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedDeviceB0(t, st, "ws-a", "dev-a", "router", "core", "verified", "active", "10.10.1.5", now.Add(-time.Hour), nil)
	seedDeviceB0(t, st, "ws-b", "dev-b", "router", "core", "verified", "active", "10.10.1.6", now.Add(-time.Hour), nil)
	a, err := Validate("ws-a", WorkspaceFile{})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: &promqlFake{}, Now: func() time.Time { return now }, Attributor: infra.StoreAttributor{Store: st}})
	rt.Apply([]Config{a})
	out, dropped, err := rt.ValidatePlayerTargets(context.Background(), "ws-a",
		[]Target{playerTarget("10.10.1.5"), playerTarget("10.10.1.6"), playerTarget("10.10.1.7")})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Address != "10.10.1.7" || dropped["10.10.1.5"] != PlayerOccupiedDevice || dropped["10.10.1.6"] != PlayerOccupiedOtherWS {
		t.Fatalf("out=%+v dropped=%v", out, dropped)
	}
}
