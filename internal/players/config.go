package players

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// Bounds of a Workspace's player configuration.
const (
	MaxStatic    = 1024
	MaxSeatPorts = 1024
	MaxCIDRs     = 64
	MaxFDBIDs    = 64
	MaxTeam      = 999
	MaxSeat      = 99
)

// Networks of a player target (V1 VALID_NETWORKS).
const (
	NetworkWired    = "wired"
	NetworkWireless = "wireless"
)

// File is the "players" section of a Workspace in the monitor file.
type File struct {
	Enabled bool `json:"enabled"`
	// Layout is one of Layouts(); TeamOrder is the V1 team order of a
	// configurable layout (invalid orders fall back to the physical order,
	// as in V1).
	Layout    string `json:"layout"`
	TeamOrder []any  `json:"team_order,omitempty"`
	// Static are V1 PLAYER_STATIC_TARGETS entries: team-seat=ip[:network]
	// or team-seat@ip[:network].
	Static        []string `json:"static,omitempty"`
	StaticNetwork string   `json:"static_network,omitempty"`
	WiredCIDRs    []string `json:"wired_cidrs,omitempty"`
	WirelessCIDRs []string `json:"wireless_cidrs,omitempty"`
	// MACs binds a static IP to the MAC that proves its seat through the
	// FDB (V2 has no ARP capability yet: IP->MAC is configuration only).
	MACs map[string]string `json:"macs,omitempty"`
	// SeatPorts are the stage switch ports of seats (V1 ifAlias "team X-Y").
	SeatPorts []SeatPort `json:"seat_ports,omitempty"`
	// FDBIDs limits the VLANs / FDB IDs of seat evidence (empty: any).
	FDBIDs []int `json:"fdb_ids,omitempty"`
	// FDBMaxAgeSeconds: older FDB observations are unknown (default 300).
	FDBMaxAgeSeconds int `json:"fdb_max_age_seconds,omitempty"`
	// ARPMaxAgeSeconds: older ARP observations are ignored (default 300).
	ARPMaxAgeSeconds int `json:"arp_max_age_seconds,omitempty"`
}

// SeatPort is one seat's switch port.
type SeatPort struct {
	Team    int    `json:"team"`
	Seat    int    `json:"seat"`
	Device  string `json:"device"` // the stage switch's management address
	IfIndex int    `json:"if_index"`
	// Origin is set by discovery (configured or ifalias_candidate).
	Origin string `json:"origin,omitempty"`
}

// Config is the validated configuration.
type Config struct {
	Enabled       bool
	Layout        Layout
	Order         []int
	Rows          [][]int
	Static        []Entry
	Warnings      []string
	WiredCIDRs    []netip.Prefix
	WirelessCIDRs []netip.Prefix
	MACs          map[netip.Addr]string
	SeatPorts     map[SeatKey]SeatPort
	FDBIDs        map[int]bool
	FDBMaxAge     time.Duration
	ARPMaxAge     time.Duration
}

// SeatKey identifies a seat.
type SeatKey struct{ Team, Seat int }

// Parse validates a raw "players" section (nil / empty: disabled).
func Parse(raw json.RawMessage) (Config, error) {
	c := Config{FDBMaxAge: 5 * time.Minute, ARPMaxAge: 5 * time.Minute}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return c, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return c, fmt.Errorf("players: %w", err)
	}
	if dec.More() {
		return c, errors.New("players: trailing data")
	}
	c.Enabled = f.Enabled
	if f.Layout == "" {
		f.Layout = "tournament-64-2layer"
	}
	l, ok := LayoutByID(f.Layout)
	if !ok {
		return c, fmt.Errorf("players: unknown layout %q", f.Layout)
	}
	if len(f.TeamOrder) > 64 {
		return c, errors.New("players: team_order too long")
	}
	c.Layout, c.Order, c.Rows = l, l.TeamOrder(f.TeamOrder), l.Rows(f.TeamOrder)
	if len(f.Static) > MaxStatic || len(f.SeatPorts) > MaxSeatPorts || len(f.MACs) > MaxStatic {
		return c, errors.New("players: too many entries")
	}
	if len(f.WiredCIDRs)+len(f.WirelessCIDRs) > MaxCIDRs || len(f.FDBIDs) > MaxFDBIDs {
		return c, errors.New("players: too many cidrs or fdb ids")
	}
	wired, err := prefixes(f.WiredCIDRs)
	if err != nil {
		return c, err
	}
	wireless, err := prefixes(f.WirelessCIDRs)
	if err != nil {
		return c, err
	}
	c.WiredCIDRs, c.WirelessCIDRs = wired, wireless
	c.Static, c.Warnings = ParseStatic(f.Static, wired, wireless, f.StaticNetwork)
	c.MACs = map[netip.Addr]string{}
	for ip, mac := range f.MACs {
		a, err := netip.ParseAddr(ip)
		m := identity.NormalizeMAC(mac)
		if err != nil || !a.Is4() || m == "" || !identity.UsableChassisMAC(m) {
			return c, fmt.Errorf("players: invalid mac binding %q", ip)
		}
		c.MACs[a] = m
	}
	c.SeatPorts = map[SeatKey]SeatPort{}
	ports := map[string]bool{}
	for _, sp := range f.SeatPorts {
		a, err := netip.ParseAddr(sp.Device)
		if err != nil || sp.Team < 1 || sp.Team > MaxTeam || sp.Seat < 1 || sp.Seat > MaxSeat || sp.IfIndex < 1 || sp.Origin != "" {
			return c, errors.New("players: invalid seat port")
		}
		sp.Device = a.String()
		k := SeatKey{sp.Team, sp.Seat}
		pk := sp.Device + "#" + strconv.Itoa(sp.IfIndex)
		if _, dup := c.SeatPorts[k]; dup || ports[pk] {
			return c, fmt.Errorf("players: duplicate seat port for %d-%d", sp.Team, sp.Seat)
		}
		c.SeatPorts[k], ports[pk] = sp, true
	}
	c.FDBIDs = map[int]bool{}
	for _, id := range f.FDBIDs {
		if id < 1 || id > 4094 {
			return c, errors.New("players: invalid fdb id")
		}
		c.FDBIDs[id] = true
	}
	if f.FDBMaxAgeSeconds != 0 {
		if f.FDBMaxAgeSeconds < 30 || f.FDBMaxAgeSeconds > 3600 {
			return c, errors.New("players: fdb_max_age_seconds out of range [30, 3600]")
		}
		c.FDBMaxAge = time.Duration(f.FDBMaxAgeSeconds) * time.Second
	}
	if f.ARPMaxAgeSeconds != 0 {
		if f.ARPMaxAgeSeconds < 30 || f.ARPMaxAgeSeconds > 3600 {
			return c, errors.New("players: arp_max_age_seconds out of range [30, 3600]")
		}
		c.ARPMaxAge = time.Duration(f.ARPMaxAgeSeconds) * time.Second
	}
	return c, nil
}

func prefixes(in []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(in))
	for _, s := range in {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil || !p.Addr().Is4() {
			return nil, fmt.Errorf("players: invalid cidr %q", s)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// Entry is one player target (V1 file_sd entry of player-ping).
type Entry struct {
	Address string `json:"address"`
	Team    int    `json:"team"`
	Seat    int    `json:"seat"`
	Network string `json:"network"`
	Source  string `json:"source"` // static
}

var staticTeam = regexp.MustCompile(`(?i)(?:team\s*)?0*(\d+)\s*[-_]\s*0*(\d+)$`)

func contains(ps []netip.Prefix, a netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ParseStatic is V1 parse_static_player_targets: invalid items are skipped
// with a warning, the network is explicit or inferred (wireless subnets
// first, then wired, then the default). Golden:
// fixtures/v2/b3-players/static-golden.json.
func ParseStatic(items []string, wired, wireless []netip.Prefix, def string) ([]Entry, []string) {
	var out []Entry
	var warn []string
	def = strings.ToLower(strings.TrimSpace(def))
	if def == "" {
		def = NetworkWireless
	}
	if def != NetworkWired && def != NetworkWireless {
		warn = append(warn, "invalid static_network, using wireless")
		def = NetworkWireless
	}
	for i, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		var label, value string
		if l, v, ok := strings.Cut(item, "="); ok {
			label, value = l, v
		} else if l, v, ok := strings.Cut(item, "@"); ok {
			label, value = l, v
		} else {
			warn = append(warn, fmt.Sprintf("static[%d]: expected team-seat=ip", i))
			continue
		}
		m := staticTeam.FindStringSubmatch(strings.TrimSpace(label))
		if m == nil {
			warn = append(warn, fmt.Sprintf("static[%d]: invalid label", i))
			continue
		}
		team, err1 := strconv.Atoi(m[1])
		seat, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil || team > MaxTeam || seat > MaxSeat {
			warn = append(warn, fmt.Sprintf("static[%d]: team or seat out of range", i))
			continue
		}
		ipPart, netPart, _ := strings.Cut(value, ":")
		ip, err := netip.ParseAddr(strings.TrimSpace(ipPart))
		if err != nil || !ip.Is4() || ip.Zone() != "" {
			warn = append(warn, fmt.Sprintf("static[%d]: invalid ip", i))
			continue
		}
		network := strings.ToLower(strings.TrimSpace(netPart))
		switch {
		case network == "":
			switch {
			case len(wireless) > 0 && contains(wireless, ip):
				network = NetworkWireless
			case len(wired) > 0 && contains(wired, ip):
				network = NetworkWired
			default:
				network = def
			}
		case network != NetworkWired && network != NetworkWireless:
			warn = append(warn, fmt.Sprintf("static[%d]: invalid network", i))
			continue
		}
		out = append(out, Entry{Address: ip.String(), Team: team, Seat: seat, Network: network, Source: "static"})
	}
	return out, warn
}

// Dedupe is V1 dedupe_player_targets for one priority group list: a target
// is unique by IP and by (team, seat, network); the first wins. dropped
// are the entries V1 would silently discard, reported in V2.
func Dedupe(groups ...[]Entry) (kept, dropped []Entry) {
	ips := map[string]bool{}
	seats := map[[3]string]bool{}
	for _, g := range groups {
		for _, e := range g {
			sk := [3]string{strconv.Itoa(e.Team), strconv.Itoa(e.Seat), e.Network}
			if ips[e.Address] || seats[sk] {
				dropped = append(dropped, e)
				continue
			}
			ips[e.Address], seats[sk] = true, true
			kept = append(kept, e)
		}
	}
	return kept, dropped
}

func sortEntries(es []Entry) {
	sort.SliceStable(es, func(i, j int) bool {
		a, b := es[i], es[j]
		if a.Team != b.Team {
			return a.Team < b.Team
		}
		if a.Seat != b.Seat {
			return a.Seat < b.Seat
		}
		return a.Network < b.Network
	})
}
