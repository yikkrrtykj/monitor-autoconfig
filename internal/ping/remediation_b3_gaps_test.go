package ping

import (
	"context"
	"database/sql"
	"net/netip"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

func deactivateWS(t *testing.T, st *storage.Store, ws string) {
	t.Helper()
	if err := st.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id=?`, ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// B3-R01: the Workspace active check alone (no B0 attributor) withdraws the
// published view once the Workspace is deactivated.
func TestB3R01InactiveWorkspaceWithdrawsViewWithoutAttributor(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	rd := &promqlFake{series: probes(map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.40", "instance": "192.0.2.40"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)}
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.40", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: rd, ActiveWorkspace: activeWSCheck(st), Now: func() time.Time { return now }})
	rt.Apply([]Config{cfg})
	rt.Refresh(context.Background(), "ws-a")
	if _, ok := rt.Get("ws-a"); !ok {
		t.Fatal("active workspace: no view")
	}
	deactivateWS(t, st, "ws-a")
	rt.Refresh(context.Background(), "ws-a")
	if v, ok := rt.Get("ws-a"); ok {
		t.Fatalf("inactive workspace still published: %+v", v)
	}
}

// B3-R01: dynamic claims of other Workspaces (ExtraClaims) are part of the
// claims the historian enforces: history of an address another Workspace
// claims is refused.
func TestB3R01ExtraClaimsReachHistory(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	rd := &rangeFake{series: probes(map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.30", "instance": "192.0.2.30"},
		now.Add(-10*time.Minute), now, 10*time.Second, always(1), nil, 4)}
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.30", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: rd, Now: func() time.Time { return now },
		ExtraClaims: func() map[string]map[string]bool { return map[string]map[string]bool{"192.0.2.30": {"ws-b": true}} }})
	rt.Apply([]Config{cfg})
	if c := rt.TargetClaims()["192.0.2.30"]; !c["ws-a"] || !c["ws-b"] {
		t.Fatalf("claims lack the extra claim: %+v", c)
	}
	h := &Historian{Reader: rd, Claims: rt.TargetClaims, Timeout: 5 * time.Second, Now: func() time.Time { return now }}
	h.Init()
	tgt := Result{Target: Target{Key: "infra-srv-ping|192.0.2.30", Job: "infra-srv-ping", Address: "192.0.2.30", Scope: "ok"}}
	_, err = h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: now.Add(-10 * time.Minute), End: now},
		func(string) time.Duration { return 10 * time.Second })
	if apperr.As(err).Code != apperr.CodeConflict {
		t.Fatalf("history of an address claimed by another Workspace: %v", err)
	}
}

// B3-R01: device history excludes the time another Workspace held the same
// address while the device's own address window stayed open.
func TestB3R01DeviceHistoryExcludesConcurrentOtherHolder(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	oFrom, oTo := base.Add(10*time.Minute), base.Add(15*time.Minute)
	seedDeviceB0(t, st, "ws-a", "dev-x", "router", "core", "verified", "active", "198.51.100.60", base, nil)
	seedDeviceB0(t, st, "ws-b", "dev-y", "router", "core", "verified", "active", "198.51.100.60", oFrom, &oTo)
	l := map[string]string{"job": "infra-core-ping", "target_ip": "198.51.100.60", "instance": "198.51.100.60"}
	m := time.Minute
	rd := &rangeFake{series: mergeSeries(
		probes(l, base.Add(m), base.Add(9*m), m, always(1), nil, 3),
		probes(l, base.Add(11*m), base.Add(14*m), m, always(1), nil, 99),
		probes(l, base.Add(16*m), base.Add(25*m), m, always(1), nil, 3))}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	res, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"device:dev-x:infra-core-ping"}, Start: base, End: base.Add(28 * m)},
		func(string) time.Duration { return m })
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Series[0].Segments) == 0 {
		t.Fatal("no segments")
	}
	for _, s := range res.Series[0].Segments {
		if s.Stats.RTTMaxMs == nil || *s.Stats.RTTMaxMs != 3 {
			t.Fatalf("samples of the other holder's period leaked: %+v", s.Stats)
		}
		from, e1 := timefmt.Parse(s.From)
		to, e2 := timefmt.Parse(s.To)
		if e1 != nil || e2 != nil || to.After(oFrom) && from.Before(oTo) {
			t.Fatalf("segment overlaps the other holder's period: %s..%s", s.From, s.To)
		}
	}
}

// B3-R02: a DNS answer is not committed once the Workspace became inactive
// after the ticket was issued.
func TestB3R02DNSCommitFencedByInactiveWorkspace(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	cs := &CustomStore{Store: st, Now: func() time.Time { return now }}
	if _, err := cs.Create(context.Background(), &allowGuard{}, "ws-a", CustomChange{Name: ptr("dns"), Group: ptr("Remote"), Kind: ptr(KindDNS),
		Address: ptr("fence.example.test"), Enabled: ptr(true)}, func(netip.Addr) (string, string) { return PolicyOK, "" }); err != nil {
		t.Fatal(err)
	}
	tks, err := cs.Due(context.Background(), "ws-a", now, 10)
	if err != nil || len(tks) != 1 {
		t.Fatalf("due: %+v %v", tks, err)
	}
	deactivateWS(t, st, "ws-a")
	_, oc, err := cs.Commit(context.Background(), tks[0], Answer{IPs: []netip.Addr{netip.MustParseAddr("8.8.4.4")}, TTL: 600, StartedAt: now}, AddressPolicy{})
	if err != nil || oc != CommitFenced {
		t.Fatalf("commit for an inactive workspace: %s %v", oc, err)
	}
	var n int
	if err := st.Reader().QueryRow(`SELECT count(*) FROM dns_generations WHERE workspace_id='ws-a'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("fenced commit wrote %d generations", n)
	}
}

// B3-R03: a sample exactly on an aggregation chunk boundary is counted once.
func TestB3R03ChunkBoundaryCountedOnce(t *testing.T) {
	end := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	start := end.Add(-9 * time.Hour)
	labels := map[string]string{"job": "infra-core-ping", "target_ip": "10.1.1.9", "instance": "10.1.1.9"}
	series := probes(labels, start, end, 30*time.Second, always(1), nil, 2)
	rd := &rangeFake{series: series}
	raw := make([]prom.RawSeries, len(series))
	for i, s := range series {
		raw[i] = prom.RawSeries{Labels: s.Labels}
		for _, p := range s.Samples {
			raw[i].Samples = append(raw[i].Samples, prom.Sample{T: float64(p.At.UnixMilli()) / 1000, V: p.V})
		}
	}
	_, direct := rawStatsBounded(raw, start, end, false, false)
	h := NewHistorian(rd, nil)
	tgt := Result{Target: Target{Key: "infra-core-ping|10.1.1.9", Job: "infra-core-ping", Address: "10.1.1.9", Scope: "ok"}}
	// A 1 s probe interval makes aggregation chunks of 15000 s: 30 s samples
	// fall exactly on both chunk boundaries.
	res, err := h.Read(context.Background(), "w1", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: start, End: end},
		func(string) time.Duration { return time.Second })
	if err != nil {
		t.Fatal(err)
	}
	got := res.Series[0].Segments[0].Stats
	if got.Probes != direct.Probes || got.RTTSamples != direct.RTTSamples {
		t.Fatalf("chunked aggregate counted %d probes / %d rtt, raw %d / %d", got.Probes, got.RTTSamples, direct.Probes, direct.RTTSamples)
	}
}
