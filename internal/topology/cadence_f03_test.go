package topology

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// jitterProm serves scrapes of one core target whose timestamps jitter
// around a 2 s cadence and which become visible only after an ingest
// delay; nothing is served after stop.
type jitterProm struct {
	clock   *time.Time
	scrapes []time.Time // scrape timestamps
	visible []time.Time // when each scrape is queryable
}

func (j *jitterProm) QueryRawSamples(_ context.Context, q string, _ time.Time) ([]prom.RawSeries, error) {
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
	for i, ts := range j.scrapes {
		if j.visible[i].After(*j.clock) || ts.Before(j.clock.Add(-5*time.Minute)) {
			continue
		}
		t := float64(ts.UnixMilli()) / 1000
		up, ok, rtt = append(up, prom.Sample{T: t, V: 1}), append(ok, prom.Sample{T: t, V: 1}), append(rtt, prom.Sample{T: t, V: 0.002})
	}
	return []prom.RawSeries{{Labels: l("up"), Samples: up}, {Labels: l("probe_success"), Samples: ok}, {Labels: l("probe_icmp_duration_seconds"), Samples: rtt}}, nil
}

// TestF03DeterministicJitterAndStaleClosure (V2.0-D F03), on a
// deterministic clock in 250 ms steps: Ping and Players compute every 1 s
// (each tick jittered), scrapes every 2 s +/- 400 ms, visible after 0-700
// ms. While the source is alive the Ping result and the topology node
// stay current (never stale, expired or unknown) and topology node
// health follows Ping versions without structural refreshes; once the
// source stops, both close to stale within the fixed freshness bound
// (max(10 s, 3 x 2 s) + one tick + the ingest delay), never held
// healthy by a longer TTL.
func TestF03DeterministicJitterAndStaleClosure(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "w")
	device(t, s, "sw1", "switch", "core")
	exec(t, s, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to) VALUES ('w', 'sw1', '10.0.0.1', 'snmp', ?, NULL)`,
		timefmt.Format(testutil.Clock(0)))
	start := testutil.Clock(1000)
	now := start
	rng := rand.New(rand.NewSource(7))
	jp := &jitterProm{clock: &now}
	stopAt := start.Add(120 * time.Second)
	for at := start.Add(-70 * time.Second); at.Before(stopAt); at = at.Add(2 * time.Second) {
		ts := at.Add(time.Duration(rng.Intn(801)-400) * time.Millisecond)
		jp.scrapes = append(jp.scrapes, ts)
		jp.visible = append(jp.visible, ts.Add(time.Duration(rng.Intn(701))*time.Millisecond))
	}
	clock := func() time.Time { return now }
	pr := ping.NewRuntime(ping.Options{Reader: jp, Attributor: infra.StoreAttributor{Store: s}, Now: clock, Interval: time.Second})
	pcfg, err := ping.Validate("w", ping.WorkspaceFile{Targets: []ping.TargetFile{{Job: "infra-core-ping", Address: "10.0.0.1", Name: "sw1"}}})
	if err != nil {
		t.Fatal(err)
	}
	pr.Apply([]ping.Config{pcfg})
	rt := &Runtime{Store: s, Recorder: &Recorder{Store: s, CheckpointChanges: 50, CheckpointInterval: time.Hour, Retention: 24 * time.Hour},
		Ping: pr, Now: clock, RedactKey: []byte("0123456789abcdef0123456789abcdef")}
	rt.Apply(map[string]Config{"w": {Enabled: true, RefreshSeconds: 15}})
	ctx := context.Background()

	state := func() (pingState, nodeStatus string, topoExpired bool) {
		pv, ok := pr.Get("w")
		if !ok {
			return "none", "none", true
		}
		res := ping.ExpireResults(pv.Targets, pv.ValidUntilTime(), now)
		pingState = "none"
		if len(res) == 1 {
			pingState = res[0].State
		}
		tv, ok := rt.Get("w")
		if !ok {
			return pingState, "none", true
		}
		return pingState, tv.Nodes[0].Status, tv.Expired(now)
	}
	nextPing, nextTopo := now, now
	pingVersions := map[int64]bool{}
	var seqs = map[int64]bool{}
	end := stopAt.Add(30 * time.Second)
	closedAt := time.Time{}
	for ; !now.After(end); now = now.Add(250 * time.Millisecond) {
		if !now.Before(nextPing) {
			pr.Refresh(ctx, "w")
			nextPing = now.Add(time.Second + time.Duration(rng.Intn(201)-100)*time.Millisecond)
		}
		if !now.Before(nextTopo) {
			rt.Refresh(ctx)
			nextTopo = now.Add(time.Second)
		}
		ps, ns, exp := state()
		alive := now.Before(stopAt)
		if now.Before(start.Add(3 * time.Second)) {
			continue // warm-up
		}
		if alive {
			if ps != "up" || ns != "up" || exp {
				t.Fatalf("t=%s: source alive but ping=%s node=%s expired=%v", now.Sub(start), ps, ns, exp)
			}
			if tv, ok := rt.Get("w"); ok {
				pingVersions[tv.PingVersion], seqs[tv.Seq] = true, true
			}
			continue
		}
		if closedAt.IsZero() && ps != "up" && (ns != "up" || exp) {
			closedAt = now
		}
		if !closedAt.IsZero() && (ps == "up" || (ns == "up" && !exp)) {
			t.Fatalf("t=%s: healthy again after closing: ping=%s node=%s", now.Sub(start), ps, ns)
		}
	}
	lastScrape := jp.scrapes[len(jp.scrapes)-1]
	// The contract value, not FreshAge(): a longer TTL must fail here.
	bound := lastScrape.Add(10*time.Second + time.Second + 700*time.Millisecond + 250*time.Millisecond)
	if closedAt.IsZero() || closedAt.After(bound) {
		t.Fatalf("stale closure at %v, bound %v (last scrape %v)", closedAt.Sub(start), bound.Sub(start), lastScrape.Sub(start))
	}
	// 120 s alive: about 120 Ping versions followed, a handful of
	// structural records at most (15 s period, content unchanged).
	if len(pingVersions) < 100 || rt.Overlays() < 100 {
		t.Fatalf("node health did not follow Ping: %d versions, %d overlays", len(pingVersions), rt.Overlays())
	}
	if len(seqs) > 2 {
		t.Fatalf("overlays changed the structure sequence: %v", seqs)
	}
}
