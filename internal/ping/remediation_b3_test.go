package ping

import (
	"context"
	"database/sql"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

type promqlFake struct {
	mu     sync.Mutex
	series []infra.Series
}

var promqlMatcherRe = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)(=~?)"([^"]*)"`)

func (f *promqlFake) QueryRawSamples(_ context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	matchers := promqlMatcherRe.FindAllStringSubmatch(q, -1)
	var out []prom.RawSeries
	for _, s := range f.series {
		ok := true
		for _, m := range matchers {
			lbl, op, pat := m[1], m[2], m[3]
			if u, err := strconv.Unquote("\"" + pat + "\""); err == nil {
				pat = u
			}
			val := s.Labels[lbl]
			if op == "=" {
				if val != pat {
					ok = false
					break
				}
			} else {
				re, err := regexp.Compile("^(?:" + pat + ")$")
				if err != nil || !re.MatchString(val) {
					ok = false
					break
				}
			}
		}
		if !ok {
			continue
		}
		rs := prom.RawSeries{Labels: s.Labels}
		for _, p := range s.Samples {
			if !p.At.After(at) && !strings.Contains(q, "[") || (!p.At.After(at)) {
				rs.Samples = append(rs.Samples, prom.Sample{T: float64(p.At.UnixMilli()) / 1000, V: p.V})
			}
		}
		out = append(out, rs)
	}
	return out, nil
}

func seedDeviceB0(t *testing.T, st *storage.Store, ws, devID, kind, role, idState, lifecycle, addr string, validFrom time.Time, validTo *time.Time) {
	t.Helper()
	nowS := timefmt.Format(validFrom)
	var vTo sql.NullString
	if validTo != nil {
		vTo = sql.NullString{String: timefmt.Format(*validTo), Valid: true}
	}
	err := st.Write(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO workspaces (id, name, mode, status, created_at) VALUES (?, ?, 'live', 'active', ?)`, ws, ws, nowS); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, ws, devID, kind, role, idState, lifecycle, devID, nowS, nowS); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from, valid_to)
			VALUES (?, ?, ?, 'snmp', ?, ?)`, ws, devID, addr, nowS, vTo)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func activeWSCheck(st *storage.Store) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, ws string) (bool, error) {
		var status string
		err := st.Reader().QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if err == sql.ErrNoRows {
			return false, nil
		}
		return err == nil && status == "active", err
	}
}

type fakeResolverFunc func(ctx context.Context, name string) Answer

func (f fakeResolverFunc) ResolveA(ctx context.Context, name string) Answer { return f(ctx, name) }

func ptr[T any](v T) *T { return &v }

// B3-R01: B0 attribution, DeviceID binding, window clipping, unverified refusal,
// cross-workspace isolation across core/ap/player/static/isp/custom targets.
func TestB3R01AttributionAndCrossWorkspaceIsolation(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")

	base := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	now := base.Add(40 * time.Minute)
	endOld := now.Add(-45 * time.Second)
	startNew := now.Add(-30 * time.Second)

	// 192.0.2.10 belonged to ws-b [base, now-45s), then moved to ws-a verified device dev-core-a [now-30s, ∞).
	seedDeviceB0(t, st, "ws-b", "dev-core-b", "router", "core", "verified", "active", "192.0.2.10", base, &endOld)
	seedDeviceB0(t, st, "ws-a", "dev-core-a", "router", "core", "verified", "active", "192.0.2.10", startNew, nil)
	// Provisional (unverified) core device in ws-a: must NOT be attributed for infra ping.
	seedDeviceB0(t, st, "ws-a", "dev-prov-a", "switch", "stage", "provisional", "active", "192.0.2.11", base, nil)
	// Address currently held concurrently by ws-b verified device: ws-a AP/static/ISP/player must isolate it.
	seedDeviceB0(t, st, "ws-b", "dev-other-holder", "server", "server", "verified", "active", "192.0.2.20", base, nil)

	// Series for 192.0.2.10 has failing samples BEFORE startNew [now-56s..now-46s] and healthy 5ms samples AFTER startNew [now-26s..now].
	early := probes(map[string]string{"job": "infra-core-ping", "target_ip": "192.0.2.10", "instance": "192.0.2.10"},
		now.Add(-56*time.Second), now.Add(-46*time.Second), 2*time.Second, func(time.Time) float64 { return 0 }, nil, 0)
	late := probes(map[string]string{"job": "infra-core-ping", "target_ip": "192.0.2.10", "instance": "192.0.2.10"},
		now.Add(-26*time.Second), now, 2*time.Second, always(1), nil, 5)
	merged10 := make([]infra.Series, len(early))
	for i := range early {
		merged10[i] = infra.Series{Labels: early[i].Labels, Samples: append(append([]infra.Sample{}, early[i].Samples...), late[i].Samples...)}
	}
	provSeries := probes(map[string]string{"job": "infra-dist-ping", "target_ip": "192.0.2.11", "instance": "192.0.2.11"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)
	conflictSeries := probes(map[string]string{"job": "infra-ap-ping", "target_ip": "192.0.2.20", "instance": "192.0.2.20"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)
	ispConflictSeries := probes(map[string]string{"job": "infra-isp-ping", "target_ip": "192.0.2.20", "instance": "192.0.2.20"},
		now.Add(-time.Minute), now, 2*time.Second, always(1), nil, 4)

	rd := &promqlFake{series: append(append(merged10, provSeries...), append(conflictSeries, ispConflictSeries...)...)}

	clk := now
	cfgA, err := Validate("ws-a", WorkspaceFile{
		Targets: []TargetFile{
			{Job: "infra-core-ping", Address: "192.0.2.10", Name: "core"},
			{Job: "infra-dist-ping", Address: "192.0.2.11", Name: "stage-sw"},
			{Job: "infra-ap-ping", Address: "192.0.2.20", Name: "ap-held"},
			{Job: "infra-isp-ping", Address: "192.0.2.20", Name: "isp-held"},
		},
		Custom: CustomFile{Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{
		Reader:          rd,
		Custom:          &CustomStore{Store: st, Now: func() time.Time { return clk }},
		Attributor:      infra.StoreAttributor{Store: st},
		ActiveWorkspace: activeWSCheck(st),
		ExtraClaims: func() map[string]map[string]bool {
			return map[string]map[string]bool{"192.0.2.30": {"ws-b": true}}
		},
		Now: func() time.Time { return clk },
	})
	// Add static server target colliding with ws-b extra claim 192.0.2.30.
	cfgA.Targets = append(cfgA.Targets, TargetFile{Job: "infra-srv-ping", Address: "192.0.2.30", Name: "srv-claim"})
	rt.Apply([]Config{cfgA})
	rt.Refresh(context.Background(), "ws-a")

	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("missing ws-a view")
	}
	byKey := map[string]Result{}
	for _, r := range v.Targets {
		byKey[r.Key] = r
	}
	core := byKey["infra-core-ping|192.0.2.10"]
	if core.Scope != "ok" || core.DeviceID != "dev-core-a" || core.State != "up" {
		t.Fatalf("core attribution: %+v", core)
	}
	// None of the early ws-b failure samples (< startNew) may appear in core.Trend!
	for _, pt := range core.Trend {
		at, err := timefmt.Parse(pt.At)
		if err != nil || at.Before(startNew) {
			t.Fatalf("leaked pre-ownership sample into core trend: %s < %s", pt.At, startNew)
		}
	}
	if sw := byKey["infra-dist-ping|192.0.2.11"]; sw.Scope == "ok" || sw.State != "unknown" {
		t.Fatalf("provisional switch must not be attributed: %+v", sw)
	}
	if ap := byKey["infra-ap-ping|192.0.2.20"]; ap.Scope != "held_by_other_workspace" || ap.State != "unknown" {
		t.Fatalf("cross-ws held AP must be isolated: %+v", ap)
	}
	if isp := byKey["infra-isp-ping|192.0.2.20"]; isp.Scope != "held_by_other_workspace" || isp.State != "unknown" {
		t.Fatalf("cross-ws held ISP must be isolated: %+v", isp)
	}
	if srv := byKey["infra-srv-ping|192.0.2.30"]; srv.Scope != "held_by_other_workspace" || srv.State != "unknown" {
		t.Fatalf("extra claim server must be isolated: %+v", srv)
	}
}

// B3-R01 history: IPv4 A->B->A revision isolation, DNS A->B->A + late old-gen exclusion,
// deleted custom target bounded history + retention boundary, deleted device:<id>:<job> history.
func TestB3R01HistoryCustomABAAndDeletedBounded(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")

	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	clk := base
	cs := &CustomStore{Store: st, Now: func() time.Time { return clk }}
	pol := func(netip.Addr) (string, string) { return PolicyOK, "" }

	// 1) IPv4 A->B->A across r1 (198.51.100.10), r2 (198.51.100.20), r3 (198.51.100.10).
	ct, err := cs.Create(context.Background(), &allowGuard{}, "ws-a", CustomChange{
		Name: ptr("match-srv"), Group: ptr("Server"), Kind: ptr(KindIPv4), Address: ptr("198.51.100.10"), Enabled: ptr(true),
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	clk = base.Add(10 * time.Minute)
	ct, err = cs.Update(context.Background(), &allowGuard{}, "ws-a", ct.ID, ct.Revision, CustomChange{Kind: ptr(KindIPv4), Address: ptr("198.51.100.20")}, pol)
	if err != nil {
		t.Fatal(err)
	}
	// Note ws-b holds 198.51.100.10 during the gap [12m, 18m) while ws-a moved to 198.51.100.20!
	gStart, gEnd := base.Add(12*time.Minute), base.Add(18*time.Minute)
	seedDeviceB0(t, st, "ws-b", "other-b", "server", "server", "verified", "active", "198.51.100.10", gStart, &gEnd)
	clk = base.Add(20 * time.Minute)
	ct, err = cs.Update(context.Background(), &allowGuard{}, "ws-a", ct.ID, ct.Revision, CustomChange{Kind: ptr(KindIPv4), Address: ptr("198.51.100.10")}, pol)
	if err != nil {
		t.Fatal(err)
	}
	clk = base.Add(30 * time.Minute)
	// Disable & delete target at +30m -> open windows must close cleanly.
	if err := cs.Delete(context.Background(), &allowGuard{}, "ws-a", ct.ID, ct.Revision); err != nil {
		t.Fatal(err)
	}

	// DNS A->B->A across gen 1 (8.8.4.4 [0m, 10m)), gen 2 (8.8.8.8 [10m, 20m)), gen 3 (8.8.4.4 [20m, 30m)).
	clk = base
	dnsCT, err := cs.Create(context.Background(), &allowGuard{}, "ws-a", CustomChange{
		Name: ptr("dns-aba"), Group: ptr("Remote"), Kind: ptr(KindDNS), Address: ptr("aba.example.test"), Enabled: ptr(true),
	}, pol)
	if err != nil {
		t.Fatal(err)
	}
	tks, err := cs.Due(context.Background(), "ws-a", clk, 10)
	if err != nil || len(tks) != 1 {
		t.Fatalf("due dns1: %+v %v", tks, err)
	}
	if _, oc, err := cs.Commit(context.Background(), tks[0], Answer{IPs: []netip.Addr{netip.MustParseAddr("8.8.4.4")}, TTL: 600, StartedAt: clk}, AddressPolicy{}); err != nil || oc != CommitApplied {
		t.Fatalf("commit dns gen1: %s %v", oc, err)
	}
	clk = base.Add(10 * time.Minute)
	tks, err = cs.Due(context.Background(), "ws-a", clk, 10)
	if err != nil || len(tks) != 1 {
		t.Fatalf("due dns2: %+v %v", tks, err)
	}
	if _, oc, err := cs.Commit(context.Background(), tks[0], Answer{IPs: []netip.Addr{netip.MustParseAddr("8.8.8.8")}, TTL: 600, StartedAt: clk}, AddressPolicy{}); err != nil || oc != CommitApplied {
		t.Fatalf("commit dns gen2: %s %v", oc, err)
	}
	clk = base.Add(20 * time.Minute)
	tks, err = cs.Due(context.Background(), "ws-a", clk, 10)
	if err != nil || len(tks) != 1 {
		t.Fatalf("due dns3: %+v %v", tks, err)
	}
	if _, oc, err := cs.Commit(context.Background(), tks[0], Answer{IPs: []netip.Addr{netip.MustParseAddr("8.8.4.4")}, TTL: 1800, StartedAt: clk}, AddressPolicy{}); err != nil || oc != CommitApplied {
		t.Fatalf("commit dns gen3: %s %v", oc, err)
	}

	// Build raw series for custom target:
	// r1 active (0m, 10m): RTT 2ms
	// gap while ws-b holds IP (12m..17m): RTT 99ms (must NOT be attributed to ws-a!)
	// r2 active (10m, 20m): RTT 5ms
	// r3 active (20m, 30m): RTT 8ms
	// after delete (32m..35m): RTT 77ms (must NOT leak!)
	sA1 := probes(map[string]string{"job": "custom-ping", "target_ip": "198.51.100.10", "custom_id": ct.ID},
		base.Add(time.Minute), base.Add(9*time.Minute), time.Minute, always(1), nil, 2)
	sGap := probes(map[string]string{"job": "custom-ping", "target_ip": "198.51.100.10", "custom_id": ct.ID},
		base.Add(13*time.Minute), base.Add(17*time.Minute), time.Minute, always(1), nil, 99)
	sA3 := probes(map[string]string{"job": "custom-ping", "target_ip": "198.51.100.10", "custom_id": ct.ID},
		base.Add(21*time.Minute), base.Add(29*time.Minute), time.Minute, always(1), nil, 8)
	sAfter := probes(map[string]string{"job": "custom-ping", "target_ip": "198.51.100.10", "custom_id": ct.ID},
		base.Add(32*time.Minute), base.Add(35*time.Minute), time.Minute, always(1), nil, 77)
	mergedA := make([]infra.Series, len(sA1))
	for i := range sA1 {
		var pts []infra.Sample
		pts = append(pts, sA1[i].Samples...)
		pts = append(pts, sGap[i].Samples...)
		pts = append(pts, sA3[i].Samples...)
		pts = append(pts, sAfter[i].Samples...)
		mergedA[i] = infra.Series{Labels: sA1[i].Labels, Samples: pts}
	}
	sB := probes(map[string]string{"job": "custom-ping", "target_ip": "198.51.100.20", "custom_id": ct.ID},
		base.Add(11*time.Minute), base.Add(19*time.Minute), time.Minute, always(1), nil, 5)

	// DNS series: gen1 valid (1m..9m RTT 3ms), late old-gen1 sample during gen2 at 12m (RTT 66ms on 8.8.4.4 must be excluded!), gen2 valid (11m..19m RTT 6ms), gen3 valid (21m..29m RTT 9ms).
	dA1 := probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.4.4", "custom_id": dnsCT.ID},
		base.Add(time.Minute), base.Add(9*time.Minute), time.Minute, always(1), nil, 3)
	dLate := probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.4.4", "custom_id": dnsCT.ID},
		base.Add(12*time.Minute), base.Add(15*time.Minute), time.Minute, always(1), nil, 66)
	dA3 := probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.4.4", "custom_id": dnsCT.ID},
		base.Add(21*time.Minute), base.Add(29*time.Minute), time.Minute, always(1), nil, 9)
	mergedDNS30 := make([]infra.Series, len(dA1))
	for i := range dA1 {
		var pts []infra.Sample
		pts = append(pts, dA1[i].Samples...)
		pts = append(pts, dLate[i].Samples...)
		pts = append(pts, dA3[i].Samples...)
		mergedDNS30[i] = infra.Series{Labels: dA1[i].Labels, Samples: pts}
	}
	dB := probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.8.8", "custom_id": dnsCT.ID},
		base.Add(11*time.Minute), base.Add(19*time.Minute), time.Minute, always(1), nil, 6)

	// 2) Deleted core device dev-ret on 198.51.100.50: owned by ws-a [base, +15m), later by ws-b [+18m, +40m).
	dEnd := base.Add(15 * time.Minute)
	seedDeviceB0(t, st, "ws-a", "dev-ret", "router", "core", "verified", "retired", "198.51.100.50", base, &dEnd)
	bStart := base.Add(18 * time.Minute)
	seedDeviceB0(t, st, "ws-b", "dev-b-takeover", "router", "core", "verified", "active", "198.51.100.50", bStart, nil)
	devOK := probes(map[string]string{"job": "infra-core-ping", "target_ip": "198.51.100.50", "instance": "198.51.100.50"},
		base.Add(time.Minute), base.Add(14*time.Minute), time.Minute, always(1), nil, 3)
	devLeak := probes(map[string]string{"job": "infra-core-ping", "target_ip": "198.51.100.50", "instance": "198.51.100.50"},
		base.Add(20*time.Minute), base.Add(30*time.Minute), time.Minute, always(1), nil, 55)
	mergedDev := make([]infra.Series, len(devOK))
	for i := range devOK {
		mergedDev[i] = infra.Series{Labels: devOK[i].Labels, Samples: append(append([]infra.Sample{}, devOK[i].Samples...), devLeak[i].Samples...)}
	}

	var allSeries []infra.Series
	allSeries = append(allSeries, mergedA...)
	allSeries = append(allSeries, sB...)
	allSeries = append(allSeries, mergedDNS30...)
	allSeries = append(allSeries, dB...)
	allSeries = append(allSeries, mergedDev...)
	rd := &rangeFake{series: allSeries}
	queryNow := base.Add(40 * time.Minute)
	h := &Historian{
		Reader:     rd,
		Windows:    cs,
		Custom:     cs,
		Attributor: infra.StoreAttributor{Store: st},
		Store:      st,
		Retention:  MaxHistorySpan,
		Timeout:    5 * time.Second,
		Now:        func() time.Time { return queryNow },
	}
	h.Init()

	// Query deleted custom target across all revisions: custom:<id> -> must return 3 segments (r1: 2ms, r2: 5ms, r3: 8ms), NO 99ms or 77ms!
	res, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"custom:" + ct.ID}, Start: base, End: base.Add(38 * time.Minute)}, func(string) time.Duration { return time.Minute })
	if err != nil {
		t.Fatal(err)
	}
	segs := res.Series[0].Segments
	if len(segs) != 3 || *segs[0].Stats.RTTAvgMs != 2 || *segs[1].Stats.RTTAvgMs != 5 || *segs[2].Stats.RTTAvgMs != 8 {
		t.Fatalf("custom A->B->A segments unexpected: %+v", segs)
	}
	// Query DNS A->B->A -> must return 3 segments (3ms, 6ms, 9ms), late 66ms excluded!
	resDNS, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"custom:" + dnsCT.ID}, Start: base, End: base.Add(38 * time.Minute)}, func(string) time.Duration { return time.Minute })
	if err != nil {
		t.Fatal(err)
	}
	dSegs := resDNS.Series[0].Segments
	if len(dSegs) != 3 || *dSegs[0].Stats.RTTAvgMs != 3 || *dSegs[1].Stats.RTTAvgMs != 6 || *dSegs[2].Stats.RTTAvgMs != 9 {
		t.Fatalf("DNS A->B->A segments unexpected (late old-gen leak?): %+v", dSegs)
	}
	// Specific revision r2 returns ONLY r2 (5ms).
	resR2, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"custom:" + ct.ID + ":r2"}, Start: base, End: base.Add(38 * time.Minute)}, func(string) time.Duration { return time.Minute })
	if err != nil || len(resR2.Series[0].Segments) != 1 || *resR2.Series[0].Segments[0].Stats.RTTAvgMs != 5 {
		t.Fatalf("r2 history: %+v %v", resR2, err)
	}
	// Outside deleted target window -> 404 NotFound.
	if _, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"custom:" + ct.ID}, Start: base.Add(31 * time.Minute), End: base.Add(38 * time.Minute)}, nil); apperr.As(err).Code != apperr.CodeNotFound {
		t.Fatalf("post-delete window must be 404, got %v", err)
	}
	// Deleted infra device via device:<id>:<job>: gets only ws-a [0, 15m) samples (3ms), zero 55ms samples.
	resDev, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"device:dev-ret:infra-core-ping"}, Start: base, End: base.Add(38 * time.Minute)}, func(string) time.Duration { return time.Minute })
	if err != nil || len(resDev.Series[0].Segments) != 1 || *resDev.Series[0].Segments[0].Stats.RTTAvgMs != 3 {
		t.Fatalf("deleted device history: %+v %v", resDev, err)
	}
	// Beyond retention window -> rejected.
	if has, _ := h.HasHistoricalTarget(context.Background(), "ws-a", "custom:"+ct.ID, base.Add(-10*24*time.Hour), base.Add(-8*24*time.Hour)); has {
		t.Fatal("window beyond 7d retention must not report historical target")
	}
}

// B3-R02: DNS commitHook race fence + TargetDir full publish/revoke/orphan/retry/PrometheusConsumed lifecycle.
func TestB3R02DNSFenceAndTargetDirLifecycle(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")

	dirPath := filepath.Join(t.TempDir(), "custom-targets")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}
	td, err := OpenTargetDir(dirPath)
	if err != nil {
		t.Fatal(err)
	}
	// Seed orphan file from a previous run / removed workspace.
	if _, err := td.Publish("orphan-ws", []PublishTarget{{ID: "id1", Name: "o", Group: "Server", IP: "198.51.100.99", Revision: 1}}); err != nil {
		t.Fatal(err)
	}

	clk := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	cs := &CustomStore{Store: st, Now: func() time.Time { return clk }}
	pol := func(netip.Addr) (string, string) { return PolicyOK, "" }
	ctDNS, err := cs.Create(context.Background(), &allowGuard{}, "ws-a", CustomChange{
		Name: ptr("api-dns"), Group: ptr("Remote"), Kind: ptr(KindDNS), Address: ptr("dns.example.test"), Enabled: ptr(true),
	}, pol)
	if err != nil {
		t.Fatal(err)
	}

	rd := &promqlFake{}
	var hookFn atomic.Value
	cs.commitHook = func() {
		if fn, ok := hookFn.Load().(func()); ok && fn != nil {
			fn()
		}
	}

	ns := netip.MustParseAddrPort("192.0.2.53:53")
	rt := NewRuntime(Options{
		Reader:    rd,
		Custom:    cs,
		TargetDir: &td,
		NewResolver: func([]netip.AddrPort) Resolver {
			return fakeResolverFunc(func(context.Context, string) Answer {
				return Answer{IPs: []netip.Addr{netip.MustParseAddr("8.8.4.4")}, TTL: 60, StartedAt: clk}
			})
		},
		Attributor:      infra.StoreAttributor{Store: st},
		ActiveWorkspace: activeWSCheck(st),
		Now:             func() time.Time { return clk },
	})

	cfgPub := Config{WorkspaceID: "ws-a", LossPct: 5, RTTMs: 100, Custom: CustomConfig{Enabled: true, Publish: true, Nameservers: []netip.AddrPort{ns}}}
	rt.Apply([]Config{cfgPub})
	// Simulate config change inside DNS commitHook -> CommitWithFence must fence stale commit!
	hookFired := false
	hookFn.Store(func() {
		if !hookFired {
			hookFired = true
			cfgNew := cfgPub
			cfgNew.RTTMs = 150
			rt.Apply([]Config{cfgNew})
		}
	})
	rt.Refresh(context.Background(), "ws-a")
	if stats := rt.Stats(); stats.StaleCommits < 1 {
		t.Fatalf("expected >=1 stale commit from ConfigGen fence race, got %+v", stats)
	}
	hookFn.Store(func() {})

	// Next refresh with stable config succeeds -> file published, PrometheusConsumed="pending".
	clk = clk.Add(3 * time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v, ok := rt.Get("ws-a")
	if !ok || !v.PublicationStatus.FilePublished || v.PublicationStatus.PrometheusConsumed != PromConsumedPending {
		t.Fatalf("expected published + prom pending, got %+v", v)
	}
	if exists, _ := td.Exists("ws-a"); !exists {
		t.Fatal("target file ws-a missing after publish")
	}
	if exists, _ := td.Exists("orphan-ws"); exists {
		t.Fatal("orphan-ws target file was not cleaned up")
	}

	// Provide Prometheus sample -> PrometheusConsumed becomes "confirmed"!
	rd.mu.Lock()
	rd.series = probes(map[string]string{"job": "custom-ping", "target_ip": "8.8.4.4", "instance": ctDNS.ID, "custom_id": ctDNS.ID},
		clk.Add(time.Second), clk.Add(2*time.Second), time.Second, always(1), nil, 12)
	rd.mu.Unlock()
	clk = clk.Add(2 * time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v, _ = rt.Get("ws-a")
	if v.PublicationStatus.PrometheusConsumed != PromConsumedConfirmed || !v.PublicationStatus.NewGenerationSampled {
		t.Fatalf("expected prom confirmed, got %+v", v.PublicationStatus)
	}

	// Make the revocation fail, then set Publish=false -> RetryPending=true
	// (PublishRevokeFailed). The published file is replaced by a directory
	// at the same path: a permission bit would not stop a root test run.
	blocked := td.Path("ws-a")
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgNoPub := cfgPub
	cfgNoPub.Custom.Publish = false
	rt.Apply([]Config{cfgNoPub})
	clk = clk.Add(2 * time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v, _ = rt.Get("ws-a")
	if v.Publication != PublishRevokeFailed || !v.PublicationStatus.RetryPending {
		t.Fatalf("expected revoke_failed + RetryPending when dir unwritable, got pub=%s status=%+v", v.Publication, v.PublicationStatus)
	}
	// Clear the obstruction -> the retry succeeds and nothing is left.
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	clk = clk.Add(2 * time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v, _ = rt.Get("ws-a")
	if v.Publication != PublishRevoked || v.PublicationStatus.RetryPending || v.PublicationStatus.FilePublished {
		t.Fatalf("expected revoked after retry, got pub=%s status=%+v", v.Publication, v.PublicationStatus)
	}
	if exists, _ := td.Exists("ws-a"); exists {
		t.Fatal("target file ws-a must be removed when Publish=false")
	}
}

// B3-R03: 0.0ms RTT preservation, up=0/probe_success!=0|1 invalidation,
// raw vs aggregate parity, percentile sample count rules, and Singleflight isolation.
func TestB3R03ProbeValidityParityPercentilesAndSingleflight(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	labels := func(name, ip string) map[string]string {
		m := map[string]string{"__name__": name, "job": "infra-core-ping", "target_ip": ip, "instance": ip}
		if name == "probe_icmp_duration_seconds" {
			m["phase"] = "rtt"
		}
		return m
	}

	// Build 3h window for parity + threshold checks on 10.1.1.1:
	// - Every timestamp at +30s step:
	//   - Include RTT=0.0s on first sample (0.0ms MUST be preserved!), plus normal 2ms..10ms
	//   - Include an up=0 with probe_success=1 (must be ScrapeFailure, NOT Probe!)
	//   - Include an up=1 with probe_success=0.5 (must be ScrapeFailure!)
	start3h := now.Add(-3 * time.Hour)
	var upPts, succPts, rttPts []infra.Sample
	for i := 0; i < 360; i++ {
		at := start3h.Add(time.Duration(i)*30*time.Second + 5*time.Second)
		switch {
		case i == 0 || i == 359:
			upPts = append(upPts, infra.Sample{At: at, V: 1})
			succPts = append(succPts, infra.Sample{At: at, V: 1})
			rttPts = append(rttPts, infra.Sample{At: at, V: 0.0}) // 0.0ms!
		case i == 1:
			upPts = append(upPts, infra.Sample{At: at, V: 0})
			succPts = append(succPts, infra.Sample{At: at, V: 1}) // scrape failed!
		case i == 2:
			upPts = append(upPts, infra.Sample{At: at, V: 1})
			succPts = append(succPts, infra.Sample{At: at, V: 0.5}) // non-binary invalid!
		case i%10 == 0:
			upPts = append(upPts, infra.Sample{At: at, V: 1})
			succPts = append(succPts, infra.Sample{At: at, V: 0})
		default:
			upPts = append(upPts, infra.Sample{At: at, V: 1})
			succPts = append(succPts, infra.Sample{At: at, V: 1})
			rttPts = append(rttPts, infra.Sample{At: at, V: float64(i%5+1) / 1000})
		}
	}
	rd := &rangeFake{series: []infra.Series{
		{Labels: labels("up", "10.1.1.1"), Samples: upPts},
		{Labels: labels("probe_success", "10.1.1.1"), Samples: succPts},
		{Labels: labels("probe_icmp_duration_seconds", "10.1.1.1"), Samples: rttPts},
	}}

	// Compute realtime trend on 10.1.1.1 -> must preserve 0.0ms RTT point and count up=0 as invalid!
	resRT := Compute(Input{Targets: []Target{{Key: "infra-core-ping|10.1.1.1", Job: "infra-core-ping", Address: "10.1.1.1", Scope: "ok"}}, Series: rd.series[:3]}, now)
	if len(resRT[0].Trend) == 0 || resRT[0].Trend[len(resRT[0].Trend)-1].RTTms == nil || *resRT[0].Trend[len(resRT[0].Trend)-1].RTTms != 0 {
		t.Fatalf("realtime Compute must preserve 0.0ms RTT: %+v", resRT[0].Trend)
	}

	// Raw vs Aggregate parity: compare rawStatsBounded directly against Historian 3h aggregate!
	rawProm := make([]prom.RawSeries, 3)
	for si, s := range rd.series {
		rawProm[si] = prom.RawSeries{Labels: s.Labels}
		for _, p := range s.Samples {
			rawProm[si].Samples = append(rawProm[si].Samples, prom.Sample{T: float64(p.At.UnixMilli()) / 1000, V: p.V})
		}
	}
	_, directStats := rawStatsBounded(rawProm, start3h, now, false, false)

	h := NewHistorian(rd, nil)
	tgt := Result{Target: Target{Key: "infra-core-ping|10.1.1.1", Job: "infra-core-ping", Address: "10.1.1.1", Scope: "ok"}}
	resAgg, err := h.Read(context.Background(), "w1", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: start3h, End: now}, func(string) time.Duration { return 30 * time.Second })
	if err != nil {
		t.Fatal(err)
	}
	aggStats := resAgg.Series[0].Segments[0].Stats
	if aggStats.Probes != directStats.Probes || aggStats.Failures != directStats.Failures ||
		aggStats.ScrapeFailures != directStats.ScrapeFailures || aggStats.RTTSamples != directStats.RTTSamples ||
		*aggStats.RTTMinMs != 0 || *aggStats.RTTMinMs != *directStats.RTTMinMs || *aggStats.RTTMaxMs != *directStats.RTTMaxMs {
		t.Fatalf("raw vs aggregate parity mismatch: agg=%+v raw=%+v", aggStats, directStats)
	}

	// Percentile thresholds on raw queries: 10 samples (<20), 25 samples (20..99), 105 samples (>=100).
	checkPct := func(n int, wantP95, wantP99 bool) {
		var u, p, r []infra.Sample
		for i := 0; i < n; i++ {
			at := now.Add(-time.Duration(n-i) * time.Second)
			u = append(u, infra.Sample{At: at, V: 1})
			p = append(p, infra.Sample{At: at, V: 1})
			r = append(r, infra.Sample{At: at, V: float64(i+1) / 1000})
		}
		h2 := NewHistorian(&rangeFake{series: []infra.Series{
			{Labels: labels("up", "10.1.1.2"), Samples: u},
			{Labels: labels("probe_success", "10.1.1.2"), Samples: p},
			{Labels: labels("probe_icmp_duration_seconds", "10.1.1.2"), Samples: r},
		}}, nil)
		t2 := Result{Target: Target{Key: "infra-core-ping|10.1.1.2", Job: "infra-core-ping", Address: "10.1.1.2", Scope: "ok"}}
		res, err := h2.Read(context.Background(), "w1", viewOf(t2), HistoryRequest{Keys: []string{t2.Key}, Start: now.Add(-10 * time.Minute), End: now}, func(string) time.Duration { return time.Second })
		if err != nil {
			t.Fatal(err)
		}
		st := res.Series[0].Segments[0].Stats
		if st.RTTP50Ms == nil || (st.RTTP95Ms != nil) != wantP95 || (st.RTTP99Ms != nil) != wantP99 {
			t.Fatalf("n=%d percentiles unexpected: %+v", n, st)
		}
	}
	checkPct(10, false, false)
	checkPct(25, true, false)
	checkPct(105, true, true)

	// Singleflight key includes ConfigGeneration & CustomRevision (different gens do NOT merge; identical ones merge).
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	sfReader := slowFakeReader{onRead: func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}}
	hsf := &Historian{Reader: sfReader}
	hsf.Init()
	v1 := viewOf(tgt)
	v1.ConfigGeneration, v1.CustomRevision = 1, 1
	v2 := viewOf(tgt)
	v2.ConfigGeneration, v2.CustomRevision = 1, 2
	req := HistoryRequest{Keys: []string{tgt.Key}, Start: now.Add(-10 * time.Minute), End: now}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		_, _ = hsf.Read(context.Background(), "w1", v1, req, nil)
	}()
	<-entered
	go func() {
		defer wg.Done()
		_, _ = hsf.Read(context.Background(), "w1", v1, req, nil) // merges!
	}()
	go func() {
		defer wg.Done()
		_, _ = hsf.Read(context.Background(), "w1", v2, req, nil) // separate CustomRevision -> does NOT merge!
	}()
	// Wait until waiter joins before releasing.
	deadline := time.Now().Add(2 * time.Second)
	for hsf.Stats().FlightsMerged == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	wg.Wait()
	if hsf.Stats().FlightsMerged < 1 || calls.Load() != 2 {
		t.Fatalf("expected 1 merged flight and 2 separate backend calls across CustomRevision, got merged=%d calls=%d", hsf.Stats().FlightsMerged, calls.Load())
	}
}

type slowFakeReader struct {
	onRead func()
}

func (s slowFakeReader) QueryRawSamples(context.Context, string, time.Time) ([]prom.RawSeries, error) {
	s.onRead()
	return nil, nil
}

func (s slowFakeReader) QueryRange(context.Context, string, time.Time, time.Time, time.Duration) ([]prom.RawSeries, error) {
	return nil, nil
}
