package infra

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

type hookReader struct {
	base Reader
	mu   sync.Mutex
	fn   func(promql string, at time.Time)
}

func (h *hookReader) QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]prom.RawSeries, error) {
	h.mu.Lock()
	fn := h.fn
	h.mu.Unlock()
	if fn != nil {
		fn(promql, at)
	}
	return h.base.QueryRawSamples(ctx, promql, at)
}

func closeoutWL(publish, verified bool) Wireless {
	return Wireless{
		Enabled:               true,
		Controller:            "unpoller:9130",
		Sites:                 []string{"default"},
		APRanges:              []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
		PublishTargets:        publish,
		LabelContractVerified: verified,
	}
}

func readFileSDTargets(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file_sd %s: %v", path, err)
	}
	var doc []struct {
		Targets []string `json:"targets"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("unmarshal %s: %v (%s)", path, err, b)
	}
	var out []string
	for _, g := range doc {
		out = append(out, g.Targets...)
	}
	return out
}

// Close-out 1: current rate and interface status must come from the currently
// active continuity segment while preserving historical trend points.
func TestCloseout1CurrentSegmentRequired(t *testing.T) {
	base := time.Date(2026, 11, 20, 10, 0, 5, 0, time.UTC)
	switchAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	from := switchAt.Add(-15 * time.Minute)
	sampleEnd := time.Date(2026, 11, 20, 9, 59, 50, 0, time.UTC)

	// WAN: old segment ended 10:00:00, new segment starts 10:00:00, no samples in [10:00:00, 10:00:05].
	cfg := baseConfig()
	inv := discover(Inventory{}, "192.0.2.1", from, true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, switchAt)
	oldSeg := Seg{From: from.Add(-time.Hour), To: switchAt, DeviceID: "dev-old", PortID: "port-old", IfIndex: 1, Epoch: "b1"}
	curSeg := Seg{From: switchAt, DeviceID: "dev-new", PortID: "port-new", IfIndex: 1, Epoch: "b2"}
	inv.Lines[0].DeviceID, inv.Lines[0].PortID = "dev-new", "port-new"

	wanSeries := []Series{
		counterSeries("ifHCInOctets", "192.0.2.1", 1, mbpsCounter(40, from, sampleEnd)),
		counterSeries("ifHCOutOctets", "192.0.2.1", 1, mbpsCounter(10, from, sampleEnd)),
	}
	wanSeries = append(wanSeries, evidenceSeries("192.0.2.1", 1, from, sampleEnd, from.Add(-time.Hour))...)
	wanBind := bindings().with(inv.Lines[0].ID, oldSeg, curSeg)
	res := ComputeWAN(inv.Lines, wanSeries, "", wanBind, 10*time.Second, base, base)
	l := res.Lines[0]
	if l.DeviceID != "dev-new" || l.PortID != "port-new" || l.In.Validity != "unknown" || l.In.BPS != nil || l.In.SampleAt != nil || l.In.Reason != "current_segment_pending" || l.In.Continuity != "" {
		t.Fatalf("WAN leaked old segment as current: %+v", l.In)
	}
	// Valid historical points before switchAt are preserved.
	histOK := 0
	for _, p := range l.In.Points {
		if parseStamp(p.T).Before(switchAt) && near(p.BPS, 40e6) {
			histOK++
		}
	}
	if histOK == 0 {
		t.Fatalf("WAN lost historical points: %+v", l.In.Points)
	}

	// Only 1 sample inside new segment (still lacks a pair inside current segment).
	oneNewIn := append([]Sample(nil), wanSeries[0].Samples...)
	oneNewIn = append(oneNewIn, Sample{At: base.Add(-2 * time.Second), V: 1e10})
	wanOne := append([]Series(nil), wanSeries...)
	wanOne[0] = counterSeries("ifHCInOctets", "192.0.2.1", 1, oneNewIn)
	lOne := ComputeWAN(inv.Lines, wanOne, "", wanBind, 10*time.Second, base, base).Lines[0]
	if lOne.In.BPS != nil || lOne.In.Validity != "unknown" || lOne.In.Reason != "current_segment_pending" {
		t.Fatalf("WAN paired across segment boundary with single new sample: %+v", lOne.In)
	}

	// Remote OB & Business VLAN: old segment up to 09:59:50, new segment at 10:00:00, query at 10:00:05.
	for _, tc := range []struct {
		domain string
		items  []bcItem
		iface  string
		idx    int
		ifv    time.Duration
		key    string
		target string
		ujob   string
	}{
		{DomainRemoteOB, obItems, "tunnel1", 12, 10 * time.Second, "ob-1", "192.0.2.1", WANUptimeJob},
		{DomainBusinessVLAN, vItems, "Vl20", 120, 30 * time.Second, "vlan-20", "192.0.2.5", UptimeJob},
	} {
		s := append(port(tc.domain, tc.target, tc.iface, itoa(tc.idx), 8, from, sampleEnd), upSeries(tc.domain, tc.target, from, sampleEnd))
		s = append(s, Series{Labels: map[string]string{"__name__": "sysUpTime", "job": tc.ujob, "target_ip": tc.target}, Samples: []Sample{{At: from, V: 60000}}})
		oldBC := Seg{From: from.Add(-time.Hour), To: switchAt, DeviceID: "dev-old", PortID: "p-old", IfIndex: tc.idx, Epoch: "b1"}
		curBC := Seg{From: switchAt, DeviceID: "dev-new", PortID: "p-new", IfIndex: tc.idx, Epoch: "b2"}
		bBC := bindings().with(tc.key, oldBC, curBC)
		rBC := ComputeBC(tc.domain, tc.items, s, "", bBC, tc.ifv, base, base)
		card := rBC.Items[0]
		if card.RX.BPS != nil || card.RX.Validity != "unknown" || card.RX.Reason != "current_segment_pending" || card.InterfaceStatus != "unknown" || card.InterfaceSampleAt != nil {
			t.Fatalf("%s leaked old segment as current: %+v", tc.domain, card)
		}
		if len(card.RX.Points) == 0 || !near(card.RX.Points[len(card.RX.Points)-3].BPS, 8e6) {
			t.Fatalf("%s failed to keep historical points before switch: %+v", tc.domain, card.RX.Points)
		}
	}
}

func itoa(n int) string { return jsonNumber(n) }

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Close-out 1: HA and Resources reject old-segment samples and keep current values unknown.
func TestCloseout1HAAndResourcesCurrentSegment(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 5, 0, time.UTC)
	switchAt := now.Add(-5 * time.Second)
	sampleAt := now.Add(-15 * time.Second)

	cfg := runtimeConfig()
	cfg.Resources = []Resource{{ID: "res:192.0.2.5", ResourceFile: ResourceFile{Name: "sw", Vendor: "cisco", Address: "192.0.2.5"}}}

	b := bindings()
	for _, u := range cfg.Firewall.Units {
		old := Seg{From: epoch0, To: switchAt, DeviceID: "dev-old-" + u.Address}
		cur := Seg{From: switchAt, DeviceID: "dev-new-" + u.Address}
		b = b.with(haKey(u.Address), old, cur)
	}
	resOld := Seg{From: epoch0, To: switchAt, DeviceID: "dev-sw-old"}
	resCur := Seg{From: switchAt, DeviceID: "dev-sw-new"}
	b = b.with("res:192.0.2.5", resOld, resCur)

	f := Fetched{
		At: now,
		DomainAt: map[string]time.Time{
			"ha":       now,
			"resource": now,
			"gateway":  now,
		},
		Series: map[string][]Series{
			"ha": {
				haSeries("192.0.2.11", 4, sampleAt),
				haSeries("192.0.2.12", 3, sampleAt),
			},
			"resource": {
				{Labels: map[string]string{"__name__": "cpmCPUTotal5minRev", "job": ResourceJob, "target_ip": "192.0.2.5"}, Samples: []Sample{{At: sampleAt, V: 42}}},
				{Labels: map[string]string{"__name__": "ciscoMemoryPoolUsed", "job": ResourceJob, "target_ip": "192.0.2.5", "ciscoMemoryPoolType": "1"}, Samples: []Sample{{At: sampleAt, V: 400}}},
				{Labels: map[string]string{"__name__": "ciscoMemoryPoolFree", "job": ResourceJob, "target_ip": "192.0.2.5", "ciscoMemoryPoolType": "1"}, Samples: []Sample{{At: sampleAt, V: 600}}},
				{Labels: map[string]string{"__name__": "sysUpTime", "job": UptimeJob, "target_ip": "192.0.2.5"}, Samples: []Sample{{At: sampleAt, V: 90000}}},
			},
			"gateway": append(
				icmp("infra-core-ping", "192.0.2.50", now.Add(-2*time.Minute), now, 2*time.Second, always(1), nil, 3),
				icmp("infra-fw-ping", "192.0.2.1", now.Add(-2*time.Minute), now, 2*time.Second, always(1), nil, 3)...,
			),
		},
		Errors: map[string]string{},
		ByJob:  map[string]string{},
	}

	snap := Build(BuildInput{Config: cfg, Fetched: f, Bindings: b, Generation: 1}, now)
	for _, u := range snap.HA.Units {
		if u.Role != "unknown" || u.HAQuality != "missing" || u.HASampleAt != nil {
			t.Fatalf("HA unit leaked old-segment role: %+v", u)
		}
	}
	if snap.HA.Active != "" || snap.HA.Status != "unknown" {
		t.Fatalf("HA status/active leaked old segment: %+v", snap.HA)
	}
	if len(snap.Resources) != 1 {
		t.Fatalf("resources count: %d", len(snap.Resources))
	}
	r := snap.Resources[0]
	if r.DeviceID != "dev-sw-new" || r.CPUPercent.State != "unknown" || r.CPUPercent.Value != nil ||
		r.MemoryUsedFraction.State != "unknown" || r.UptimeSeconds.State != "unknown" {
		t.Fatalf("resource leaked old-segment data or reported stale memory: %+v", r)
	}

	// If binding is absent at query time, HA reports no_device_binding and Resource reports not_current.
	endedB := bindings()
	for _, u := range cfg.Firewall.Units {
		endedB = endedB.with(haKey(u.Address), Seg{From: epoch0, To: switchAt, DeviceID: "dev-old-" + u.Address})
	}
	endedB = endedB.with("res:192.0.2.5", Seg{From: epoch0, To: switchAt, DeviceID: "dev-sw-old"})
	snap2 := Build(BuildInput{Config: cfg, Fetched: f, Bindings: endedB, Generation: 1}, now)
	if snap2.HA.Units[0].HAQuality != "no_device_binding" || snap2.Resources[0].Binding != "not_current" {
		t.Fatalf("ended segment binding states: ha=%+v res=%+v", snap2.HA.Units[0], snap2.Resources[0])
	}
}

// Close-out 1: short other holder inside a sample interval (without any sample
// landing inside the other holder's interval) or after the latest sample.
func TestCloseout1FullIntervalOtherHolder(t *testing.T) {
	from := time.Date(2026, 11, 20, 9, 45, 0, 0, time.UTC)
	queryAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	sEnd := time.Date(2026, 11, 20, 9, 59, 50, 0, time.UTC)

	// Subcase A: short other holder [09:59:43, 09:59:47) strictly between samples (no sample falls inside it).
	otherWin := Interval{
		From: time.Date(2026, 11, 20, 9, 59, 43, 0, time.UTC),
		To:   time.Date(2026, 11, 20, 9, 59, 47, 0, time.UTC),
	}
	cfg := baseConfig()
	inv := discover(Inventory{}, "192.0.2.1", from, true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, queryAt)
	wanSeries := []Series{
		counterSeries("ifHCInOctets", "192.0.2.1", 1, mbpsCounter(50, from, sEnd)),
		counterSeries("ifHCOutOctets", "192.0.2.1", 1, mbpsCounter(10, from, sEnd)),
	}
	wanSeries = append(wanSeries, evidenceSeries("192.0.2.1", 1, from, sEnd, from.Add(-time.Hour))...)

	b := bindings().with(inv.Lines[0].ID, seg("dev-fw", "port-wan", 1))
	bb := b.By[inv.Lines[0].ID]
	bb.Others = []Interval{otherWin}
	b.By[inv.Lines[0].ID] = bb

	wl := ComputeWAN(inv.Lines, wanSeries, "", b, 10*time.Second, queryAt, queryAt).Lines[0]
	if wl.In.BPS != nil || wl.In.Validity != "unknown" || wl.In.Reason != "other_holder_in_interval" || wl.In.Steps["other_holder"] == 0 {
		t.Fatalf("WAN computed rate across hidden other holder: %+v", wl.In)
	}

	// Same hidden interval in Remote OB (ModeStep) and [09:59:52, 09:59:54) since last sample.
	obSeries := append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, sEnd), upSeries(DomainRemoteOB, "192.0.2.1", from, sEnd))
	obSeries = append(obSeries, Series{Labels: map[string]string{"__name__": "sysUpTime", "job": WANUptimeJob, "target_ip": "192.0.2.1"}, Samples: []Sample{{At: from, V: 60000}}})
	bOB := obBind()
	ob := bOB.By["ob-1"]
	ob.Others = []Interval{otherWin}
	bOB.By["ob-1"] = ob
	cardA := ComputeBC(DomainRemoteOB, obItems, obSeries, "", bOB, 10*time.Second, queryAt, queryAt).Items[0]
	if cardA.RX.BPS != nil || cardA.RX.Validity != "unknown" || cardA.RX.Steps["other_holder"] == 0 || cardA.RX.Reason != "other_holder_in_interval" {
		t.Fatalf("OB computed rate across other holder: %+v", cardA)
	}

	// Subcase B: other holder strictly between last sample (09:59:50) and queryAt (10:00:00).
	sinceWin := Interval{
		From: time.Date(2026, 11, 20, 9, 59, 52, 0, time.UTC),
		To:   time.Date(2026, 11, 20, 9, 59, 54, 0, time.UTC),
	}
	ob.Others = []Interval{sinceWin}
	bOB.By["ob-1"] = ob
	cardB := ComputeBC(DomainRemoteOB, obItems, obSeries, "", bOB, 10*time.Second, queryAt, queryAt).Items[0]
	if cardB.RX.BPS != nil || cardB.RX.Reason != "other_holder_since_sample" || cardB.InterfaceStatus != "unknown" {
		t.Fatalf("OB allowed rate or status after intervening holder: %+v", cardB)
	}
	bb.Others = []Interval{sinceWin}
	b.By[inv.Lines[0].ID] = bb
	wlB := ComputeWAN(inv.Lines, wanSeries, "", b, 10*time.Second, queryAt, queryAt).Lines[0]
	if wlB.In.BPS != nil || wlB.In.Reason != "other_holder_since_sample" {
		t.Fatalf("WAN allowed rate after intervening holder: %+v", wlB.In)
	}
}

// Close-out 1: normal ifIndex renumbering on a stable physical port stays bound,
// while physical port hardware replacement refuses silent inheritance until explicit
// business service binding migration.
func TestCloseout1PhysicalPortReplacementVsIfIndexChange(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	db := b0{t, s}
	from, now := end.Add(-15*time.Minute), end
	mid := end.Add(-5 * time.Minute)

	db.device("ws-a", "sw", "verified", "active")
	db.address("ws-a", "sw", "192.0.2.5", epoch0, time.Time{})

	// 1) Normal ifIndex change (12 -> 40) on ONE stable physical port.
	db.exec(`INSERT INTO ports (workspace_id,device_id,id,name_key,display_name,kind,state,created_at,updated_at)
		VALUES ('ws-a','sw','p-stable','gigabitethernet1/0/1','Gi1/0/1','physical','present',?,?)`, ts(epoch0), ts(epoch0))
	db.index("ws-a", "sw", "p-stable", 12, "b1", epoch0, mid)
	db.index("ws-a", "sw", "p-stable", 40, "b2", mid, time.Time{})
	db.name("ws-a", "p-stable", "Gi1/0/1", epoch0, time.Time{})

	attr := StoreAttributor{Store: s}
	bNormal, err := attr.Resolve(context.Background(), "ws-a", []Subject{
		{Key: "by-idx", Address: "192.0.2.5", IfIndex: 40},
		{Key: "by-name", Address: "192.0.2.5", PortNames: []string{"Gi1/0/1"}},
	}, nil, from, now)
	if err != nil {
		t.Fatal(err)
	}
	if bNormal.Get("by-idx").State != BindingBound || bNormal.Get("by-name").State != BindingBound {
		t.Fatalf("normal ifIndex change rejected: idx=%+v name=%+v", bNormal.Get("by-idx"), bNormal.Get("by-name"))
	}

	// 2) Hardware replacement on port Gi1/0/2: old port retired with #retired:, new port inserted,
	// active business service binding left on old port.
	db.exec(`INSERT INTO ports (workspace_id,device_id,id,name_key,display_name,kind,state,created_at,updated_at)
		VALUES ('ws-a','sw','p-old','gigabitethernet1/0/2#retired:p-old','Gi1/0/2','physical','absent',?,?)`, ts(epoch0), ts(mid))
	db.index("ws-a", "sw", "p-old", 20, "b1", epoch0, mid)
	db.name("ws-a", "p-old", "Gi1/0/2", epoch0, time.Time{})
	db.exec(`INSERT INTO ports (workspace_id,device_id,id,name_key,display_name,kind,state,created_at,updated_at)
		VALUES ('ws-a','sw','p-new','gigabitethernet1/0/2','Gi1/0/2','physical','present',?,?)`, ts(mid), ts(mid))
	db.index("ws-a", "sw", "p-new", 21, "b2", mid, time.Time{})
	db.name("ws-a", "p-new", "Gi1/0/2", mid, time.Time{})
	db.exec(`INSERT INTO business_services (workspace_id,id,name,kind,redundancy,created_at) VALUES ('ws-a','svc-1','uplink','production','none',?)`, ts(epoch0))
	db.exec(`INSERT INTO port_bindings (workspace_id,service_id,device_id,port_id,role,source,valid_from,valid_to) VALUES ('ws-a','svc-1','sw','p-old','primary','test',?,NULL)`, ts(epoch0))

	bRepl, err := attr.Resolve(context.Background(), "ws-a", []Subject{
		{Key: "repl-idx", Address: "192.0.2.5", IfIndex: 21},
		{Key: "repl-name", Address: "192.0.2.5", PortNames: []string{"Gi1/0/2"}},
	}, nil, from, now)
	if err != nil {
		t.Fatal(err)
	}
	if bRepl.Get("repl-idx").State != BindingPortReplaced || bRepl.Get("repl-name").State != BindingPortReplaced {
		t.Fatalf("physical port replacement silently inherited binding: idx=%s name=%s", bRepl.Get("repl-idx").State, bRepl.Get("repl-name").State)
	}

	// 3) After explicitly closing old binding and adding active binding to p-new, both bind to p-new cleanly.
	db.exec(`UPDATE port_bindings SET valid_to=? WHERE workspace_id='ws-a' AND port_id='p-old'`, ts(mid))
	db.exec(`INSERT INTO port_bindings (workspace_id,service_id,device_id,port_id,role,source,valid_from,valid_to) VALUES ('ws-a','svc-1','sw','p-new','primary','operator',?,NULL)`, ts(mid))

	bMigrated, err := attr.Resolve(context.Background(), "ws-a", []Subject{
		{Key: "repl-idx", Address: "192.0.2.5", IfIndex: 21},
		{Key: "repl-name", Address: "192.0.2.5", PortNames: []string{"Gi1/0/2"}},
	}, nil, from, now)
	if err != nil {
		t.Fatal(err)
	}
	if bMigrated.Get("repl-idx").State != BindingBound || bMigrated.Get("repl-name").State != BindingBound {
		t.Fatalf("explicitly migrated port should bind: idx=%s name=%s", bMigrated.Get("repl-idx").State, bMigrated.Get("repl-name").State)
	}
	if _, ok := bMigrated.Get("repl-name").SegmentAt(from); ok {
		t.Fatalf("retired old port samples should not be attributed to migrated binding")
	}
}

// Close-out 1: Tunnel/SVI align boot-epoch (sysUpTime) discontinuity detection and unverified reporting with WAN.
func TestCloseout1BCBootEpochAndContinuity(t *testing.T) {
	from := end.Add(-20 * time.Minute)
	reboot := end.Add(-5 * time.Minute)

	for _, tc := range []struct {
		domain string
		items  []bcItem
		iface  string
		idx    int
		target string
		ujob   string
		bind   Bindings
		ifv    time.Duration
	}{
		{DomainRemoteOB, obItems, "tunnel1", 12, "192.0.2.1", WANUptimeJob, obBind(), 10 * time.Second},
		{DomainBusinessVLAN, vItems, "Vl20", 120, "192.0.2.5", UptimeJob, vBind(), 30 * time.Second},
	} {
		// Counter jumps UP across reboot (no decrease, no disc change).
		step := tc.ifv
		inSamples := gen(from, end, step, func(at time.Time) (float64, bool) {
			v := 1e9 + at.Sub(t0).Seconds()*8*125000
			if !at.Before(reboot) {
				v += 3e10
			}
			return v, true
		})
		s := append(port(tc.domain, tc.target, tc.iface, itoa(tc.idx), 8, from, end), upSeries(tc.domain, tc.target, from, end))
		s[0].Samples = inSamples

		// Without sysUpTime: continuity MUST be unverified.
		noUpt := ComputeBC(tc.domain, tc.items, s, "", tc.bind, tc.ifv, end, end).Items[0]
		if noUpt.RX.Continuity != "unverified" {
			t.Fatalf("%s without sysUpTime reported continuity=%s", tc.domain, noUpt.RX.Continuity)
		}

		// With sysUpTime showing reboot: spike is broken and current continuity is confirmed.
		sWithUpt := append(append([]Series{}, s...), Series{
			Labels: map[string]string{"__name__": "sysUpTime", "job": tc.ujob, "target_ip": tc.target},
			Samples: []Sample{
				{At: from, V: from.Sub(t0.Add(-time.Hour)).Seconds() * 100},
				{At: end, V: end.Sub(reboot).Seconds() * 100},
			},
		})
		withUpt := ComputeBC(tc.domain, tc.items, sWithUpt, "", tc.bind, tc.ifv, end, end).Items[0]
		if withUpt.RX.Continuity != "confirmed" || withUpt.RX.Steps["reboot"] == 0 || !near(withUpt.RX.BPS, 8e6) {
			t.Fatalf("%s with sysUpTime: %+v", tc.domain, withUpt.RX)
		}
		for _, p := range withUpt.RX.Points {
			if p.BPS != nil && *p.BPS > 20e6 {
				t.Fatalf("%s fast reboot leaked spike at %s: %v", tc.domain, p.T, *p.BPS)
			}
		}
	}
}

// Close-out 2: first-seen AP candidates must be checked against DB holders, gateway collisions,
// cross-workspace claims, scope changes during queries, and later conflicts during non-due / mass-drop ticks.
func TestCloseout2NewAPCandidateAttributionAndConflicts(t *testing.T) {
	store := testutil.Store(t)
	testutil.Workspace(t, store, "ws-a")
	testutil.Workspace(t, store, "ws-b")
	db := b0{t, store}
	db.device("ws-b", "dev-b-ap-overlap", "verified", "active")
	db.address("ws-b", "dev-b-ap-overlap", "10.20.0.50", epoch0, time.Time{})
	// Auto-discovery on ws-a uses 192.0.2.1; discover ISP gateway = 10.20.0.51 (collides with AP candidate).
	db.device("ws-a", "fw-a", "verified", "active")
	db.address("ws-a", "fw-a", "192.0.2.1", epoch0, time.Time{})
	db.port("ws-a", "fw-a", "p1", "present")
	db.index("ws-a", "fw-a", "p1", 1, "b1", epoch0, time.Time{})

	dir, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	now := end
	var wsBSeries []Series
	for i := 0; i < 12; i++ {
		wsBSeries = append(wsBSeries,
			apInfo("aa:bb:cc:00:00:"+jsonHexByte(0x10+i), "10.20.0."+itoa(10+i), "ap"+itoa(i), now))
	}
	// Candidate APs:
	// - 10.20.0.50 held by ws-b device
	// - 10.20.0.51 is auto-discovered ISP gateway of ws-a
	// - 10.20.0.55 is clean
	series := append([]Series{
		ctrlUp(1, now),
		apInfo("aa:bb:cc:00:00:50", "10.20.0.50", "ap-held", now),
		apInfo("aa:bb:cc:00:00:51", "10.20.0.51", "ap-gw", now),
		apInfo("aa:bb:cc:00:00:55", "10.20.0.55", "ap-clean", now),
	}, icmp("infra-isp-ping", "10.20.0.51", now.Add(-time.Minute), now, time.Second, always(1), nil, 3)...)

	cfgA := Config{
		WorkspaceID: "ws-a",
		ISP:         ISPConfig{AutoDiscovery: true, DiscoveryTargets: []string{"192.0.2.1"}, WANKeywords: []string{"wan", "telecom"}, DiscoveryMaxAge: 30 * time.Minute},
		Wireless:    closeoutWL(true, true),
		ICMP:        ICMPConfig{Quality: v1Quality},
	}

	rt := NewRuntime(Options{
		Reader:     &fakeReader{series: series},
		Store:      InventoryStore{Store: store},
		Attributor: StoreAttributor{Store: store},
		TargetDir:  &dir,
		Now:        func() time.Time { return now },
	})
	rt.Apply(Plan{Workspaces: []Config{cfgA}})
	rep := wanReport("192.0.2.1", now.Add(-10*time.Second))
	rep.Evidence.Routes[0].NextHop = "10.20.0.51"
	if !rt.SubmitWAN("ws-a", rep) {
		t.Fatal("SubmitWAN rejected report")
	}
	if err := rt.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}

	v, _ := rt.Get("ws-a", true)
	if len(v.Snapshot.WAN.Lines) != 1 || v.Snapshot.WAN.Lines[0].Gateway != "10.20.0.51" {
		t.Fatalf("expected discovered WAN line with gateway 10.20.0.51: %+v", v.Snapshot.WAN.Lines)
	}
	targets := readFileSDTargets(t, dir.Path("ws-a"))
	if len(targets) != 1 || targets[0] != "10.20.0.55" {
		t.Fatalf("first-seen conflicting APs published: %v", targets)
	}
	if v.Snapshot.Wireless.Targets.Excluded["held_by_other_workspace"] != 1 || v.Snapshot.Wireless.Targets.Excluded["is_gateway_target"] != 1 {
		t.Fatalf("expected exclusion reasons missing: %+v", v.Snapshot.Wireless.Targets.Excluded)
	}

	// Next tick (+6s, BEFORE 30s wireless cadence elapses): insert 10.20.0.55 into ws-b in B0 SQLite!
	// Non-wireless cadence tick must STILL evict the newly conflicting published target immediately.
	db.device("ws-b", "dev-b-steal", "verified", "active")
	db.address("ws-b", "dev-b-steal", "10.20.0.55", epoch0, time.Time{})
	now = now.Add(6 * time.Second)
	if err := rt.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}
	if after := readFileSDTargets(t, dir.Path("ws-a")); len(after) != 0 {
		t.Fatalf("already-published AP kept after conflict appeared on non-due tick: %v", after)
	}

	// Scope change during Prometheus query: clean AP 10.20.0.54 gets held in ws-b DURING fetch.
	now = now.Add(time.Minute)
	series2 := []Series{ctrlUp(1, now), apInfo("aa:bb:cc:00:00:54", "10.20.0.54", "ap-race", now)}
	var once sync.Once
	hr := &hookReader{
		base: &fakeReader{series: series2},
		fn: func(promql string, at time.Time) {
			if strings.Contains(promql, "unpoller_device_info") {
				once.Do(func() {
					db.device("ws-b", "dev-b-race", "verified", "active")
					db.address("ws-b", "dev-b-race", "10.20.0.54", epoch0, time.Time{})
				})
			}
		},
	}
	rt2 := NewRuntime(Options{
		Reader:     hr,
		Store:      InventoryStore{Store: store},
		Attributor: StoreAttributor{Store: store},
		TargetDir:  &dir,
		Now:        func() time.Time { return now },
	})
	cfgA.ISP.AutoDiscovery = false
	rt2.Apply(Plan{Workspaces: []Config{cfgA}})
	if err := rt2.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir.Path("ws-a")); !os.IsNotExist(err) {
		got := readFileSDTargets(t, dir.Path("ws-a"))
		if len(got) != 0 {
			t.Fatalf("scope-changed AP published during query: %v", got)
		}
	}

	// Unqueried holders (`Holders == nil`) fails closed as holder_unverified, and mass-drop also evicts conflicting APs.
	setNoQuery := BuildAPTargets(APTargetSet{}, []Series{ctrlUp(1, now), apInfo("aa:bb:cc:00:00:59", "10.20.0.59", "x", now)}, "",
		closeoutWL(true, true), func(ip string) string { return "holder_unverified" }, now)
	if len(setNoQuery.Targets) != 0 || setNoQuery.Excluded["holder_unverified"] != 1 {
		t.Fatalf("unqueried address allowed: %+v", setNoQuery)
	}
	// Multi-site within one workspace (same MAC reported across two sites) is excluded.
	wlTwoSites := Wireless{Enabled: true, Controller: "unpoller:9130", Sites: []string{"s1", "s2"}, APRanges: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}}
	apS1 := apInfo("aa:bb:cc:00:00:70", "10.20.0.70", "ap70", now)
	apS1.Labels["site_name"] = "s1"
	apS2 := apInfo("aa:bb:cc:00:00:70", "10.20.0.70", "ap70", now)
	apS2.Labels["site_name"] = "s2"
	setMulti := BuildAPTargets(APTargetSet{}, []Series{ctrlUp(1, now), apS1, apS2}, "", wlTwoSites, nil, now)
	if len(setMulti.Targets) != 0 || setMulti.Excluded["ap_in_several_sites"] != 1 {
		t.Fatalf("same MAC across two sites allowed: %+v", setMulti)
	}
	// Held mass drop still strips an AP that became conflicting.
	bigPrev := build(APTargetSet{}, aps(12, now), "", now)
	dropSeries := aps(2, now.Add(time.Minute))
	heldDrop := BuildAPTargets(bigPrev, dropSeries, "", testWL, func(ip string) string {
		if ip == "10.20.0.10" {
			return "held_by_other_workspace"
		}
		return ""
	}, now.Add(time.Minute))
	if heldDrop.State != "held_mass_drop" || len(heldDrop.Targets) != 11 || heldDrop.Excluded["held_by_other_workspace"] == 0 {
		t.Fatalf("held_mass_drop did not evict conflicting AP: %+v", heldDrop)
	}
	for _, tgt := range heldDrop.Targets {
		if tgt.IP == "10.20.0.10" {
			t.Fatalf("conflicting AP 10.20.0.10 remained in held_mass_drop: %+v", heldDrop.Targets)
		}
	}

	// Two workspaces with DIFFERENT sites discovering the same AP IP (10.20.0.88).
	_ = wsBSeries
	dir2, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sTwoSites := []Series{
		ctrlUp(1, now),
		{Labels: map[string]string{"__name__": "unpoller_device_info", "job": WirelessJob, "instance": "unpoller:9130", "type": "uap", "mac": "aa:bb:cc:00:00:81", "ip": "10.20.0.88", "name": "apA", "site_name": "site-a"}, Samples: []Sample{{At: now, V: 1}}},
		{Labels: map[string]string{"__name__": "unpoller_device_info", "job": WirelessJob, "instance": "unpoller:9130", "type": "uap", "mac": "aa:bb:cc:00:00:82", "ip": "10.20.0.88", "name": "apC", "site_name": "site-c"}, Samples: []Sample{{At: now, V: 1}}},
	}
	rt3 := NewRuntime(Options{
		Reader:     &fakeReader{series: sTwoSites},
		Store:      &memStore{inv: map[string]Inventory{}},
		Attributor: &autoAttributor{},
		TargetDir:  &dir2,
		Now:        func() time.Time { return now },
	})
	wA := closeoutWL(true, true)
	wA.Sites = []string{"site-a"}
	wC := closeoutWL(true, true)
	wC.Sites = []string{"site-c"}
	rt3.Apply(Plan{Workspaces: []Config{{WorkspaceID: "ws-a", Wireless: wA}, {WorkspaceID: "ws-c", Wireless: wC}}})
	_ = rt3.Refresh(context.Background(), "ws-a")
	_ = rt3.Refresh(context.Background(), "ws-c")
	_ = rt3.Refresh(context.Background(), "ws-a")
	for _, ws := range []string{"ws-a", "ws-c"} {
		if dir2.Exists(ws) {
			if got := readFileSDTargets(t, dir2.Path(ws)); len(got) != 0 {
				t.Fatalf("%s retained conflicting cross-site AP IP: %v", ws, got)
			}
		}
	}
}

// Close-out 2: label_contract_verified gate, wireless scope_conflict, workspace removal, and restart recovery.
func TestCloseout2WirelessLifecycleAndLabelGate(t *testing.T) {
	dir, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := end
	series := []Series{ctrlUp(1, now), apInfo("aa:bb:cc:00:00:10", "10.20.0.10", "ap1", now)}
	rt := NewRuntime(Options{
		Reader:     &fakeReader{series: series},
		Store:      &memStore{inv: map[string]Inventory{}},
		Attributor: &autoAttributor{},
		TargetDir:  &dir,
		Now:        func() time.Time { return now },
	})

	// Pre-seed a stale file on disk to test revocation when label_contract_verified is false.
	if _, err := dir.Publish("ws-a", APTargetSet{Targets: []APTarget{{MAC: "aa:bb:cc:00:00:99", IP: "10.20.0.99"}}}); err != nil {
		t.Fatal(err)
	}
	rt.Apply(Plan{Workspaces: []Config{{WorkspaceID: "ws-a", Wireless: closeoutWL(true, false)}}})
	if err := rt.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}
	v, ok := rt.Get("ws-a", true)
	if !ok {
		t.Fatal("missing view")
	}
	if v.Snapshot.Wireless.Targets.State != "unverified_candidate" || v.Snapshot.Wireless.Targets.SourceError != "label_contract_unverified" {
		t.Fatalf("expected unverified_candidate: %+v", v.Snapshot.Wireless)
	}
	var wd DomainHealth
	for _, d := range v.Snapshot.Summary.Domains {
		if d.Domain == "wireless" {
			wd = d
		}
	}
	if wd.Confidence != ConfidencePartial || !inStrings(wd.Unverified, "unpoller_label_contract") {
		t.Fatalf("expected unpoller_label_contract in unverified with partial confidence: %+v", wd)
	}
	if got := readFileSDTargets(t, dir.Path("ws-a")); len(got) != 0 {
		t.Fatalf("unverified label contract failed to revoke old target file: %v", got)
	}

	// Enable label_contract_verified -> file published.
	rt.Apply(Plan{Workspaces: []Config{{WorkspaceID: "ws-a", Wireless: closeoutWL(true, true)}}})
	if err := rt.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}
	if got := readFileSDTargets(t, dir.Path("ws-a")); len(got) != 1 || got[0] != "10.20.0.10" {
		t.Fatalf("verified publication failed: %v", got)
	}

	// Wireless scope_conflict when ws-b claims same controller+site: Apply immediately revokes ws-a file and drops old snapshot.
	rt.Apply(Plan{Workspaces: []Config{
		{WorkspaceID: "ws-a", Wireless: closeoutWL(true, true)},
		{WorkspaceID: "ws-b", Wireless: closeoutWL(true, true)},
	}})
	if _, ok := rt.Get("ws-a", true); ok {
		t.Fatal("old snapshot served after wireless conflict Apply")
	}
	if got := readFileSDTargets(t, dir.Path("ws-a")); len(got) != 0 {
		t.Fatalf("wireless scope_conflict did not revoke target file: %v", got)
	}
	if err := rt.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}
	va, _ := rt.Get("ws-a", true)
	if va.Snapshot.Wireless.State != "scope_conflict" || va.Snapshot.Wireless.Controller.APsReported != 0 {
		t.Fatalf("wireless scope_conflict snapshot: %+v", va.Snapshot.Wireless)
	}

	// Resolve conflict -> republishes, then Remove Workspace -> empties file.
	rt.Apply(Plan{Workspaces: []Config{{WorkspaceID: "ws-a", Wireless: closeoutWL(true, true)}}})
	now = now.Add(time.Minute)
	if err := rt.Refresh(context.Background(), "ws-a"); err != nil {
		t.Fatal(err)
	}
	if got := readFileSDTargets(t, dir.Path("ws-a")); len(got) != 1 {
		t.Fatalf("expected recovery after conflict resolved: %v", got)
	}
	rt.Apply(Plan{})
	if got := readFileSDTargets(t, dir.Path("ws-a")); len(got) != 0 {
		t.Fatalf("workspace removal did not revoke file: %v", got)
	}

	// Restart recovery with expired file (> 1h mtime) and failing controller -> file emptied on first refresh.
	if _, err := dir.Publish("ws-rec", APTargetSet{Targets: []APTarget{{MAC: "aa:bb:cc:00:00:22", IP: "10.20.0.22"}}}); err != nil {
		t.Fatal(err)
	}
	oldMod := now.Add(-2 * time.Hour)
	if err := os.Chtimes(dir.Path("ws-rec"), oldMod, oldMod); err != nil {
		t.Fatal(err)
	}
	rtRec := NewRuntime(Options{
		Reader:     &fakeReader{fail: map[string]error{WirelessJob: &prom.QueryError{Kind: "timeout"}}},
		Store:      &memStore{inv: map[string]Inventory{}},
		Attributor: &autoAttributor{},
		TargetDir:  &dir,
		Now:        func() time.Time { return now },
	})
	rtRec.Apply(Plan{Workspaces: []Config{{WorkspaceID: "ws-rec", Wireless: closeoutWL(true, true)}}})
	if err := rtRec.Refresh(context.Background(), "ws-rec"); err != nil {
		t.Fatal(err)
	}
	if got := readFileSDTargets(t, dir.Path("ws-rec")); len(got) != 0 {
		t.Fatalf("expired file after restart not emptied: %v", got)
	}
}

// Close-out 3: deterministic commit fence linearization across Save, AP Publish, and Snapshot Store.
func TestCloseout3CommitFenceLinearization(t *testing.T) {
	baseCfg := runtimeConfig()
	baseCfg.Wireless = closeoutWL(true, true)
	changedCfg := runtimeConfig()
	changedCfg.Gateways = changedCfg.Gateways[:1]
	changedCfg.Wireless = closeoutWL(false, false)

	// Subtest 1: synchronous Apply during before_save, before_ap_publish, before_snapshot_store stops every side effect.
	for _, stage := range []string{"before_save", "before_ap_publish", "before_snapshot_store"} {
		t.Run(stage, func(t *testing.T) {
			dir, err := OpenTargetDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			st := &memStore{inv: map[string]Inventory{}}
			s := append(fixtureSeries(), ctrlUp(1, end), apInfo("aa:bb:cc:00:00:10", "10.20.0.10", "ap1", end))
			var rt *Runtime
			rt = NewRuntime(Options{
				Reader:     &fakeReader{series: s},
				Store:      st,
				Attributor: &autoAttributor{ifIndex: map[string]int{"ob-1": 12}},
				TargetDir:  &dir,
				Now:        func() time.Time { return end },
			})
			rt.Apply(Plan{Workspaces: []Config{baseCfg}})
			if stage != "before_save" {
				rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
			} else {
				rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
			}
			fired := false
			rt.commitHook = func(got string) {
				if got == stage && !fired {
					fired = true
					rt.Apply(Plan{Workspaces: []Config{changedCfg}})
				}
			}
			if err := rt.Refresh(context.Background(), "ws"); err != nil {
				t.Fatal(err)
			}
			if !fired {
				t.Fatalf("hook %s did not fire", stage)
			}
			if stage == "before_save" && st.saves != 0 {
				t.Fatalf("old generation wrote Store.Save after Apply: saves=%d", st.saves)
			}
			if stage == "before_ap_publish" && dir.Exists("ws") {
				if got := readFileSDTargets(t, dir.Path("ws")); len(got) != 0 {
					t.Fatalf("old generation published AP targets after Apply: %v", got)
				}
			}
			if _, ok := rt.Get("ws", true); ok {
				t.Fatal("Get returned old generation snapshot after Apply")
			}
		})
	}

	// Subtest 2: concurrent Apply racing with in_save_commit, in_ap_publish, in_snapshot_store is strictly linearised.
	for _, stage := range []string{"in_save_commit", "in_ap_publish", "in_snapshot_store"} {
		t.Run(stage, func(t *testing.T) {
			dir, err := OpenTargetDir(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			st := &memStore{inv: map[string]Inventory{}}
			s := append(fixtureSeries(), ctrlUp(1, end), apInfo("aa:bb:cc:00:00:10", "10.20.0.10", "ap1", end))
			var rt *Runtime
			rt = NewRuntime(Options{
				Reader:     &fakeReader{series: s},
				Store:      st,
				Attributor: &autoAttributor{ifIndex: map[string]int{"ob-1": 12}},
				TargetDir:  &dir,
				Now:        func() time.Time { return end },
			})
			rt.Apply(Plan{Workspaces: []Config{baseCfg}})
			rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))

			entered := make(chan struct{})
			applyDone := make(chan struct{})
			var once sync.Once
			rt.commitHook = func(got string) {
				if got == stage {
					once.Do(func() {
						close(entered)
						go func() {
							rt.Apply(Plan{Workspaces: []Config{changedCfg}})
							close(applyDone)
						}()
						// Hold commit lock briefly to verify Apply waits rather than racing past the commit fence.
						select {
						case <-applyDone:
							t.Error("Apply bypassed commit lock while commit was in flight")
						case <-time.After(25 * time.Millisecond):
						}
					})
				}
			}
			if err := rt.Refresh(context.Background(), "ws"); err != nil {
				t.Fatal(err)
			}
			<-entered
			<-applyDone
			if _, ok := rt.Get("ws", true); ok {
				t.Fatal("Get returned old generation snapshot after linearised Apply")
			}
			if dir.Exists("ws") {
				if got := readFileSDTargets(t, dir.Path("ws")); len(got) != 0 {
					t.Fatalf("AP targets survived disabling Apply: %v", got)
				}
			}
		})
	}
}

// Close-out 3: Get immediately stops serving old generation after Apply with zero I/O.
func TestCloseout3GetRejectsStaleGenAndZeroIO(t *testing.T) {
	rd := &fakeReader{series: fixtureSeries()}
	st := &memStore{inv: map[string]Inventory{}}
	rt := NewRuntime(Options{Reader: rd, Store: st, Attributor: &autoAttributor{ifIndex: map[string]int{"ob-1": 12}}, Now: func() time.Time { return end }})
	cfg1 := runtimeConfig()
	rt.Apply(Plan{Workspaces: []Config{cfg1}})
	rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
	if err := rt.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	v1, ok := rt.Get("ws", true)
	if !ok || v1.Snapshot.ConfigGeneration != 1 || v1.Status.ConfigGeneration != 1 {
		t.Fatalf("unexpected initial view: %v %+v", ok, v1.Status)
	}
	calls, saves := rd.calls.Load(), st.saves

	cfg2 := runtimeConfig()
	cfg2.Gateways = cfg2.Gateways[:1]
	rt.Apply(Plan{Workspaces: []Config{cfg2}})
	if _, ok := rt.Get("ws", true); ok {
		t.Fatal("Get served gen-1 snapshot after Apply of gen-2")
	}
	if rd.calls.Load() != calls || st.saves != saves {
		t.Fatal("Get or Apply caused unexpected Prometheus or Store I/O")
	}
}

// Close-out 3: post-query re-validation catches B0 workspace deactivation and gateway scope change.
func TestCloseout3PostQueryScopeAndWorkspaceActive(t *testing.T) {
	store := testutil.Store(t)
	testutil.Workspace(t, store, "ws")
	testutil.Workspace(t, store, "ws-other")
	db := b0{t, store}
	db.device("ws", "fw", "verified", "active")
	db.address("ws", "fw", "192.0.2.1", epoch0, time.Time{})
	db.port("ws", "fw", "p1", "present")
	db.index("ws", "fw", "p1", 1, "b1", epoch0, time.Time{})

	dir, err := OpenTargetDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := append(fixtureSeries(), ctrlUp(1, end), apInfo("aa:bb:cc:00:00:60", "10.20.0.60", "ap60", end))
	var deactivateOnce sync.Once
	hr := &hookReader{
		base: &fakeReader{series: s},
		fn: func(promql string, at time.Time) {
			if strings.Contains(promql, "unpoller_device_info") {
				deactivateOnce.Do(func() {
					db.exec(`UPDATE workspaces SET status='inactive' WHERE id='ws'`)
				})
			}
		},
	}
	cfg := runtimeConfig()
	cfg.Resources = []Resource{{ID: "res:192.0.2.1", ResourceFile: ResourceFile{Name: "fw", Vendor: "cisco", Address: "192.0.2.1"}}}
	cfg.Wireless = closeoutWL(true, true)

	rt := NewRuntime(Options{
		Reader:     hr,
		Store:      InventoryStore{Store: store},
		Attributor: StoreAttributor{Store: store},
		TargetDir:  &dir,
		Now:        func() time.Time { return end },
	})
	rt.Apply(Plan{Workspaces: []Config{cfg}})
	rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
	if err := rt.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	v, ok := rt.Get("ws", true)
	if !ok {
		t.Fatal("missing snapshot")
	}
	if v.AllGood || v.State == Healthy || v.Snapshot.WAN.Lines[0].Quality != "workspace_inactive" ||
		v.Snapshot.HA.Units[0].HAQuality != "workspace_inactive" || v.Snapshot.Resources[0].Binding != BindingInactive ||
		v.Snapshot.Gateways[0].Scope != "workspace_inactive" || v.Snapshot.Wireless.Targets.State != "workspace_inactive" {
		t.Fatalf("workspace inactive after fetch not enforced: wan=%+v ha=%+v res=%+v gw=%+v wl=%+v",
			v.Snapshot.WAN.Lines[0], v.Snapshot.HA.Units[0], v.Snapshot.Resources[0], v.Snapshot.Gateways[0], v.Snapshot.Wireless.Targets)
	}
	if dir.Exists("ws") {
		if got := readFileSDTargets(t, dir.Path("ws")); len(got) != 0 {
			t.Fatalf("inactive workspace published AP targets: %v", got)
		}
	}
}

// Close-out 3: valid_until uses earliest expiration (query+cadence, sample+MaxAge, binding valid_to, discovery max age)
// and never renews old samples when building a new snapshot.
func TestCloseout3ValidUntilEarliestAndNoRenewal(t *testing.T) {
	now := end
	oldSample := now.Add(-7 * time.Second) // FreshAge = 10s -> expires at now + 3s, well before 3*Cadence(5s)=15s

	s := without(fixtureSeries(), func(x Series) bool {
		return x.Labels["job"] == "infra-core-ping" || x.Labels["job"] == "infra-fw-ping"
	})
	s = append(s, icmp("infra-core-ping", "192.0.2.50", oldSample.Add(-2*time.Minute), oldSample, 2*time.Second, always(1), nil, 3)...)
	s = append(s, icmp("infra-fw-ping", "192.0.2.1", oldSample.Add(-2*time.Minute), oldSample, 2*time.Second, always(1), nil, 3)...)

	cfg := runtimeConfig()
	at := &autoAttributor{ifIndex: map[string]int{"ob-1": 12}}
	clock := now
	rt := NewRuntime(Options{Reader: &fakeReader{series: s}, Store: &memStore{inv: map[string]Inventory{}}, Attributor: at, Now: func() time.Time { return clock }})
	rt.Apply(Plan{Workspaces: []Config{cfg}})
	rt.SubmitWAN("ws", wanReport("192.0.2.1", now.Add(-time.Minute)))
	if err := rt.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	v1, _ := rt.Get("ws", true)
	wantExp := stamp(now.Add(3 * time.Second))
	domByName := map[string]DomainHealth{}
	for _, d := range v1.Snapshot.Summary.Domains {
		domByName[d.Domain] = d
	}
	if domByName["gateway"].ValidUntil != wantExp || domByName["ha"].ValidUntil != wantExp {
		t.Fatalf("expected valid_until=%s (old sample + FreshAge), got gw=%s ha=%s", wantExp, domByName["gateway"].ValidUntil, domByName["ha"].ValidUntil)
	}

	// Read at +4s: must already be stale despite query time + 3*Cadence being +15s!
	clock = now.Add(4 * time.Second)
	vLate, _ := rt.Get("ws", true)
	if vLate.Freshness != "stale" || vLate.AllGood || !inStrings(vLate.ExpiredDomains, "gateway") || !inStrings(vLate.ExpiredDomains, "ha") {
		t.Fatalf("expected sample expiration at +4s: %s %v %v", vLate.Freshness, vLate.AllGood, vLate.ExpiredDomains)
	}

	// Re-building a snapshot at +2s with the SAME old sample does NOT renew valid_until past now+3s!
	b2 := bindings().with("wan:192.0.2.1#1", Seg{From: epoch0, To: now.Add(6 * time.Second), DeviceID: "dev:192.0.2.1", PortID: "port:wan", IfIndex: 1, Epoch: "b1"})
	inv := discover(Inventory{}, "192.0.2.1", now.Add(-29*time.Minute-55*time.Second), true, nil, "", dline("192.0.2.1", 1, "电信", "100.64.1.2", "100.64.1.1"))
	inv = Reconcile(cfg, inv, now)
	buildAt := now.Add(2 * time.Second)
	snap2 := Build(BuildInput{
		Config:    cfg,
		Inventory: inv,
		Fetched: Fetched{
			At:       buildAt,
			DomainAt: map[string]time.Time{"wan": buildAt, "gateway": buildAt, "ha": buildAt},
			Series: map[string][]Series{
				"wan": append(
					[]Series{
						counterSeries("ifHCInOctets", "192.0.2.1", 1, mbpsCounter(50, now.Add(-10*time.Minute), buildAt)),
						counterSeries("ifHCOutOctets", "192.0.2.1", 1, mbpsCounter(10, now.Add(-10*time.Minute), buildAt)),
					},
					evidenceSeries("192.0.2.1", 1, now.Add(-10*time.Minute), buildAt, now.Add(-time.Hour))...,
				),
				"gateway": append(
					icmp("infra-core-ping", "192.0.2.50", oldSample.Add(-2*time.Minute), oldSample, 2*time.Second, always(1), nil, 3),
					icmp("infra-fw-ping", "192.0.2.1", oldSample.Add(-2*time.Minute), oldSample, 2*time.Second, always(1), nil, 3)...,
				),
				"ha": {haSeries("192.0.2.11", 4, buildAt), haSeries("192.0.2.12", 3, buildAt)},
			},
			Errors: map[string]string{},
			ByJob:  map[string]string{},
		},
		Bindings:   b2,
		Generation: 1,
	}, buildAt)
	d2 := map[string]DomainHealth{}
	for _, d := range snap2.Summary.Domains {
		d2[d.Domain] = d
	}
	if d2["gateway"].ValidUntil != wantExp || d2["ha"].ValidUntil != wantExp {
		t.Fatalf("new snapshot renewed old sample valid_until: gw=%s ha=%s want=%s", d2["gateway"].ValidUntil, d2["ha"].ValidUntil, wantExp)
	}
	if wanVU := parseStamp(d2["wan"].ValidUntil); !wanVU.Equal(now.Add(5 * time.Second)) {
		t.Fatalf("wan valid_until did not clamp to earliest DiscoveryMaxAge (+5s): %s vs %s", wanVU, now.Add(5*time.Second))
	}
}

// Close-out 3: process-wide MaxGlobalRetainedSamples prevents N*MaxRetainedSamples unbounded growth
// and releases retained budget when Workspaces are removed.
func TestCloseout3GlobalRetainedSampleBudget(t *testing.T) {
	from := end.Add(-5 * time.Minute)
	var series []Series
	for _, ip := range []string{"192.0.2.51", "192.0.2.52", "192.0.2.53"} {
		// In the 60 s GatewayWindow, each gateway retains 30 scrapes x 3 metrics = 90 samples (< per-WS limit 150).
		series = append(series, icmp("infra-core-ping", ip, from, end, 2*time.Second, always(1), nil, 3)...)
	}
	rt := NewRuntime(Options{
		Reader:                   &fakeReader{series: series},
		Store:                    &memStore{inv: map[string]Inventory{}},
		Attributor:               &autoAttributor{},
		MaxRetainedSamples:       150,
		MaxGlobalRetainedSamples: 200,
		Now:                      func() time.Time { return end },
	})
	mk := func(ws, ip string) Config {
		return Config{
			WorkspaceID: ws,
			Gateways:    []Gateway{{ID: "gw:" + ip, Job: "infra-core-ping", Key: true, GatewayFile: GatewayFile{Name: ws, Kind: "core", Address: ip}}},
			ICMP:        ICMPConfig{Quality: v1Quality},
		}
	}
	c1, c2, c3 := mk("ws-1", "192.0.2.51"), mk("ws-2", "192.0.2.52"), mk("ws-3", "192.0.2.53")
	rt.Apply(Plan{Workspaces: []Config{c1, c2, c3}})
	if err := rt.Refresh(context.Background(), "ws-1"); err != nil {
		t.Fatal(err)
	}
	if err := rt.Refresh(context.Background(), "ws-2"); err != nil {
		t.Fatal(err)
	}
	if err := rt.Refresh(context.Background(), "ws-3"); err != nil {
		t.Fatal(err)
	}
	if got := rt.RetainedSamples(); got > 200 {
		t.Fatalf("global retained samples %d exceeded limit 200", got)
	}
	v3, _ := rt.Get("ws-3", true)
	if v3.Snapshot.Sources["gateway"].Error != "budget_exceeded" {
		t.Fatalf("ws-3 did not fail closed with budget_exceeded: %+v", v3.Snapshot.Sources["gateway"])
	}

	// Removing ws-2 frees its budget so ws-3 can now succeed.
	rt.Apply(Plan{Workspaces: []Config{c1, c3}})
	if got := rt.RetainedSamples(); got > 150 {
		t.Fatalf("removing ws-2 did not release global budget: %d", got)
	}
	if err := rt.Refresh(context.Background(), "ws-3"); err != nil {
		t.Fatal(err)
	}
	v3, _ = rt.Get("ws-3", true)
	if v3.Snapshot.Sources["gateway"].Error != "" {
		t.Fatalf("ws-3 failed after freeing budget: %+v", v3.Snapshot.Sources["gateway"])
	}
	rt.Apply(Plan{})
	if got := rt.RetainedSamples(); got != 0 {
		t.Fatalf("removing all workspaces left retained=%d", got)
	}
}

func jsonHexByte(v int) string {
	const hex = "0123456789abcdef"
	return string([]byte{hex[(v>>4)&0xf], hex[v&0xf]})
}
