package infra

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

type ispGolden struct {
	OIDs  map[string]string `json:"oids"`
	Cases []struct {
		Name         string                       `json:"name"`
		Source       string                       `json:"source"`
		Walks        map[string]map[string]string `json:"walks"`
		Keywords     string                       `json:"keywords"`
		Names        []string                     `json:"names"`
		IPs          [][2]string                  `json:"ips"`
		MetricTarget string                       `json:"metric_target"`
		Expected     []struct {
			Name             string `json:"name"`
			MetricName       string `json:"metric_name"`
			MetricTarget     string `json:"metric_target"`
			MetricIfIndex    int    `json:"metric_ifindex"`
			Gateway          string `json:"gateway"`
			WANIP            string `json:"wan_ip"`
			Source           string `json:"source"`
			MetadataConflict bool   `json:"metadata_conflict"`
		} `json:"expected"`
	} `json:"cases"`
}

func loadISPGolden(t *testing.T) ispGolden {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "v2", "b2-infra", "isp-discovery-golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var g ispGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// walkRows returns base's rows as (suffix, value) in agent (OID) order.
func walkRows(walks map[string]map[string]string, base string) [][2]string {
	var out [][2]string
	for oid, v := range walks[base] {
		out = append(out, [2]string{strings.TrimPrefix(strings.TrimPrefix(oid, base), "."), v})
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := snmp.ParseOID(out[i][0])
		b, _ := snmp.ParseOID(out[j][0])
		return a.Compare(b) < 0
	})
	return out
}

// fromWalks converts V1 walk dictionaries into what the B1 collector
// reports (IfRow, WANEvidence).
func fromWalks(t *testing.T, oids map[string]string, walks map[string]map[string]string) ([]snmp.IfRow, snmp.WANEvidence) {
	t.Helper()
	rows := map[int]*snmp.IfRow{}
	row := func(idx string) *snmp.IfRow {
		n, err := strconv.Atoi(idx)
		if err != nil {
			t.Fatalf("bad ifIndex %q", idx)
		}
		if rows[n] == nil {
			rows[n] = &snmp.IfRow{IfIndex: n}
		}
		return rows[n]
	}
	var names = map[int]string{}
	for _, kv := range walkRows(walks, oids["if_alias"]) {
		row(kv[0]).Alias = kv[1]
	}
	for _, kv := range walkRows(walks, oids["if_name"]) {
		names[row(kv[0]).IfIndex] = kv[1]
	}
	for _, kv := range walkRows(walks, oids["if_descr"]) {
		row(kv[0]).Descr = kv[1]
	}
	var ifs []snmp.IfRow
	for _, r := range rows {
		r.Name = names[r.IfIndex]
		if r.Name == "" {
			r.Name = r.Descr
		}
		ifs = append(ifs, *r)
	}
	var ev snmp.WANEvidence
	masks := map[string]string{}
	for _, kv := range walkRows(walks, oids["ip_netmask"]) {
		masks[kv[0]] = kv[1]
	}
	for _, kv := range walkRows(walks, oids["ip_ifindex"]) {
		n, _ := strconv.Atoi(kv[1])
		ev.Addresses = append(ev.Addresses, snmp.IPAddrRow{Address: kv[0], IfIndex: n, Mask: masks[kv[0]]})
	}
	ifIndex := map[string]int{}
	for _, kv := range walkRows(walks, oids["cidr_ifindex"]) {
		n, _ := strconv.Atoi(kv[1])
		ifIndex[kv[0]] = n
	}
	for _, kv := range walkRows(walks, oids["cidr_next_hop"]) {
		ev.Routes = append(ev.Routes, snmp.DefaultRoute{NextHop: kv[1], IfIndex: ifIndex[kv[0]], Table: "cidr"})
	}
	if len(ev.Routes) == 0 {
		hop := walks[oids["route_next_hop"]][oids["route_next_hop"]]
		if hop != "" {
			n, _ := strconv.Atoi(walks[oids["route_ifindex"]][oids["route_ifindex"]])
			ev.Routes = append(ev.Routes, snmp.DefaultRoute{NextHop: hop, IfIndex: n, Table: "rfc1213"})
		}
	}
	return ifs, ev
}

func keywordsOf(raw string) []string {
	var out []string
	for _, k := range strings.Split(raw, ",") {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
			out = append(out, k)
		}
	}
	return out
}

// TestDiscoverWANMatchesV1Golden: every case's expected output is what V1
// discover_from_walks returned for the same walks
// (tools/v2/gen_b2_isp_golden.py).
func TestDiscoverWANMatchesV1Golden(t *testing.T) {
	g := loadISPGolden(t)
	if len(g.Cases) < 18 {
		t.Fatalf("golden has %d cases", len(g.Cases))
	}
	for _, c := range g.Cases {
		t.Run(c.Name, func(t *testing.T) {
			ifs, ev := fromWalks(t, g.OIDs, c.Walks)
			got := DiscoverWAN(ifs, ev, keywordsOf(c.Keywords), ManualMetadata{Names: c.Names, IPs: c.IPs}, c.MetricTarget)
			if len(got) != len(c.Expected) {
				t.Fatalf("%s: %d lines, V1 %d: %+v", c.Source, len(got), len(c.Expected), got)
			}
			for i, e := range c.Expected {
				l := got[i]
				if l.Name != e.Name || l.MetricName != e.MetricName || l.MetricTarget != e.MetricTarget || l.MetricIfIndex != e.MetricIfIndex ||
					l.Gateway != e.Gateway || l.WANIP != e.WANIP || l.Source != e.Source || l.MetadataConflict != e.MetadataConflict {
					t.Fatalf("%s line %d:\n got %+v\n V1  %+v", c.Source, i, l, e)
				}
				if l.Evidence == "" || l.GatewayEvidence == "" {
					t.Fatalf("line without evidence: %+v", l)
				}
				if (l.Source == sourceGateway) != (l.GatewayEvidence == GatewayFromRoute) {
					t.Fatalf("gateway evidence does not match source: %+v", l)
				}
			}
		})
	}
}

// The evidence of each discovery decision is explicit; a gateway inferred
// from a subnet is never labelled as a route.
func TestDiscoverWANEvidence(t *testing.T) {
	g := loadISPGolden(t)
	byName := map[string]int{}
	for i, c := range g.Cases {
		byName[c.Name] = i
	}
	run := func(name string) []DiscoveredLine {
		c := g.Cases[byName[name]]
		ifs, ev := fromWalks(t, g.OIDs, c.Walks)
		return DiscoverWAN(ifs, ev, keywordsOf(c.Keywords), ManualMetadata{Names: c.Names, IPs: c.IPs}, c.MetricTarget)
	}
	evidence := func(lines []DiscoveredLine) []string {
		var out []string
		for _, l := range lines {
			out = append(out, l.Evidence+"/"+l.GatewayEvidence)
		}
		return out
	}
	want := map[string][]string{
		"dual_wan_named_by_alias":                    {EvidenceRouteIfIndexWANFilter + "/" + GatewayFromRoute, EvidenceRouteIfIndexWANFilter + "/" + GatewayFromRoute},
		"route_without_ifindex_uses_subnet":          {EvidenceNextHopInSubnet + "/" + GatewayFromRoute, EvidenceNextHopInSubnet + "/" + GatewayFromRoute},
		"rfc1213_single_default_route_keeps_standby": {EvidenceRouteIfIndexWANFilter + "/" + GatewayFromRoute, EvidencePublicAddressNoRoute + "/" + GatewayInferred},
		"slash31_and_slash32_infer_no_gateway":       {EvidencePublicAddressNoRoute + "/" + GatewayNone, EvidencePublicAddressNoRoute + "/" + GatewayNone},
		"unlabelled_cgnat_routes":                    {EvidenceRouteIfIndexPublic + "/" + GatewayFromRoute, EvidenceRouteIfIndexPublic + "/" + GatewayFromRoute},
	}
	for name, w := range want {
		if got := evidence(run(name)); strings.Join(got, ",") != strings.Join(w, ",") {
			t.Errorf("%s: %v, want %v", name, got, w)
		}
	}
	// The rfc1213 route table is named.
	if l := run("rfc1213_single_default_route_keeps_standby"); l[0].RouteTable != "rfc1213" || l[1].RouteTable != "" {
		t.Fatalf("route table: %+v", l)
	}
}

func TestPublicAddressFollowsCPython(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "100.64.1.2": true, "192.0.0.9": true, "10.1.1.1": false, "172.31.0.1": false, "192.168.1.1": false,
		"192.0.2.1": false, "198.51.100.2": false, "203.0.113.2": false, "169.254.1.1": false, "127.0.0.1": false,
		"224.0.0.1": false, "0.0.0.0": false, "240.0.0.1": false, "255.255.255.255": false, "198.18.0.1": false, "bad": false,
	} {
		if publicWANAddress(addr) != want {
			t.Errorf("%s: want %v", addr, want)
		}
	}
	for _, c := range [][3]string{
		{"100.64.1.2", "255.255.255.0", "100.64.1.1"}, {"100.64.1.1", "255.255.255.0", ""}, {"8.8.8.10", "255.255.255.248", "8.8.8.9"},
		{"8.8.8.8", "255.255.255.254", ""}, {"8.8.8.8", "255.255.255.255", ""}, {"8.8.8.8", "255.0.255.0", ""}, {"8.8.8.2", "255.255.255.252", "8.8.8.1"},
	} {
		if got := subnetGateway(c[0], c[1]); got != c[2] {
			t.Errorf("subnetGateway(%s,%s)=%q want %q", c[0], c[1], got, c[2])
		}
	}
}
