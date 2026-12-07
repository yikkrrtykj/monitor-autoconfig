package topology

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

type upProm struct{ last time.Time }

func (u upProm) QueryRawSamples(_ context.Context, q string, _ time.Time) ([]prom.RawSeries, error) {
	if !strings.Contains(q, "infra-core-ping") {
		return nil, nil
	}
	l := func(name string) map[string]string {
		m := map[string]string{"__name__": name, "job": "infra-core-ping", "target_ip": "10.0.0.1", "instance": "10.0.0.1"}
		if name == "probe_icmp_duration_seconds" {
			m["phase"] = "rtt"
		}
		return m
	}
	var up, ok, rtt []prom.Sample
	for i := 29; i >= 0; i-- {
		ts := float64(u.last.Add(-time.Duration(i)*2*time.Second).UnixMilli()) / 1000
		up, ok, rtt = append(up, prom.Sample{T: ts, V: 1}), append(ok, prom.Sample{T: ts, V: 1}), append(rtt, prom.Sample{T: ts, V: 0.002})
	}
	return []prom.RawSeries{{Labels: l("up"), Samples: up}, {Labels: l("probe_success"), Samples: ok}, {Labels: l("probe_icmp_duration_seconds"), Samples: rtt}}, nil
}

// B3-R2-4: topology node health from an expired Ping view (or expired
// target result) is not current trusted health.
func TestB3R2TopologyFromExpiredPingNotHealthy(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	device(t, s, "sw1", "switch", "core")
	exec(t, s, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to) VALUES ('w', 'sw1', '10.0.0.1', 'snmp', ?, NULL)`,
		timefmt.Format(testutil.Clock(0)))
	now := testutil.Clock(100)
	clock := func() time.Time { return now }
	pr := ping.NewRuntime(ping.Options{Reader: upProm{last: now.Add(-time.Second)}, Attributor: infra.StoreAttributor{Store: s}, Now: clock})
	pcfg, err := ping.Validate("w", ping.WorkspaceFile{Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1", Name: "sw1"}}})
	if err != nil {
		t.Fatal(err)
	}
	pr.Apply([]ping.Config{pcfg})
	pr.Refresh(context.Background(), "w")
	pv, ok := pr.Get("w")
	if !ok {
		t.Fatal("no ping view")
	}
	if r, _ := pv.Target("infra-core-ping|10.0.0.1"); r.State != "up" || r.DeviceID != "sw1" {
		t.Fatalf("ping target: %+v", r)
	}
	rt := &Runtime{Store: s, Recorder: &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour},
		Ping: pr, Now: clock, RedactKey: []byte("0123456789abcdef0123456789abcdef")}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	if err := rt.RefreshOne(context.Background(), "w"); err != nil {
		t.Fatal(err)
	}
	cur, _ := rt.Get("w")
	r0, _ := pv.Target("infra-core-ping|10.0.0.1")
	if cur.StatusValidUntil == nil || r0.ValidUntil == nil || *cur.StatusValidUntil != *r0.ValidUntil {
		t.Fatalf("status validity %v, target validity %v", cur.StatusValidUntil, r0.ValidUntil)
	}
	if svu, _ := timefmt.Parse(*cur.StatusValidUntil); !cur.Expired(svu) || cur.Expired(svu.Add(-time.Second)) {
		t.Fatalf("topology not expired at its status validity %s", *cur.StatusValidUntil)
	}
	now = pv.ValidUntilTime().Add(time.Second)
	if err := rt.RefreshOne(context.Background(), "w"); err != nil {
		t.Fatal(err)
	}
	p, ok := rt.Get("w")
	if !ok {
		t.Fatal("no topology")
	}
	for _, n := range p.Nodes {
		if n.ID == "sw1" && n.Status == "up" {
			t.Fatalf("node healthy from an expired Ping view: %+v", n)
		}
	}
}

type movingProm struct{ last *time.Time }

func (m movingProm) QueryRawSamples(ctx context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	return upProm{last: *m.last}.QueryRawSamples(ctx, q, at)
}

// V2.0-D: node statuses from Ping expire (about one Ping freshness age)
// well before the next structural refresh (15 s). When Ping has published
// newer results, the topology refreshes before its statuses lapse, so the
// view does not turn expired between structural refreshes; without newer
// Ping results it does not refresh early.
func TestTopologyRefreshesBeforePingStatusesLapse(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	device(t, s, "sw1", "switch", "core")
	exec(t, s, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to) VALUES ('w', 'sw1', '10.0.0.1', 'snmp', ?, NULL)`,
		timefmt.Format(testutil.Clock(0)))
	now := testutil.Clock(100)
	last := now.Add(-time.Second)
	clock := func() time.Time { return now }
	pr := ping.NewRuntime(ping.Options{Reader: movingProm{last: &last}, Attributor: infra.StoreAttributor{Store: s}, Now: clock})
	pcfg, err := ping.Validate("w", ping.WorkspaceFile{Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1", Name: "sw1"}}})
	if err != nil {
		t.Fatal(err)
	}
	pr.Apply([]ping.Config{pcfg})
	pr.Refresh(context.Background(), "w")
	rt := &Runtime{Store: s, Recorder: &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour},
		Ping: pr, Now: clock, RedactKey: []byte("0123456789abcdef0123456789abcdef")}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	rt.Refresh(context.Background())
	first, ok := rt.Get("w")
	if !ok || first.StatusValidUntil == nil {
		t.Fatal("no topology with node statuses")
	}
	until, _ := timefmt.Parse(*first.StatusValidUntil)
	if !until.Before(now.Add(15 * time.Second)) {
		t.Fatalf("premise: statuses valid until %s, past the structural refresh", until)
	}
	// Close to the expiry, Ping unchanged: no early refresh.
	now = until.Add(-time.Second)
	rt.Refresh(context.Background())
	if cur, _ := rt.Get("w"); cur.ComputedAt != first.ComputedAt {
		t.Fatal("refreshed early without newer Ping results")
	}
	// Ping publishes newer samples: refreshed before the statuses lapse.
	last = now.Add(-time.Second)
	pr.Refresh(context.Background(), "w")
	rt.Refresh(context.Background())
	cur, _ := rt.Get("w")
	if cur.ComputedAt == first.ComputedAt || cur.Expired(until) {
		t.Fatalf("topology not refreshed from newer Ping results: computed %s, expired at %s: %v", cur.ComputedAt, until, cur.Expired(until))
	}
}
