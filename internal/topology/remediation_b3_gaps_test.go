package topology

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// B3-R06: a fence that becomes stale between the pre-check and the write
// transaction still aborts the write (the in-transaction check is the
// authoritative one).
func TestB3R06RecorderFenceStaleInsideTransaction(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	ctx := context.Background()
	now := testutil.Clock(100)
	device(t, s, "sw1", "switch", "core")
	rec := &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour}
	g := NewGraph()
	g.Nodes["sw1"] = Node{ID: "sw1", Kind: "switch", Role: "core", Name: "sw1", IdentityState: "verified", Lifecycle: "active"}
	if _, err := rec.Record(ctx, "w", g, now); err != nil {
		t.Fatal(err)
	}
	var before int64
	if err := s.Reader().QueryRow(`SELECT last_seq FROM topology_meta WHERE workspace_id='w'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	g2 := g.Clone()
	g2.Nodes["sw2"] = Node{ID: "sw2", Kind: "switch", Role: "core", Name: "sw2", IdentityState: "verified", Lifecycle: "active"}
	calls := 0
	fence := func() bool { calls++; return calls <= 2 } // valid for both pre-checks, stale in the transaction
	if _, err := rec.RecordFenced(ctx, "w", g2, now.Add(time.Minute), fence); !errors.Is(err, ErrFenced) {
		t.Fatalf("expected ErrFenced, got %v (fence calls %d)", err, calls)
	}
	var after int64
	if err := s.Reader().QueryRow(`SELECT last_seq FROM topology_meta WHERE workspace_id='w'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before || calls < 3 {
		t.Fatalf("stale fence inside the transaction: seq %d -> %d, fence calls %d", before, after, calls)
	}
}

// B3-R06: a published topology expires at its fixed valid_until (3 refresh
// periods); reading it does not renew it.
func TestB3R06TopologyViewExpiresWithoutRenewal(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	device(t, s, "sw1", "switch", "core")
	now := testutil.Clock(100)
	rt := &Runtime{Store: s, Recorder: &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour},
		Now: func() time.Time { return now }, RedactKey: []byte("0123456789abcdef0123456789abcdef")}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	if err := rt.RefreshOne(context.Background(), "w"); err != nil {
		t.Fatal(err)
	}
	p, ok := rt.Get("w")
	if !ok {
		t.Fatal("no view")
	}
	start := now
	if p.Expired(start) || p.Expired(start.Add(44*time.Second)) {
		t.Fatal("view expired early")
	}
	now = start.Add(45 * time.Second)
	p2, _ := rt.Get("w")
	if p2 != p || !p2.Expired(now) || !p2.ValidUntilTime().Equal(start.Add(45*time.Second)) {
		t.Fatalf("view renewed or not expired: valid_until %s", p2.ValidUntil)
	}
}
