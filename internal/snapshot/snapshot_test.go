package snapshot_test

import (
	"context"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

var ctx = context.Background()

type fixture struct {
	store   *storage.Store
	builder *snapshot.Builder
	rec     *snapshot.Recorder
	now     time.Time
	devices map[string]string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	f := &fixture{store: s, rec: snapshot.NewRecorder(s), now: testutil.Clock(100), devices: map[string]string{}}
	f.builder = snapshot.NewBuilder(s, workspace.New(s), 2*time.Minute, 30*time.Second, func() time.Time { return f.now })
	repo := inventory.New(s)
	for i, d := range []struct{ name, role string }{{"core", "core"}, {"stage-a", "stage"}, {"stage-b", "stage"}, {"ap-1", "ap"}} {
		res, err := repo.Ingest(ctx, "ws-a", identity.Observation{ObservedAt: testutil.Clock(i), Source: "fixture",
			ManagementAddress: "192.0.2." + string(rune('1'+i)), Hostname: d.name, Vendor: "cisco", Serial: "FOC000" + string(rune('A'+i)) + "XYZ",
			BootEpoch: "b", Kind: "switch", Role: d.role})
		if err != nil {
			t.Fatal(err)
		}
		f.devices[d.name] = res.Decision.DeviceID
	}
	return f
}

func (f *fixture) run(t *testing.T, source string, at time.Time, runErr string, states ...snapshot.TargetState) {
	t.Helper()
	if err := f.rec.RecordRun(ctx, "ws-a", source, at, runErr, states); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) infra(name, state string) snapshot.TargetState {
	return snapshot.TargetState{Category: "infra", TargetID: f.devices[name], State: state}
}

func compute(t *testing.T, f *fixture) snapshot.Body {
	t.Helper()
	b, err := f.builder.Compute(ctx, "ws-a")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNoDataIsUnknownNotNormal(t *testing.T) {
	f := setup(t)
	b := compute(t, f)
	if b.NetworkHealth != "unknown" || b.Coverage.State != "none" || b.Infra.Total != 3 || b.Infra.Unknown != 3 {
		t.Fatalf("no data must be unknown: %+v", b)
	}
	if b.Players.Online.Value != nil || b.Players.Online.Status != "unknown" || b.APs.ICMPUp.Value != nil {
		t.Fatalf("missing sources must be unknown, not 0: %+v %+v", b.Players, b.APs)
	}
	for _, s := range b.Coverage.Sources {
		if s.Freshness != "unknown" || s.MissingReason == "" {
			t.Fatalf("source %+v", s)
		}
	}
}

func TestAllUpIsNormalAndAPsArentInfra(t *testing.T) {
	f := setup(t)
	at := f.now.Add(-30 * time.Second)
	f.run(t, "icmp", at, "", f.infra("core", "up"), f.infra("stage-a", "up"), f.infra("stage-b", "up"),
		snapshot.TargetState{Category: "ap_icmp", TargetID: f.devices["ap-1"], State: "down"})
	f.run(t, "player_ping", at, "",
		snapshot.TargetState{Category: "player", TargetID: "seat-1-1", State: "down"},
		snapshot.TargetState{Category: "player", TargetID: "seat-1-2", State: "down"})
	b := compute(t, f)
	if b.NetworkHealth != "normal" || b.Coverage.State != "complete" || b.Infra.Total != 3 || b.Infra.Up != 3 {
		t.Fatalf("AP or player outages changed infra health: %+v", b)
	}
	if *b.APs.ICMPDown.Value != 1 || *b.APs.ICMPUp.Value != 0 || b.APs.ICMPUp.Status != "observed" {
		t.Fatalf("AP ICMP counts: %+v", b.APs)
	}
	if *b.Players.Offline.Value != 2 || *b.Players.Online.Value != 0 {
		t.Fatalf("player counts must keep a real zero: %+v", b.Players)
	}
	if b.APs.ControllerOnline.Value != nil {
		t.Fatal("controller state without an Unpoller source must be unknown")
	}
}

func TestFaultAndBlindSpotCoexist(t *testing.T) {
	f := setup(t)
	at := f.now.Add(-30 * time.Second)
	f.run(t, "icmp", at, "", f.infra("stage-a", "down"), f.infra("stage-b", "up"))
	b := compute(t, f)
	if b.NetworkHealth != "degraded" || b.Coverage.State != "partial" || b.Coverage.BlindTargets != 1 || b.Infra.Down != 1 {
		t.Fatalf("stage outage with a blind core: %+v", b)
	}
	f.run(t, "icmp", at, "", f.infra("core", "down"))
	if b := compute(t, f); b.NetworkHealth != "critical" {
		t.Fatalf("core outage must be critical: %s", b.NetworkHealth)
	}
}

func TestStaleAndFailedSourcesDegradeToUnknown(t *testing.T) {
	f := setup(t)
	f.run(t, "icmp", f.now.Add(-10*time.Minute), "", f.infra("core", "up"), f.infra("stage-a", "up"), f.infra("stage-b", "up"))
	b := compute(t, f)
	if b.NetworkHealth != "unknown" || b.Infra.Up != 0 {
		t.Fatalf("stale up must not count as up: %+v", b)
	}
	for _, src := range b.Coverage.Sources {
		if src.Source == "icmp" && (src.Freshness != "stale" || src.MissingReason != "older than max age" || src.CollectedAt == nil) {
			t.Fatalf("an old successful run must mark the source stale: %+v", src)
		}
	}
	f.run(t, "icmp", f.now.Add(-10*time.Second), "", f.infra("core", "up"), f.infra("stage-a", "up"), f.infra("stage-b", "up"))
	if b := compute(t, f); b.NetworkHealth != "normal" {
		t.Fatalf("fresh run: %s", b.NetworkHealth)
	}
	// A failed run keeps old states but marks the source stale -> unknown.
	f.run(t, "icmp", f.now, "timeout")
	b = compute(t, f)
	if b.NetworkHealth != "unknown" {
		t.Fatalf("failed collection must not report normal: %+v", b)
	}
	for _, s := range b.Coverage.Sources {
		if s.Source == "icmp" && (s.Freshness != "stale" || s.Status != "error" || s.MissingReason != "timeout") {
			t.Fatalf("icmp source: %+v", s)
		}
	}
}

func TestSnapshotVersionsAreMonotonicAndContentAddressed(t *testing.T) {
	f := setup(t)
	f.run(t, "icmp", f.now, "", f.infra("core", "up"))
	first, err := f.builder.Current(ctx, "ws-a")
	if err != nil {
		t.Fatal(err)
	}
	same, _ := f.builder.Current(ctx, "ws-a")
	if same.Version != first.Version || same.GeneratedAt != first.GeneratedAt {
		t.Fatal("unchanged content inside TTL must keep the version")
	}
	f.run(t, "icmp", f.now, "", f.infra("stage-a", "down"))
	changed, _ := f.builder.Current(ctx, "ws-a")
	if changed.Version != first.Version+1 || changed.NetworkHealth != "degraded" {
		t.Fatalf("changed content must bump the version: %+v", changed)
	}
	f.now = f.now.Add(time.Minute)
	f.run(t, "icmp", f.now, "", f.infra("stage-a", "down"), f.infra("core", "up"))
	expired, _ := f.builder.Current(ctx, "ws-a")
	if expired.Version != changed.Version+1 {
		t.Fatal("expired snapshot must be regenerated")
	}
	if expired.WorkspaceID != "ws-a" || expired.Schema != snapshot.Schema || expired.ExpiresAt <= expired.GeneratedAt {
		t.Fatalf("snapshot metadata: %+v", expired)
	}
}
