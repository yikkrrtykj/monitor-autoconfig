package players

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// Dynamic wired / wireless discovery matches V1 join_gateway_arp_to_teams
// (tools/v2/gen_b3_player_dynamic_golden.py) when every V1 input is current
// evidence: confirmed fresh ARP, confirmed edge FDB on the alias seat port,
// and link-down seat ports skipped.
func TestDynamicDiscoveryMatchesV1Golden(t *testing.T) {
	raw, err := os.ReadFile("../../fixtures/v2/b3-players/dynamic-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Join struct {
			Switch     string            `json:"switch"`
			Wired      string            `json:"wired"`
			Wireless   []string          `json:"wireless"`
			StageAlias map[string]string `json:"stage_alias"`
			MACIfIndex map[string]int    `json:"mac_to_ifindex"`
			Oper       map[string]int    `json:"oper_status"`
			ARP        map[string]string `json:"gateway_arp"`
			Targets    []struct {
				IP      string `json:"ip"`
				Team    int    `json:"team"`
				Seat    int    `json:"seat"`
				Network string `json:"network"`
			} `json:"targets"`
			Stats struct {
				SkippedLinkDown int `json:"skipped_link_down"`
			} `json:"stats"`
		} `json:"join"`
	}
	if err := json.Unmarshal(raw, &g); err != nil || len(g.Join.Targets) == 0 {
		t.Fatalf("golden: %v", err)
	}
	j := g.Join
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var arp fakeARPLookup
	for ip, mac := range j.ARP {
		arp.rows = append(arp.rows, collect.ARPEvidenceEntry{Address: "192.0.2.1", IP: ip, MAC: mac, ObservedAt: now.Add(-20 * time.Second), Confirmed: true})
	}
	var seats fakeSeatLookup
	for ifx, alias := range j.StageAlias {
		var team, seat int
		if _, err := fmt.Sscanf(alias[len(alias)-3:], "%d-%d", &team, &seat); err != nil {
			continue // not a seat port ("uplink")
		}
		n, _ := strconv.Atoi(ifx)
		seats.rows = append(seats.rows, collect.DeviceSeatPort{Team: team, Seat: seat, Address: j.Switch, DeviceID: "sw", BootEpoch: "ep",
			IfIndex: n, PortID: "p-" + ifx, OperStatus: j.Oper[ifx]})
	}
	fdb := fakeFDBEvidence{byMAC: map[string][]collect.FDBEvidenceLocation{}}
	for mac, ifx := range j.MACIfIndex {
		fdb.byMAC[mac] = []collect.FDBEvidenceLocation{{
			FDBLocation: snmp.FDBLocation{Address: j.Switch, DeviceID: "sw", BootEpoch: "ep", IfIndex: ifx, PortID: "p-" + strconv.Itoa(ifx), PortMapped: true, ObservedAt: now.Add(-15 * time.Second)},
			Evidence:    inventory.FDBEvidence{Level: inventory.FDBConfirmed, PortRole: inventory.PortRoleEdge, IdentityEvidence: "physical_identity"},
		}}
	}
	c := Config{FDBMaxAge: 5 * time.Minute, ARPMaxAge: 5 * time.Minute}
	c.WiredCIDRs = []netip.Prefix{netip.MustParsePrefix(j.Wired)}
	for _, w := range j.Wireless {
		c.WirelessCIDRs = append(c.WirelessCIDRs, netip.MustParsePrefix(w))
	}
	res := Discover(context.Background(), "ws", c, arp, seats, fdb, now)

	got := []string{}
	for _, e := range append(append([]Entry{}, res.Wired...), res.Wireless...) {
		got = append(got, fmt.Sprintf("%s %d-%d %s", e.Address, e.Team, e.Seat, e.Network))
	}
	want := []string{}
	for _, tg := range j.Targets {
		want = append(want, fmt.Sprintf("%s %d-%d %s", tg.IP, tg.Team, tg.Seat, tg.Network))
	}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("V2 discovery differs from V1:\n got %v\nwant %v", got, want)
	}
	if res.SkippedLinkDown != j.Stats.SkippedLinkDown {
		t.Fatalf("skipped link down %d, V1 %d", res.SkippedLinkDown, j.Stats.SkippedLinkDown)
	}
}
