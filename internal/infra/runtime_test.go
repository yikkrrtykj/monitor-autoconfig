package infra

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// fakeReader serves fixture series to selectors built by selector(): it
// honours job, __name__ and every label matcher (regex or exact). fail
// maps a job to a failure.
type fakeReader struct {
	series []Series
	fail   map[string]error
	calls  atomic.Int64
}

var matcherRE = regexp.MustCompile(`([a-zA-Z_]+)(=~|=)("(?:[^"\\]|\\.)*")`)

func (f *fakeReader) QueryRawSamples(ctx context.Context, promql string, at time.Time) ([]prom.RawSeries, error) {
	f.calls.Add(1)
	body := promql[1:strings.LastIndex(promql, "}")]
	window := promql[strings.LastIndex(promql, "[")+1 : len(promql)-2]
	var w time.Duration
	if d, err := time.ParseDuration(window + "s"); err == nil {
		w = d
	}
	type m struct {
		label, op string
		re        *regexp.Regexp
		v         string
	}
	var ms []m
	for _, g := range matcherRE.FindAllStringSubmatch(body, -1) {
		var v string
		if err := jsonUnquote(g[3], &v); err != nil {
			return nil, err
		}
		x := m{label: g[1], op: g[2], v: v}
		if g[2] == "=~" {
			x.re = regexp.MustCompile("^(?:" + v + ")$")
		}
		if x.label == "job" {
			if e := f.fail[v]; e != nil {
				return nil, e
			}
		}
		ms = append(ms, x)
	}
	var out []prom.RawSeries
	for _, s := range f.series {
		ok := true
		for _, x := range ms {
			lv := s.Labels[x.label]
			if x.re != nil && !x.re.MatchString(lv) || x.re == nil && lv != x.v {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		rs := prom.RawSeries{Labels: s.Labels}
		for _, p := range s.Samples {
			if p.At.After(at.Add(-w)) && !p.At.After(at) {
				rs.Samples = append(rs.Samples, prom.Sample{T: float64(p.At.UnixMilli()) / 1000, V: p.V})
			}
		}
		if len(rs.Samples) > 0 {
			out = append(out, rs)
		}
	}
	return out, nil
}

func jsonUnquote(q string, v *string) error {
	s, err := strconv.Unquote(q)
	*v = s
	return err
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type memStore struct {
	mu    sync.Mutex
	inv   map[string]Inventory
	saves int
	fail  error
	load  error
}

func (m *memStore) Load(ctx context.Context, ws string) (Inventory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.load != nil {
		return Inventory{}, m.load
	}
	return m.inv[ws], nil
}

func (m *memStore) Save(ctx context.Context, ws string, inv Inventory, now time.Time) (int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return 0, false, m.fail
	}
	old := m.inv[ws]
	cmpA, cmpB := old, inv
	cmpA.Generation, cmpB.Generation = 0, 0
	if mustJSON(cmpA) == mustJSON(cmpB) && old.Generation > 0 {
		return old.Generation, false, nil
	}
	inv.Generation = old.Generation + 1
	m.inv[ws] = inv
	m.saves++
	return inv.Generation, true, nil
}

func runtimeConfig() Config {
	cfg := baseConfig()
	cfg.WorkspaceID = "ws"
	cfg.FirewallScrapeInterval, cfg.SwitchIfmibInterval = 10*time.Second, 30*time.Second
	cfg.Tunnels = []Tunnel{{ID: "ob-1", TunnelFile: TunnelFile{Name: "OB", Target: "192.0.2.1", Interface: "tunnel1"}}}
	cfg.Gateways = []Gateway{{ID: "icmp:core", Job: "infra-core-ping", Key: true, GatewayFile: GatewayFile{Name: "core", Kind: "core", Address: "192.0.2.50"}},
		{ID: "icmp:vip", Job: "infra-fw-ping", Key: true, GatewayFile: GatewayFile{Name: "vip", Kind: "firewall_vip", Address: "192.0.2.1"}}}
	cfg.ICMP = ICMPConfig{Quality: v1Quality}
	return cfg
}

// wanReport: one public address on a WAN-named interface with a default
// route through it (V1 route_ifindex_wan_filter).
func wanReport(target string, at time.Time) WANReport {
	return WANReport{Target: target, At: at, Complete: true, Confirmed: true, DeviceID: "dev:" + target,
		Interfaces: []snmp.IfRow{{IfIndex: 1, Name: "wan1-telecom", Type: 6}},
		Evidence: snmp.WANEvidence{Addresses: []snmp.IPAddrRow{{Address: "203.0.113.2", IfIndex: 1, Mask: "255.255.255.252"}},
			Routes:         []snmp.DefaultRoute{{NextHop: "203.0.113.1", IfIndex: 1, Table: "cidr"}},
			AddressSection: snmp.Section{Status: snmp.SectionComplete}, CIDRSection: snmp.Section{Status: snmp.SectionComplete},
			LegacySection: snmp.Section{Status: snmp.SectionNotRequested}}}
}

func fixtureSeries() []Series {
	from := end.Add(-20 * time.Minute)
	s := []Series{
		counterSeries("ifHCInOctets", "192.0.2.1", 1, mbpsCounter(50, from, end)),
		counterSeries("ifHCOutOctets", "192.0.2.1", 1, mbpsCounter(10, from, end)),
		haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 3, end),
		upSeries(DomainRemoteOB, "192.0.2.1", from, end),
	}
	s = append(s, port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, end)...)
	s = append(s, icmp("infra-core-ping", "192.0.2.50", end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 3)...)
	s = append(s, icmp("infra-fw-ping", "192.0.2.1", end.Add(-2*time.Minute), end, 2*time.Second, always(1), nil, 3)...)
	s = append(s, icmp("infra-isp-ping", "203.0.113.1", end.Add(-2*time.Minute), end, time.Second, always(1), nil, 3)...)
	s = append(s, evidenceSeries("192.0.2.1", 1, from, end, end.Add(-time.Hour))...)
	return s
}

func TestRuntimeRefreshPublishAndReadsDoNoIO(t *testing.T) {
	rd := &fakeReader{series: fixtureSeries()}
	st := &memStore{inv: map[string]Inventory{}}
	clock := end
	rt := NewRuntime(Options{Reader: rd, Store: st, Attributor: &autoAttributor{ifIndex: map[string]int{"ob-1": 12}}, Now: func() time.Time { return clock }})
	rt.Apply(Plan{Workspaces: []Config{runtimeConfig()}})
	if _, ok := rt.Get("ws", true); ok {
		t.Fatal("published before any refresh")
	}
	if !rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute))) || rt.SubmitWAN("ws", wanReport("198.51.100.9", end)) {
		t.Fatal("report acceptance")
	}
	if err := rt.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	v, ok := rt.Get("ws", true)
	if !ok || v.Freshness != "fresh" || v.Snapshot.Summary.ISPTotal != 1 || v.Snapshot.Summary.ISPOnline != 1 {
		t.Fatalf("view %+v / %+v", v, v.Snapshot.Summary)
	}
	if v.Snapshot.HA.Status != "normal" || !near(v.Snapshot.WAN.Total.InBPS, 50e6) || v.Snapshot.RemoteOB.Items[0].TrafficPresence != "present" {
		t.Fatalf("domains: ha %s wan %+v ob %+v", v.Snapshot.HA.Status, v.Snapshot.WAN.Total, v.Snapshot.RemoteOB.Items[0])
	}
	if len(v.Snapshot.HA.WANLines) != 1 || v.Snapshot.Summary.State != Healthy || !v.Snapshot.Summary.AllGood {
		t.Fatalf("summary %+v / ha wan %v", v.Snapshot.Summary, v.Snapshot.HA.WANLines)
	}
	calls, saves := rd.calls.Load(), st.saves
	if int64(v.Snapshot.Requests) != calls || saves != 1 {
		t.Fatalf("requests %d calls %d saves %d", v.Snapshot.Requests, calls, saves)
	}
	for i := 0; i < 1000; i++ {
		rt.Get("ws", true)
	}
	if rd.calls.Load() != calls || st.saves != saves {
		t.Fatal("a read caused I/O")
	}
	// Without identity value rights no address or MAC is served.
	red, _ := rt.Get("ws", false)
	if !red.AddressesRedacted || regexp.MustCompile(`\d+\.\d+\.\d+\.\d+`).Match(red.Body) || !strings.Contains(string(v.Body), "192.0.2.1") {
		t.Fatalf("redaction: %s", red.Body)
	}
	// An unchanged inventory is not rewritten.
	if err := rt.Refresh(context.Background(), "ws"); err != nil || st.saves != 1 {
		t.Fatalf("rewrite of an unchanged inventory: %d %v", st.saves, err)
	}
	// Age: stale after StaleAfter, last known state kept.
	clock = end.Add(5 * time.Minute)
	if v, _ := rt.Get("ws", true); v.Freshness != "stale" || v.State != Unknown || v.AllGood || v.Confidence != ConfidenceNone ||
		v.LastKnownState != Healthy || len(v.ExpiredDomains) == 0 {
		t.Fatalf("stale view %s %v %s %s %v", v.State, v.AllGood, v.Confidence, v.LastKnownState, v.ExpiredDomains)
	}
	// Removal: never served again.
	rt.Apply(Plan{})
	if _, ok := rt.Get("ws", true); ok {
		t.Fatal("removed workspace served")
	}
}

func TestRuntimeDomainIsolationAndStoreFailures(t *testing.T) {
	rd := &fakeReader{series: fixtureSeries(), fail: map[string]error{HAJob: &prom.QueryError{Kind: "timeout"}}}
	st := &memStore{inv: map[string]Inventory{}}
	rt := NewRuntime(Options{Reader: rd, Store: st, Attributor: &autoAttributor{ifIndex: map[string]int{"ob-1": 12}}, Now: func() time.Time { return end }})
	rt.Apply(Plan{Workspaces: []Config{runtimeConfig()}})
	rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
	if err := rt.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	v, _ := rt.Get("ws", true)
	s := v.Snapshot
	if s.HA.State != "error" || s.Sources["ha"].State != "error" || s.Sources["wan"].State != "ok" || !near(s.WAN.Total.InBPS, 50e6) {
		t.Fatalf("isolation: ha %+v sources %+v", s.HA, s.Sources)
	}
	if s.Summary.AllGood || s.Summary.State != Unknown || s.Summary.Confidence != "partial" {
		t.Fatalf("summary with a failed key source: %+v", s.Summary)
	}
	// Load failure: nothing published from an empty inventory, reports kept.
	st2 := &memStore{inv: map[string]Inventory{}, load: errors.New("disk")}
	rt2 := NewRuntime(Options{Reader: rd, Store: st2, Attributor: &autoAttributor{ifIndex: map[string]int{"ob-1": 12}}, Now: func() time.Time { return end }})
	rt2.Apply(Plan{Workspaces: []Config{runtimeConfig()}})
	rt2.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
	if err := rt2.Refresh(context.Background(), "ws"); err == nil {
		t.Fatal("load failure ignored")
	}
	if _, ok := rt2.Get("ws", true); ok {
		t.Fatal("published without the stored inventory")
	}
	st2.load = nil
	if err := rt2.Refresh(context.Background(), "ws"); err != nil || st2.saves != 1 {
		t.Fatalf("requeued report lost: saves %d err %v", st2.saves, err)
	}
	// Save failure: the previous stored inventory stays authoritative.
	st2.fail = errors.New("disk full")
	rt2.SubmitWAN("ws", WANReport{Target: "192.0.2.1", At: end, Complete: true, Evidence: snmp.WANEvidence{
		AddressSection: snmp.Section{Status: snmp.SectionComplete}, CIDRSection: snmp.Section{Status: snmp.SectionComplete},
		LegacySection: snmp.Section{Status: snmp.SectionNotRequested}}})
	if err := rt2.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	if v, _ := rt2.Get("ws", true); v.Snapshot.Summary.ISPTotal != 1 || v.LastError != "inventory_save_failed" {
		t.Fatalf("save failure replaced the inventory: %+v %s", v.Snapshot.Summary, v.LastError)
	}
}
