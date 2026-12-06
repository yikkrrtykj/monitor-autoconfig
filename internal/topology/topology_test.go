package topology

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

var ctx = context.Background()

func exec(t *testing.T, s *storage.Store, q string, args ...any) {
	t.Helper()
	if err := s.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, q, args...); return err }); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func device(t *testing.T, s *storage.Store, id, kind, role string) {
	ts := timefmt.Format(testutil.Clock(0))
	exec(t, s, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at) VALUES ('w', ?, ?, ?, 'verified', 'active', ?, ?, ?)`,
		id, kind, role, id, ts, ts)
	for _, p := range []string{"1", "2", "3"} {
		exec(t, s, `INSERT INTO ports (workspace_id, device_id, id, name_key, display_name, kind, state, created_at, updated_at) VALUES ('w', ?, ?, ?, ?, 'physical', 'present', ?, ?)`,
			id, id+"-p"+p, "gi"+p, "Gi1/0/"+p, ts, ts)
	}
}

func link(t *testing.T, s *storage.Store, id, a, b string, expires time.Time, sources ...string) {
	ts := timefmt.Format(testutil.Clock(0))
	exec(t, s, `INSERT INTO links (workspace_id, id, a_device_id, a_port_id, b_device_id, b_port_id, state, first_seen, last_seen, expires_at) VALUES ('w', ?, ?, ?, ?, ?, 'active', ?, ?, ?)`,
		id, strings.Split(a, "-p")[0], a, strings.Split(b, "-p")[0], b, ts, ts, timefmt.Format(expires))
	for _, src := range sources {
		exec(t, s, `INSERT INTO link_evidence (workspace_id, link_id, source, observed_at, expires_at) VALUES ('w', ?, ?, ?, ?)`, id, src, ts, timefmt.Format(expires))
	}
}

func TestTopologyRecordReplayAndExpiry(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	device(t, s, "core", "switch", "core")
	device(t, s, "dist", "switch", "access")
	device(t, s, "fw", "firewall", "firewall")
	device(t, s, "ap1", "ap", "ap")
	link(t, s, "L1", "core-p1", "dist-p1", testutil.Clock(60), "lldp")
	link(t, s, "L2", "core-p2", "fw-p1", testutil.Clock(60), "cdp", "lldp")
	link(t, s, "L3", "ap1-p1", "dist-p2", testutil.Clock(60), "lldp") // AP edge: never in the backbone

	rec := &Recorder{Store: s, CheckpointChanges: 3, CheckpointInterval: time.Hour, Retention: 2 * time.Hour}
	rt := &Runtime{Store: s, Recorder: rec, RedactKey: []byte("k")}
	clock := testutil.Clock(10)
	rt.Now = func() time.Time { return clock }
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	p, _ := rt.Get("w")
	if len(p.Nodes) != 3 || len(p.Edges) != 2 || p.Seq != 5 {
		t.Fatalf("first: %d nodes %d edges seq %d", len(p.Nodes), len(p.Edges), p.Seq)
	}
	for _, n := range p.Nodes {
		if n.Kind == "ap" {
			t.Fatal("AP node in the backbone")
		}
	}
	if p.Edges[1].Validity != EvidenceValid || strings.Join(p.Edges[1].Sources, ",") != "cdp,lldp" {
		t.Fatalf("edge: %+v", p.Edges[1])
	}
	v1 := p.Version
	// Unchanged: no new changes, stable IDs.
	clock = testutil.Clock(11)
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if p, _ = rt.Get("w"); p.Seq != 5 || p.Version != v1+1 {
		t.Fatalf("idle refresh moved seq %d", p.Seq)
	}
	// Evidence expiry: the edge stays, marked expired (never valid).
	clock = testutil.Clock(61)
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	p, _ = rt.Get("w")
	if p.Seq != 7 || p.Edges[0].Validity != EvidenceExpired {
		t.Fatalf("expiry: seq %d %+v", p.Seq, p.Edges[0])
	}
	// Re-cabling: L1 retired, L4 core-p3 <-> dist-p3 appears; the fw is
	// renamed.
	exec(t, s, `UPDATE links SET state='expired' WHERE workspace_id='w' AND id='L1'`)
	link(t, s, "L4", "core-p3", "dist-p3", testutil.Clock(200), "lldp")
	exec(t, s, `UPDATE devices SET display_name='fw-new' WHERE workspace_id='w' AND id='fw'`)
	clock = testutil.Clock(70)
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	p, _ = rt.Get("w")
	if _, ok := p.byNode["fw"]; !ok || p.Seq != 10 {
		t.Fatalf("re-cable seq %d", p.Seq)
	}
	// Replay at past times equals what was published then.
	g, seq, err := rec.At(ctx, "w", testutil.Clock(30))
	if err != nil || seq != 5 || g.Edges["L1"].Validity != EvidenceValid || g.Nodes["fw"].Name != "fw" {
		t.Fatalf("replay t=30: seq %d %v %+v", seq, err, g.Edges["L1"])
	}
	g, seq, err = rec.At(ctx, "w", testutil.Clock(70))
	if _, has := g.Edges["L1"]; err != nil || seq != 10 || has || g.Edges["L4"].ID != "L4" || g.Nodes["fw"].Name != "fw-new" {
		t.Fatalf("replay t=70: %d %v", seq, err)
	}
	if _, _, err := rec.At(ctx, "w", testutil.Clock(1)); err == nil {
		t.Fatal("replay before the first checkpoint")
	}
	// Change log paging.
	cs, more, err := rec.Changes(ctx, "w", 0)
	if err != nil || more || len(cs) == 0 || cs[0].Seq < 1 {
		t.Fatalf("changes: %v %v", len(cs), err)
	}
	// A restart (new recorder) continues the sequence from the database.
	rec2 := &Recorder{Store: s}
	if res, err := rec2.Record(ctx, "w", g, testutil.Clock(71)); err != nil || res.Changes != 0 || res.Seq != 10 {
		t.Fatalf("restart: %+v %v", res, err)
	}
	// A tampered checkpoint is refused.
	exec(t, s, `UPDATE topology_checkpoints SET body=json_set(body, '$.nodes[0].name', 'x') WHERE workspace_id='w' AND seq=(SELECT max(seq) FROM topology_checkpoints WHERE workspace_id='w')`)
	if _, _, err := (&Recorder{Store: s}).At(ctx, "w", testutil.Clock(200)); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered checkpoint: %v", err)
	}
	// Inspector: node, edges, neighbours; redacted body for viewers.
	body, ok := p.Inspect("core", false)
	var in Inspector
	if !ok || json.Unmarshal(body, &in) != nil || len(in.Edges) != 2 || len(in.Neighbours) != 2 {
		t.Fatalf("inspector: %s", body)
	}
	if _, ok := p.Inspect("ap1", true); ok {
		t.Fatal("AP inspectable")
	}
	// Retention: a record 3 h later drops the checkpoints and changes
	// older than 2 h, keeps the newest checkpoint, and replay still works.
	exec(t, s, `DELETE FROM topology_checkpoints WHERE workspace_id='w' AND seq=10`) // the tampered one
	rec3 := &Recorder{Store: s, Retention: 2 * time.Hour, CheckpointChanges: 1}
	g2 := g.Clone()
	g2.Nodes["core"] = Node{ID: "core", Kind: "switch", Role: "core", Name: "core-2", IdentityState: "verified", Lifecycle: "active"}
	if _, err := rec3.Record(ctx, "w", g2, testutil.Clock(250)); err != nil {
		t.Fatal(err)
	}
	var cps, old int
	if err := s.Reader().QueryRow(`SELECT count(*) FROM topology_checkpoints WHERE workspace_id='w'`).Scan(&cps); err != nil || cps != 1 {
		t.Fatalf("checkpoints after retention: %d %v", cps, err)
	}
	if err := s.Reader().QueryRow(`SELECT count(*) FROM topology_changes WHERE workspace_id='w' AND at < ?`, timefmt.Format(testutil.Clock(130))).Scan(&old); err != nil || old != 0 {
		t.Fatalf("old changes kept: %d %v", old, err)
	}
	if g3, _, err := rec3.At(ctx, "w", testutil.Clock(251)); err != nil || g3.Nodes["core"].Name != "core-2" {
		t.Fatalf("replay after retention: %v", err)
	}
	// Inactive Workspace: nothing recorded.
	exec(t, s, `UPDATE workspaces SET status='inactive' WHERE id='w'`)
	exec(t, s, `UPDATE devices SET display_name='core-x' WHERE workspace_id='w' AND id='core'`)
	clock = testutil.Clock(90)
	if err := rt.RefreshOne(ctx, "w"); err == nil || rt.LastError("w") == "" {
		t.Fatal("inactive workspace recorded")
	}
}

func TestParseConfig(t *testing.T) {
	if c, err := Parse(json.RawMessage(`{"enabled":true}`)); err != nil || c.RefreshSeconds != 15 {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{`{"x":1}`, `{"refresh_seconds":1}`, `{} {}`} {
		if _, err := Parse(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
