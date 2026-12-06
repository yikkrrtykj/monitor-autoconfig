package players

import (
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"
)

type goldenEntry struct {
	IP      string `json:"ip"`
	Team    int    `json:"team"`
	Seat    int    `json:"seat"`
	Network string `json:"network"`
}

// Static parsing and dedupe match V1 generate-player-targets.py executed by
// python (tools/v2/gen_b3_player_golden.py).
func TestStaticMatchesV1Golden(t *testing.T) {
	raw, err := os.ReadFile("../../fixtures/v2/b3-players/static-golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Wired, Wireless []string
		Cases           []struct {
			Name           string        `json:"name"`
			Raw            string        `json:"raw"`
			DefaultNetwork string        `json:"default_network"`
			Parsed         []goldenEntry `json:"parsed"`
			Deduped        []goldenEntry `json:"deduped"`
		}
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	wired, _ := prefixes(g.Wired)
	wireless, _ := prefixes(g.Wireless)
	same := func(got []Entry, want []goldenEntry) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i].Address != want[i].IP || got[i].Team != want[i].Team || got[i].Seat != want[i].Seat || got[i].Network != want[i].Network {
				return false
			}
		}
		return true
	}
	if len(g.Cases) < 8 {
		t.Fatalf("golden cases: %d", len(g.Cases))
	}
	for _, c := range g.Cases {
		parsed, _ := ParseStatic(strings.Split(c.Raw, ","), wired, wireless, c.DefaultNetwork)
		if !same(parsed, c.Parsed) {
			t.Errorf("%s: parsed %+v, V1 %+v", c.Name, parsed, c.Parsed)
		}
		kept, dropped := Dedupe(parsed)
		if !same(kept, c.Deduped) || len(kept)+len(dropped) != len(parsed) {
			t.Errorf("%s: deduped %+v, V1 %+v", c.Name, kept, c.Deduped)
		}
	}
}

func TestParseConfigBounds(t *testing.T) {
	c, err := Parse(json.RawMessage(`{"enabled":true,"layout":"tournament-64-233","team_order":[4,3,2,1,10,9,8,7,6,5,16,15,14,13,12,11],
		"static":["1-1=10.10.1.11"],"macs":{"10.10.1.11":"AA-BB-CC-00-11-22"},"seat_ports":[{"team":1,"seat":1,"device":"10.0.0.5","if_index":5}]}`))
	if err != nil || !c.Enabled || c.Rows[0][0] != 4 || c.MACs[netip.MustParseAddr("10.10.1.11")] != "aa:bb:cc:00:11:22" || len(c.SeatPorts) != 1 {
		t.Fatalf("parse: %+v %v", c, err)
	}
	for _, bad := range []string{
		`{"layout":"nope"}`,
		`{"unknown":1}`,
		`{"macs":{"10.0.0.1":"ff:ff:ff:ff:ff:ff"}}`,
		`{"macs":{"2001:db8::1":"aa:bb:cc:00:11:22"}}`,
		`{"seat_ports":[{"team":1,"seat":1,"device":"10.0.0.5","if_index":5},{"team":1,"seat":2,"device":"10.0.0.5","if_index":5}]}`,
		`{"seat_ports":[{"team":0,"seat":1,"device":"10.0.0.5","if_index":5}]}`,
		`{"fdb_ids":[5000]}`,
		`{"fdb_max_age_seconds":5}`,
		`{"wired_cidrs":["2001:db8::/32"]}`,
		`{} {}`,
	} {
		if _, err := Parse(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if c, err := Parse(nil); err != nil || c.Enabled {
		t.Fatalf("empty: %v", err)
	}
}
