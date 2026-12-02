package snmp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
)

const testCommunity = "b1-test-community-not-real"

func fixture(t testing.TB, name string) map[string]snmptest.Value {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "..", "fixtures", "v2", "b1-snmp", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	table, err := snmptest.ParseSnmprec(f)
	if err != nil {
		t.Fatal(err)
	}
	return table
}

func agent(t testing.TB, table map[string]snmptest.Value) *snmptest.Agent {
	t.Helper()
	a, err := snmptest.Listen("127.0.0.1:0", testCommunity, table)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func dial(t testing.TB, a *snmptest.Agent, lim Limits) *Session {
	t.Helper()
	ap := netip.MustParseAddrPort(a.Addr().String())
	s, err := Dial(context.Background(), ap, Credentials{Version: "2c", Community: testCommunity}, lim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func fastLimits() Limits {
	l := DefaultLimits()
	l.RequestTimeout = 300 * time.Millisecond
	return l
}

func allCaps() map[string]bool {
	c, _ := ParseCapabilities([]string{CapIfMIB, CapLAG, CapEntity, CapStackWise, CapLLDP, CapCDP, CapFDB})
	return c
}

var meta = TargetMeta{Address: "192.0.2.10", Kind: "switch", Role: "core"}

func collect(t testing.TB, s *Session, caps map[string]bool) Report {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return Collector{MaxFDBRows: 1000, MaxNeighbors: 100}.Collect(ctx, s, caps)
}

func TestStackFixtureEndToEnd(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-cisco-stack.snmprec"))
	r := collect(t, dial(t, a, fastLimits()), allCaps())
	if !r.SystemOK || r.System.SysObjectID != "1.3.6.1.4.1.9.1.65535" || r.System.UptimeTicks != 8640000 || r.System.IfNumber != 7 {
		t.Fatalf("system: %+v ok=%v", r.System, r.SystemOK)
	}
	for _, c := range []string{CapIfMIB, CapLAG, CapEntity, CapStackWise, CapLLDP, CapCDP} {
		if r.Sections[c].Status != SectionComplete {
			t.Fatalf("section %s: %+v", c, r.Sections[c])
		}
	}
	// One FDB entry points at an unmapped bridge port: a parse error,
	// never a guessed ifIndex; the self (status 4) entry is ignored.
	if fs := r.Sections[CapFDB]; fs.Status != SectionParseError || fs.ParseErrors != 1 || len(r.FDB) != 3 {
		t.Fatalf("fdb: %+v %+v", fs, r.FDB)
	}
	parents := map[string]int{}
	for _, itf := range r.Interfaces {
		parents[itf.Name] = itf.LagParent
	}
	if parents["Gi1/0/2"] != 5001 || parents["Gi2/0/1"] != 5001 || parents["Gi1/0/1"] != 0 {
		t.Fatalf("LAG parents: %v", parents)
	}
	if r.LocalChassis.Subtype != 4 || r.LocalChassis.ID != "00:00:5e:00:53:01" {
		t.Fatalf("local chassis: %+v", r.LocalChassis)
	}
	epochs := NewEpochTracker(16)
	conv := Convert("ws1", "snmp-b1", meta, r, epochs)
	// FDB parse error makes the run partial, so interfaces are not claimed
	// complete by intake; the conversion itself would claim them.
	if !conv.OK || conv.Quality != intake.QualityPartial || !conv.Envelope.Observation.CompleteInterfaces {
		t.Fatalf("conversion: ok=%v quality=%s complete=%v", conv.OK, conv.Quality, conv.Envelope.Observation.CompleteInterfaces)
	}
	obs := conv.Envelope.Observation
	if err := obs.Validate(); err != nil {
		t.Fatal(err)
	}
	if obs.Vendor != "cisco" || obs.Serial != "" || !obs.ChassisVerified || obs.ChassisIDSubtype != identity.ChassisSubtypeMAC {
		t.Fatalf("identity fields: %+v", obs)
	}
	if len(obs.Components) != 2 || obs.Components[0].Serial != "SYN0000A001" || obs.Components[0].Role != identity.RoleActive ||
		obs.Components[1].Role != identity.RoleStandby || obs.CompleteComponents {
		t.Fatalf("components: %+v complete=%v", obs.Components, obs.CompleteComponents)
	}
	lag := map[string]string{}
	for _, itf := range obs.Interfaces {
		lag[itf.Name] = itf.LagParent
	}
	if lag["Gi1/0/2"] != "Po1" || lag["Gi2/0/1"] != "Po1" {
		t.Fatalf("observation LAG: %v", lag)
	}
	nbs := Neighbors(r)
	states := map[string]string{}
	for _, n := range nbs {
		states[n.Source+"/"+n.LocalPort] = n.State
	}
	want := map[string]string{"lldp/Gi1/0/1": NeighborResolvable, "cdp/Gi1/0/1": NeighborRemoteUnverified, "cdp/Gi2/0/2": NeighborRemoteUnverified}
	for k, v := range want {
		if states[k] != v {
			t.Fatalf("neighbours: %v", nbs)
		}
	}
	if u := r.Usage; u.Requests == 0 || u.BytesReceived == 0 || u.Requests != a.Requests() {
		t.Fatalf("usage %+v agent saw %d", u, a.Requests())
	}
}

func TestAccessSwitchResolvesBridgePortLLDPByName(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-cisco-access.snmprec"))
	r := collect(t, dial(t, a, fastLimits()), allCaps())
	conv := Convert("ws1", "snmp-b1", meta, r, NewEpochTracker(4))
	if conv.Quality != intake.QualityComplete || conv.Envelope.Observation.Serial != "SYN0000B001" || len(conv.Envelope.Observation.Components) != 0 {
		t.Fatalf("access: q=%s serial=%q comps=%v sections=%v", conv.Quality, conv.Envelope.Observation.Serial, conv.Envelope.Observation.Components, r.Sections)
	}
	if r.Sections[CapStackWise].Status != SectionUnsupported || r.Sections[CapCDP].Status != SectionUnsupported {
		t.Fatalf("unsupported sections: %v", r.Sections)
	}
	nbs := Neighbors(r)
	if len(nbs) != 1 || nbs[0].LocalIfIndex != 10124 || nbs[0].State != NeighborResolvable || nbs[0].RemoteChassisMAC != "00:00:5e:00:53:01" {
		t.Fatalf("neighbour: %+v", nbs)
	}
	if len(r.FDB) != 20 {
		t.Fatalf("fdb %d", len(r.FDB))
	}
}

func TestEmptyTableIsNotUnsupported(t *testing.T) {
	table := fixture(t, "synthetic-cisco-access.snmprec")
	for k := range table {
		if strings.HasPrefix(k, "1.0.8802.1.1.2.1.4.") || strings.HasPrefix(k, "1.0.8802.1.1.2.1.3.7.") {
			delete(table, k)
		}
	}
	r := collect(t, dial(t, agent(t, table), fastLimits()), allCaps())
	if r.Sections[CapLLDP].Status != SectionEmpty {
		t.Fatalf("LLDP supported but no neighbours must be empty: %+v", r.Sections[CapLLDP])
	}
	if q := r.Quality(); q != intake.QualityComplete {
		t.Fatalf("quality %s", q)
	}
}

func TestSilentAgentProducesNoObservation(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-hillstone.snmprec"))
	a.SetMode(snmptest.Silent)
	r := collect(t, dial(t, a, fastLimits()), allCaps())
	conv := Convert("ws1", "snmp-b1", meta, r, NewEpochTracker(4))
	if r.SystemOK || conv.OK || r.Error != ErrTimeout || r.Sections[CapSystem].Status != SectionTimeout {
		t.Fatalf("silent agent: %+v %+v", r, conv)
	}
	if len(r.Sections) != 1 {
		t.Fatalf("nothing after a failed identity GET: %v", r.Sections)
	}
}

func TestWrongCommunityIsTimeoutAndNeverLeaksCommunity(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-hillstone.snmprec"))
	secret := "wrong-secret-community-42"
	s, err := Dial(context.Background(), netip.MustParseAddrPort(a.Addr().String()), Credentials{Version: "2c", Community: secret}, fastLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Get(context.Background(), []OID{oidSysUpTime})
	if Category(err) != ErrTimeout {
		t.Fatalf("category %q", Category(err))
	}
	cred := Credentials{Version: "2c", Community: secret}
	raw, _ := json.Marshal(cred)
	for _, text := range []string{err.Error(), fmt.Sprint(cred), fmt.Sprintf("%v %+v %#v %s", cred, cred, cred, cred), string(raw)} {
		if strings.Contains(text, secret) {
			t.Fatalf("community leaked: %s", text)
		}
	}
}

func TestCredentialsAndLimitsAreValidated(t *testing.T) {
	for _, c := range []Credentials{{Version: "3", Community: "x"}, {Version: "1", Community: "x"}, {Version: "2c"}} {
		if c.Validate() == nil {
			t.Fatalf("accepted %v", c)
		}
	}
	bad := DefaultLimits()
	bad.MaxRowsPerWalk = 0
	if _, err := Dial(context.Background(), netip.MustParseAddrPort("127.0.0.1:161"), Credentials{Version: "2c", Community: "c"}, bad); err == nil {
		t.Fatal("unbounded limits accepted")
	}
}

func TestMisbehavingAgentsFailClosed(t *testing.T) {
	cases := []struct {
		mode snmptest.Mode
		want string
	}{
		{snmptest.Loop, ErrProtocol},
		{snmptest.Decrease, ErrProtocol},
		{snmptest.GenErr, ErrProtocol},
	}
	for _, tc := range cases {
		a := agent(t, fixture(t, "synthetic-cisco-access.snmprec"))
		s := dial(t, a, fastLimits())
		if tc.mode != snmptest.GenErr {
			a.SetMode(tc.mode)
			res := s.Walk(context.Background(), oidIfName, 0)
			if res.Status != WalkFailed || res.Err.Category != tc.want {
				t.Fatalf("mode %d: %+v", tc.mode, res)
			}
			if a.Requests() > 3 {
				t.Fatalf("mode %d: a looping agent must stop the walk at once, %d requests", tc.mode, a.Requests())
			}
			continue
		}
		a.SetMode(tc.mode)
		r := collect(t, s, allCaps())
		if r.SystemOK || r.Error != ErrProtocol {
			t.Fatalf("genErr: %+v", r)
		}
	}
}

func TestOversizeResponsesHitTheByteBudget(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-cisco-access.snmprec"))
	lim := fastLimits()
	lim.MaxResponseBytes = 100 << 10
	s := dial(t, a, lim)
	a.SetMode(snmptest.Oversize)
	r := collect(t, s, allCaps())
	if r.Usage.BytesReceived > lim.MaxResponseBytes+65535 {
		t.Fatalf("received %d bytes, budget %d", r.Usage.BytesReceived, lim.MaxResponseBytes)
	}
	budgeted := 0
	for _, sec := range r.Sections {
		if sec.Error == ErrBudget {
			budgeted++
		}
	}
	if budgeted == 0 || r.Quality() == intake.QualityComplete {
		t.Fatalf("budget not enforced: %v", r.Sections)
	}
}

func TestTooBigShrinksRepetitions(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-cisco-access.snmprec"))
	a.TooBigLimit = 5
	a.SetMode(snmptest.TooBigOver)
	s := dial(t, a, fastLimits())
	res := s.Walk(context.Background(), oidIfName, 0)
	if res.Status != WalkComplete || len(res.Rows) != 24 {
		t.Fatalf("tooBig walk: %s rows=%d err=%v", res.Status, len(res.Rows), res.Err)
	}
}

func TestTruncatedWalkIsPartialAndNeverComplete(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-cisco-access.snmprec"))
	lim := fastLimits()
	lim.MaxRowsPerWalk = 10
	r := collect(t, dial(t, a, lim), map[string]bool{CapSystem: true, CapIfMIB: true})
	conv := Convert("ws1", "snmp-b1", meta, r, NewEpochTracker(4))
	if r.Sections[CapIfMIB].Status != SectionTruncated || conv.Quality != intake.QualityPartial || conv.Envelope.Observation.CompleteInterfaces {
		t.Fatalf("truncated: %+v quality=%s complete=%v", r.Sections[CapIfMIB], conv.Quality, conv.Envelope.Observation.CompleteInterfaces)
	}
	lim = fastLimits()
	lim.MaxStepsPerWalk = 1
	r = collect(t, dial(t, a, lim), map[string]bool{CapSystem: true, CapIfMIB: true})
	if r.Sections[CapIfMIB].Status != SectionTruncated {
		t.Fatalf("step limit: %+v", r.Sections[CapIfMIB])
	}
}

func TestIfNumberMismatchIsPartial(t *testing.T) {
	table := fixture(t, "synthetic-cisco-access.snmprec")
	table["1.3.6.1.2.1.2.1.0"] = snmptest.Value{Type: gosnmp.Integer, Value: 30}
	r := collect(t, dial(t, agent(t, table), fastLimits()), map[string]bool{CapSystem: true, CapIfMIB: true})
	conv := Convert("ws1", "snmp-b1", meta, r, NewEpochTracker(4))
	if conv.Quality != intake.QualityPartial || conv.Envelope.Quality != intake.QualityPartial || conv.Envelope.Observation.CompleteInterfaces || conv.Gaps[GapIfNumberMismatch] != 1 {
		t.Fatalf("mismatch: q=%s complete=%v gaps=%v", conv.Quality, conv.Envelope.Observation.CompleteInterfaces, conv.Gaps)
	}
}

func TestRunDeadlineIsTimeoutNotEmpty(t *testing.T) {
	a := agent(t, fixture(t, "synthetic-cisco-access.snmprec"))
	s := dial(t, a, fastLimits())
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := s.Get(ctx, []OID{oidSysUpTime}); err != nil {
		t.Fatal(err)
	}
	a.SetDelay(200 * time.Millisecond)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel2()
	cancel()
	r := Collector{}.Collect(ctx2, s, map[string]bool{CapSystem: true, CapIfMIB: true, CapLLDP: true})
	if !r.SystemOK || r.Sections[CapIfMIB].Status != SectionTimeout || r.Quality() != intake.QualityTimeout {
		t.Fatalf("deadline: ok=%v %v", r.SystemOK, r.Sections)
	}
	conv := Convert("ws1", "snmp-b1", meta, r, NewEpochTracker(4))
	if conv.Envelope.Observation.CompleteInterfaces {
		t.Fatal("a timed-out run claimed complete interfaces")
	}
}

func TestV1CiscoFixtureFragments(t *testing.T) {
	// The de-identified V1 fixtures (librenms+grafana/tests/fixtures/snmp)
	// are snmpwalk text. They lack ifType for the aggregates; the
	// synthetic additions below are marked as such.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "librenms+grafana", "tests", "fixtures", "snmp", "cisco-2960x.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v1 map[string]string
	if err := json.Unmarshal(raw, &v1); err != nil {
		t.Fatal(err)
	}
	table := map[string]snmptest.Value{}
	for _, k := range []string{"ifName", "ifOperStatus", "ifStack", "pagpGroupIfIndex", "lacpAttachedAggId"} {
		part, err := snmptest.ParseWalk(v1[k])
		if err != nil {
			t.Fatal(err)
		}
		for oid, v := range part {
			table[oid] = v
		}
	}
	names := 0
	for oid := range table {
		if strings.HasPrefix(oid, "1.3.6.1.2.1.31.1.1.1.1.") {
			names++
		}
	}
	synthetic := map[string]snmptest.Value{
		"1.3.6.1.2.1.1.2.0": {Type: gosnmp.ObjectIdentifier, Value: ".1.3.6.1.4.1.9.1.65535"},
		"1.3.6.1.2.1.1.3.0": {Type: gosnmp.TimeTicks, Value: uint32(100)},
		"1.3.6.1.2.1.2.1.0": {Type: gosnmp.Integer, Value: names},
	}
	for oid, v := range synthetic {
		table[oid] = v
	}
	for oid, v := range table {
		if strings.HasPrefix(oid, "1.3.6.1.2.1.31.1.1.1.1.") {
			idx := strings.TrimPrefix(oid, "1.3.6.1.2.1.31.1.1.1.1.")
			typ := 6
			if strings.HasPrefix(string(v.Value.([]byte)), "Po") {
				typ = 53
			}
			table["1.3.6.1.2.1.2.2.1.3."+idx] = snmptest.Value{Type: gosnmp.Integer, Value: typ}
		}
	}
	r := collect(t, dial(t, agent(t, table), fastLimits()), map[string]bool{CapSystem: true, CapIfMIB: true, CapLAG: true})
	got := map[string]int{}
	for _, itf := range r.Interfaces {
		got[itf.Name] = itf.LagParent
	}
	// V1 lag_ownership: PAgP puts Gi1/0/2 and Gi2/0/2 under 5001, LACP
	// puts Gi1/0/3 and Gi2/0/3 under 5002 (fixture comments in V1 tests).
	for name, want := range map[string]int{"Gi1/0/2": 5001, "Gi2/0/2": 5001, "Gi1/0/3": 5002, "Gi2/0/3": 5002} {
		if got[name] != want {
			t.Fatalf("V1 fixture LAG: %v", got)
		}
	}
}

func TestEpochVerdicts(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ticks := func(d time.Duration) uint32 { return uint32(d / (10 * time.Millisecond)) }
	tr := NewEpochTracker(8)
	e1, v := tr.Resolve("k", t0, ticks(48*time.Hour))
	if v != EpochFirst {
		t.Fatal(v)
	}
	if e, v := tr.Resolve("k", t0.Add(time.Minute), ticks(48*time.Hour+time.Minute+2*time.Second)); e != e1 || v != EpochSame {
		t.Fatalf("same: %s %s", e, v)
	}
	// Reboot: uptime small, boot after the previous observation.
	e2, v := tr.Resolve("k", t0.Add(10*time.Minute), ticks(3*time.Minute))
	if e2 == e1 || v != EpochRebooted {
		t.Fatalf("reboot: %s %s", e2, v)
	}
	// Wrap: the 32-bit counter passes 2^32 ticks (497.1 days) without a reboot.
	boot := t0.Add(-497 * 24 * time.Hour)
	tw := NewEpochTracker(8)
	before := t0
	ew, _ := tw.Resolve("w", before, ticks(before.Sub(boot)))
	after := before.Add(4 * time.Hour)
	wrapped := uint32((uint64(after.Sub(boot)/(10*time.Millisecond)) % (1 << 32)))
	if e, v := tw.Resolve("w", after, wrapped); e != ew || v != EpochWrapped {
		t.Fatalf("wrap: %s %s", e, v)
	}
	// Undetermined: the boot time moved into a window where the device was
	// seen up (uptime grew less than wall time, but not to a new boot).
	tu := NewEpochTracker(8)
	eu, _ := tu.Resolve("u", t0, ticks(10*time.Hour))
	if e, v := tu.Resolve("u", t0.Add(2*time.Hour), ticks(9*time.Hour)); e == eu || v != EpochUndetermined || !strings.HasSuffix(e, "-u") {
		t.Fatalf("undetermined: %s %s", e, v)
	}
	// Uptime grew faster than wall time (boot moved earlier): undetermined.
	if _, v := tu.Resolve("u", t0.Add(3*time.Hour), ticks(30*time.Hour)); v != EpochUndetermined {
		t.Fatalf("earlier boot: %s", v)
	}
}

func TestEpochSeedSurvivesRestart(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ticks := uint32((24 * time.Hour) / (10 * time.Millisecond))
	first := NewEpochTracker(8)
	e, _ := first.Resolve("k", t0, ticks)
	seeded := NewEpochTracker(8)
	seeded.Seed("k", EpochSeed{Epoch: e, ObservedAt: t0})
	seeded.Seed("k", EpochSeed{Epoch: "sb-1", ObservedAt: t0}) // never overrides
	later := ticks + uint32((5*time.Minute)/(10*time.Millisecond))
	if got, v := seeded.Resolve("k", t0.Add(5*time.Minute), later); got != e || v != EpochSame {
		t.Fatalf("restart must keep the epoch: %s %s", got, v)
	}
	unseeded := NewEpochTracker(8)
	if got, v := unseeded.Resolve("k", t0.Add(5*time.Minute+3*time.Second), later); v != EpochFirst || got == "" {
		t.Fatalf("unseeded: %s %s", got, v)
	}
}

func TestEpochTrackerIsBounded(t *testing.T) {
	tr := NewEpochTracker(10)
	for i := 0; i < 100; i++ {
		tr.Resolve(fmt.Sprint(i), time.Now(), 100)
	}
	if len(tr.m) > 10 {
		t.Fatalf("tracker grew to %d", len(tr.m))
	}
}

func TestFDBCache(t *testing.T) {
	c := NewFDBCache(FDBLimits{MaxDevices: 2, MaxPerDevice: 3, MaxPerWorkspace: 100, MaxEntries: 100, MaxDevicesPerWork: 2}, 15*time.Minute)
	dev1 := FDBAttribution{DeviceID: "dev1", Epoch: "sb-1", Confirmed: true, Ports: map[int]string{1: "p1", 2: "p2"}}
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	entries := []FDBEntry{{MAC: "00:00:5e:00:53:10", FDBID: 40, IfIndex: 1}, {MAC: "00:00:5e:00:53:11", FDBID: 40, IfIndex: 2},
		{MAC: "00:00:5e:00:53:12", FDBID: 40, IfIndex: 2}, {MAC: "00:00:5e:00:53:13", FDBID: 40, IfIndex: 2}}
	if r := c.Update("ws", "192.0.2.1", dev1, t0, entries, true); !r.Truncated || r.Entries != 3 {
		t.Fatalf("bound: %+v", r)
	}
	// A partial read of the same device and epoch adds but never removes.
	c.Update("ws", "192.0.2.1", dev1, t0.Add(time.Minute), []FDBEntry{{MAC: "00:00:5e:00:53:10", FDBID: 40, IfIndex: 1}}, false)
	got := c.Lookup("ws", "00005e005311", t0.Add(2*time.Minute))
	if len(got) != 1 || got[0].PortMACs != 2 || got[0].PortID != "p2" || got[0].Attribution != FDBConfirmed || !got[0].ObservedAt.Equal(t0) {
		t.Fatalf("partial removed an entry or lost attribution: %+v", got)
	}
	// A late read never rolls back.
	if r := c.Update("ws", "192.0.2.1", dev1, t0, nil, true); !r.Late {
		t.Fatalf("late: %+v", r)
	}
	// A complete read replaces.
	c.Update("ws", "192.0.2.1", dev1, t0.Add(3*time.Minute), entries[:1], true)
	if got := c.Lookup("ws", "00:00:5e:00:53:11", t0.Add(3*time.Minute)); len(got) != 0 {
		t.Fatalf("complete read kept stale entry: %+v", got)
	}
	// Age and Workspace isolation.
	if got := c.Lookup("ws", "00:00:5e:00:53:10", t0.Add(30*time.Minute)); len(got) != 0 {
		t.Fatalf("expired entry returned: %+v", got)
	}
	if got := c.Lookup("other", "00:00:5e:00:53:10", t0.Add(3*time.Minute)); len(got) != 0 {
		t.Fatal("cross-Workspace lookup")
	}
	c.Update("ws", "192.0.2.2", dev1, t0, nil, true)
	if r := c.Update("ws", "192.0.2.3", dev1, t0, nil, true); !r.Rejected {
		t.Fatalf("device bound: %+v", r)
	}
}

// B1-R02: FDB entries are never inherited across devices, epochs or
// unproven continuity; partial reads merge only inside one confirmed
// device and epoch; unconfirmed reads carry no device or port.
func TestFDBAttributionIsolation(t *testing.T) {
	c := NewFDBCache(DefaultFDBLimits(), 15*time.Minute)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a := FDBAttribution{DeviceID: "dev-a", Epoch: "sb-100", Confirmed: true, Ports: map[int]string{1: "a1", 2: "a2"}}
	macA, macB := "00:00:5e:00:53:a0", "00:00:5e:00:53:b0"
	c.Update("ws", "192.0.2.1", a, t0, []FDBEntry{{MAC: macA, IfIndex: 1}}, true)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	cases := []struct {
		name    string
		attr    FDBAttribution
		partial []FDBEntry
		keepA   bool
	}{
		// Device B replaced A at the address: a partial read of B must not
		// keep A's entries.
		{"replacement", FDBAttribution{DeviceID: "dev-b", Epoch: "sb-200", Confirmed: true, Ports: map[int]string{1: "b1"}}, []FDBEntry{{MAC: macB, IfIndex: 1}}, false},
		// A rebooted (new epoch): ifIndex may be remapped, nothing carried.
		{"reboot", FDBAttribution{DeviceID: "dev-a", Epoch: "sb-300", Confirmed: true, Ports: map[int]string{1: "a1"}}, []FDBEntry{{MAC: macB, IfIndex: 1}}, false},
		// FDB before inventory after address reuse: unconfirmed.
		{"unconfirmed", FDBAttribution{}, []FDBEntry{{MAC: macB, IfIndex: 1}}, false},
		// Same device and epoch again: merges.
		{"same", a, []FDBEntry{{MAC: macB, IfIndex: 2}}, true},
	}
	for i, tc := range cases {
		// Reset to A's confirmed table before each case.
		c.Update("ws", "192.0.2.1", a, at(10*i+1), []FDBEntry{{MAC: macA, IfIndex: 1}}, true)
		r := c.Update("ws", "192.0.2.1", tc.attr, at(10*i+2), tc.partial, false)
		gotA := c.Lookup("ws", macA, at(10*i+3))
		if (len(gotA) == 1) != tc.keepA {
			t.Fatalf("%s: A's entry kept=%v (%+v, update %+v)", tc.name, len(gotA) == 1, gotA, r)
		}
		if !tc.keepA && r.Discarded != 1 {
			t.Fatalf("%s: discarded %d", tc.name, r.Discarded)
		}
		gotB := c.Lookup("ws", macB, at(10*i+3))
		if len(gotB) != 1 {
			t.Fatalf("%s: new entry %+v", tc.name, gotB)
		}
		b := gotB[0]
		switch {
		case !tc.attr.Confirmed && (b.Attribution != FDBUnconfirmed || b.DeviceID != "" || b.PortID != "" || b.PortMapped || b.BootEpoch != ""):
			t.Fatalf("%s: unconfirmed read served as identity: %+v", tc.name, b)
		case tc.attr.Confirmed && (b.DeviceID != tc.attr.DeviceID || b.BootEpoch != tc.attr.Epoch || b.PortID != tc.attr.Ports[b.IfIndex]):
			t.Fatalf("%s: %+v", tc.name, b)
		}
	}
	// Two unconfirmed partial reads never merge with each other.
	c.Update("ws", "192.0.2.9", FDBAttribution{}, at(100), []FDBEntry{{MAC: macA, IfIndex: 1}}, false)
	c.Update("ws", "192.0.2.9", FDBAttribution{}, at(101), []FDBEntry{{MAC: macB, IfIndex: 1}}, false)
	for _, l := range c.Lookup("ws", macA, at(102)) {
		if l.Address == "192.0.2.9" {
			t.Fatalf("unconfirmed reads merged: %+v", l)
		}
	}
	// A frozen or unmapped ifIndex is served without a port.
	c.Update("ws", "192.0.2.1", FDBAttribution{DeviceID: "dev-a", Epoch: "sb-100", Confirmed: true, Ports: map[int]string{}}, at(200),
		[]FDBEntry{{MAC: macA, IfIndex: 7}}, true)
	if l := c.Lookup("ws", macA, at(201)); len(l) != 1 || l[0].PortMapped || l[0].PortID != "" || l[0].DeviceID != "dev-a" {
		t.Fatalf("unmapped ifIndex: %+v", l)
	}
	if st := c.Stats(); st.Counters.AttributionDropped < 3 || st.Counters.Unconfirmed < 3 {
		t.Fatalf("counters %+v", st.Counters)
	}
}

// B1-R05 resources: global and per-Workspace bounds hold, one Workspace
// cannot take another's share, expiry reclaims memory, and a lookup costs
// its hits, not the cache size.
func TestFDBResourceBounds(t *testing.T) {
	limits := FDBLimits{MaxDevices: 1000, MaxPerDevice: 5000, MaxPerWorkspace: 20000, MaxEntries: 30000, MaxDevicesPerWork: 500}
	c := NewFDBCache(limits, 15*time.Minute)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	table := func(dev, n int) []FDBEntry {
		out := make([]FDBEntry, n)
		for i := range out {
			out[i] = FDBEntry{MAC: fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", dev>>8, dev&0xff, i>>16, (i>>8)&0xff, i&0xff), IfIndex: 1 + i%48}
		}
		return out
	}
	attr := func(d int) FDBAttribution {
		return FDBAttribution{DeviceID: fmt.Sprint("d", d), Epoch: "sb-1", Confirmed: true}
	}
	// ws-big tries 10 devices × 5000 = 50 000 entries.
	for d := 0; d < 10; d++ {
		c.Update("ws-big", fmt.Sprint("192.0.2.", d), attr(d), t0, table(d, 5000), true)
	}
	st := c.Stats()
	if st.Workspaces["ws-big"] != limits.MaxPerWorkspace || st.Counters.TruncatedWorkspace == 0 {
		t.Fatalf("workspace bound: %+v", st)
	}
	// ws-small still gets its entries up to the global bound.
	for d := 100; d < 104; d++ {
		c.Update("ws-small", fmt.Sprint("198.51.100.", d), attr(d), t0, table(d, 5000), true)
	}
	st = c.Stats()
	if st.Entries != limits.MaxEntries || st.Workspaces["ws-small"] != limits.MaxEntries-limits.MaxPerWorkspace || st.Counters.TruncatedGlobal == 0 {
		t.Fatalf("global bound / fairness: entries=%d per-ws=%v counters=%+v", st.Entries, st.Workspaces, st.Counters)
	}
	// Lookup is indexed: lock held briefly even with a full cache.
	for i := 0; i < 1000; i++ {
		c.Lookup("ws-big", table(3, 10)[i%10].MAC, t0)
	}
	if l := c.Lookup("ws-big", table(3, 1)[0].MAC, t0); len(l) != 1 {
		t.Fatalf("lookup %+v", l)
	}
	if us := c.Stats().Counters.LookupMaxHeldMicros; us > 50000 {
		t.Fatalf("lookup held the lock %d µs", us)
	}
	// Expiry reclaims everything once the switches stop answering.
	c.Expire(t0.Add(time.Hour))
	if st := c.Stats(); st.Entries != 0 || st.Devices != 0 || len(st.Workspaces) != 0 {
		t.Fatalf("expiry left %+v", st)
	}
}

// Fairness: once a second Workspace holds entries, each may keep only an
// equal share of the global bound; a Workspace over its share shrinks on
// its next complete read, so a late Workspace is never starved.
func TestFDBWorkspaceFairShare(t *testing.T) {
	limits := FDBLimits{MaxDevices: 100, MaxPerDevice: 1000, MaxPerWorkspace: 1000, MaxEntries: 1000, MaxDevicesPerWork: 100}
	c := NewFDBCache(limits, time.Hour)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	table := func(dev, n int) []FDBEntry {
		out := make([]FDBEntry, n)
		for i := range out {
			out[i] = FDBEntry{MAC: fmt.Sprintf("02:00:%02x:%02x:%02x:%02x", dev, i>>16, (i>>8)&0xff, i&0xff), IfIndex: 1}
		}
		return out
	}
	attr := func(d int) FDBAttribution {
		return FDBAttribution{DeviceID: fmt.Sprint("d", d), Epoch: "e", Confirmed: true}
	}
	c.Update("ws-a", "192.0.2.1", attr(1), t0, table(1, 1000), true)
	c.Update("ws-b", "192.0.2.2", attr(2), t0, table(2, 1000), true)
	if st := c.Stats(); st.Workspaces["ws-a"] != 1000 || st.Workspaces["ws-b"] != 0 || st.Counters.TruncatedGlobal == 0 {
		t.Fatalf("first round: %+v", st.Workspaces)
	}
	c.Update("ws-a", "192.0.2.1", attr(1), t0.Add(time.Minute), table(1, 1000), true)
	c.Update("ws-b", "192.0.2.2", attr(2), t0.Add(time.Minute), table(2, 1000), true)
	if st := c.Stats(); st.Workspaces["ws-a"] != 500 || st.Workspaces["ws-b"] != 500 || st.Entries != 1000 {
		t.Fatalf("fair share not reached: %+v", st.Workspaces)
	}
}

// Only a complete IF-MIB section can claim the full interface set, even
// when the rows read so far happen to equal ifNumber (a walk cut right at
// the end, or rows from a section that timed out).
func TestConvertClaimsInterfacesOnlyFromCompleteSection(t *testing.T) {
	now := time.Now()
	for _, status := range []string{SectionTruncated, SectionTimeout, SectionError, SectionParseError, SectionComplete} {
		r := Report{Started: now, Finished: now, SystemOK: true,
			System:     System{SysObjectID: "1.3.6.1.4.1.9.1.65535", SysName: "edge", UptimeTicks: 100, IfNumber: 2},
			Sections:   map[string]Section{CapSystem: {Status: SectionComplete}, CapIfMIB: {Status: status, Rows: 2}},
			Interfaces: []IfRow{{IfIndex: 1, Name: "GigabitEthernet1/0/1", Type: 6}, {IfIndex: 2, Name: "GigabitEthernet1/0/2", Type: 6}}}
		conv := Convert("ws", "v2-snmp", TargetMeta{Address: "192.0.2.5", Kind: "switch", Role: "access"}, r, NewEpochTracker(10))
		if got, want := conv.Envelope.Observation.CompleteInterfaces, status == SectionComplete; got != want {
			t.Errorf("IF-MIB %s: complete_interfaces=%v", status, got)
		}
	}
}
