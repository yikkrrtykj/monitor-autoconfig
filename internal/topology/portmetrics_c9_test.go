package topology

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// TestC9InspectorPortMetrics: every port with a current ifIndex on a
// device with an IPv4 management address is measured at the refresh (one
// call carrying the Workspace and each port's stable device/port/ifIndex
// for attribution); the Inspector GET only serialises the published values
// and never calls the source; a port no other source describes takes the
// counters' state; a measured port the source returned nothing for is
// "not_measured"; a failed read (query or binding) marks the ports
// unknown, never a stale rate.
func TestC9InspectorPortMetrics(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	now := testutil.Clock(100)
	ts := timefmt.Format(testutil.Clock(1))
	device(t, s, "sw1", "switch", "core")
	device(t, s, "sw2", "switch", "access")
	link(t, s, "L1", "sw1-p1", "sw2-p1", testutil.Clock(300), "lldp")
	exec(t, s, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from) VALUES ('w', 'sw1', '10.0.0.1', 'config', ?)`, ts)
	exec(t, s, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('w', 'sw1', 'sw1-p1', 5, 'boot-1', ?)`, ts)
	exec(t, s, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('w', 'sw1', 'sw1-p2', 6, 'boot-1', ?)`, ts)
	// sw2 has an ifIndex but no management address: not measured.
	exec(t, s, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES ('w', 'sw2', 'sw2-p1', 5, 'boot-1', ?)`, ts)

	calls := 0
	var seen []infra.PortSubject
	var fail error
	seenWS := ""
	bps, at := 8000.0, "2026-01-01T00:01:35Z"
	rt := &Runtime{Store: s, Recorder: &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour},
		Now: func() time.Time { return now }, RedactKey: []byte("0123456789abcdef0123456789abcdef"),
		PortMetrics: func(_ context.Context, ws string, subj []infra.PortSubject, _ time.Time) (map[string]infra.PortMetrics, error) {
			calls++
			seenWS = ws
			seen = subj
			if fail != nil {
				return nil, fail
			}
			return map[string]infra.PortMetrics{
				"sw1|sw1-p1": {Status: "up", SampledAt: &at, InBPS: &bps, Validity: "partial", Source: "prometheus:" + infra.PortJob, Reasons: map[string]string{"out_bps": "reset"}},
			}, nil
		}}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || seenWS != "w" || len(seen) != 2 {
		t.Fatalf("refresh subjects: %d %q %+v", calls, seenWS, seen)
	}
	for _, sub := range seen {
		want := map[string]int{"sw1-p1": 5, "sw1-p2": 6}[sub.PortID]
		if sub.DeviceID != "sw1" || sub.Address != "10.0.0.1" || want == 0 || sub.IfIndex != want || sub.Key != "sw1|"+sub.PortID {
			t.Fatalf("subject without stable attribution keys: %+v", sub)
		}
	}
	ports := func() map[string]InspectorPort {
		p, _ := rt.Get("w")
		out := map[string]InspectorPort{}
		for _, dev := range []string{"sw1", "sw2"} {
			raw, ok := p.Inspect(dev, true)
			if !ok {
				t.Fatalf("inspect %s", dev)
			}
			var in Inspector
			if err := json.Unmarshal(raw, &in); err != nil {
				t.Fatal(err)
			}
			for _, x := range in.Ports {
				out[x.ID] = x
			}
		}
		return out
	}
	for i := 0; i < 20; i++ {
		ports()
	}
	if calls != 1 {
		t.Fatalf("an Inspector GET reached the metrics source: %d calls", calls)
	}
	got := ports()
	p1 := got["sw1-p1"]
	if p1.Live == nil || p1.Live.InBPS == nil || *p1.Live.InBPS != 8000 || p1.Live.OutBPS != nil || p1.Live.Reasons["out_bps"] != "reset" {
		t.Fatalf("p1 live: %+v", p1.Live)
	}
	if p1.Operational.Status != "up" || p1.Operational.Reason != ReasonPortMetrics || p1.Operational.SampledAt == nil {
		t.Fatalf("p1 operational: %+v", p1.Operational)
	}
	if p2 := got["sw1-p2"]; p2.Live == nil || p2.Live.InBPS != nil || p2.Live.Reasons["source"] != "not_measured" || p2.Operational.Reason != ReasonNotPublished {
		t.Fatalf("p2 without values: %+v", p2)
	}
	if q := got["sw2-p1"]; q.Live != nil {
		t.Fatalf("sw2 without a management address was measured: %+v", q.Live)
	}

	// The source fails: no previous rate survives; the ports are unknown.
	fail = errors.New("prometheus unavailable")
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	got = ports()
	if p := got["sw1-p1"]; p.Live == nil || p.Live.InBPS != nil || p.Live.Validity != "unknown" || p.Live.Reasons["source"] != "query_failed" || p.Operational.Status != OperUnknown {
		t.Fatalf("failed read: %+v %+v", p.Live, p.Operational)
	}
	if q := got["sw2-p1"]; q.Live != nil {
		t.Fatalf("an unmeasured port carries the failure: %+v", q.Live)
	}
	// A binding read failure is named as such.
	fail = errors.Join(infra.ErrPortBindingRead, errors.New("database is locked"))
	if err := rt.RefreshOne(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if p := ports()["sw1-p1"]; p.Live == nil || p.Live.InBPS != nil || p.Live.Reasons["source"] != "binding_read_failed" {
		t.Fatalf("binding read failure: %+v", p.Live)
	}
}
