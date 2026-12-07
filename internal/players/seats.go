package players

import (
	"context"
	"net/netip"
	"sort"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

// Seat statuses, most urgent first (one per seat entry).
const (
	StatusDuplicateIP           = "duplicate_ip"
	StatusDuplicateMAC          = "duplicate_mac"
	StatusPositionConflict      = "position_conflict"
	StatusOffline               = "offline"
	StatusLoss                  = "loss"
	StatusLatency               = "latency"
	StatusStale                 = "stale"
	StatusDiscoveredUnconfirmed = "discovered_unconfirmed"
	StatusOnline                = "online"
	StatusNotDiscovered         = "not_discovered"
	StatusNotConfigured         = "not_configured"
)

var statusRank = map[string]int{
	StatusDuplicateIP: 0, StatusDuplicateMAC: 1, StatusPositionConflict: 2, StatusOffline: 3, StatusLoss: 4,
	StatusLatency: 5, StatusStale: 6, StatusDiscoveredUnconfirmed: 7, StatusOnline: 8, StatusNotDiscovered: 9, StatusNotConfigured: 10,
}

// Positions of an entry (physical seat evidence).
const (
	PositionConfirmed = "confirmed" // MAC learned on the seat's edge port, nowhere else
	PositionSuspected = "suspected" // only weak evidence on the seat port
	PositionUnknown   = "unknown"   // no usable FDB evidence
	PositionConflict  = "conflict"  // MAC confirmed on another edge port
	PositionDeclared  = "declared"  // static entry without MAC binding or seat port
)

// V1 players.js latency levels (seconds 0.04 / 0.08).
const (
	LatencyWarnMs = 40
	LatencyBadMs  = 80
)

// FDBLookup is the classified FDB lookup (collect.Engine.LookupFDBEvidence).
type FDBLookup interface {
	LookupFDBEvidence(ctx context.Context, ws, mac string, p inventory.FDBEvidencePolicy, now time.Time) ([]collect.FDBEvidenceLocation, error)
}

// SeatEntry is one target of a seat with its status.
type SeatEntry struct {
	Entry
	MAC             string   `json:"mac,omitempty"`
	Status          string   `json:"status"`
	Reasons         []string `json:"reasons,omitempty"`
	Position        string   `json:"position"`
	PositionReasons []string `json:"position_reasons,omitempty"`
	// Evidence: the FDB locations considered (every one, never only the
	// first hit).
	Evidence     []LocationRef `json:"evidence,omitempty"`
	PingKey      string        `json:"ping_key,omitempty"`
	PingState    string        `json:"ping_state,omitempty"`
	RTTms        *float64      `json:"rtt_ms"`
	Loss         *float64      `json:"loss"`
	LatencyLevel string        `json:"latency_level"`
	// Probed: the entry is a player-ping target (V1 dedupe kept it).
	Probed bool `json:"probed"`

	// boundDevice / boundPort: the stable identity of the seat port that
	// confirmed the position (persisted with the seat binding).
	boundDevice, boundPort string
	// keepBinding: the confirmed binding in force stays unchanged (port
	// replaced under the same name and ifIndex).
	keepBinding bool
}

// posInput is the seat evidence context of one entry.
type posInput struct {
	meta      SeatPortMeta
	down      bool
	arpAt     time.Time
	pin       SeatPortMeta
	hasPin    bool
	pinsUnav  bool
	seatPorts map[string]bool // device#ifIndex of every seat port
}

// LocationRef is one classified FDB location of an entry's MAC.
type LocationRef struct {
	Device  string `json:"device"`
	IfIndex int    `json:"if_index"`
	OnSeat  bool   `json:"on_seat_port"`
	Level   string `json:"level"`
	Role    string `json:"port_role"`
}

// Seat is one stage seat.
type Seat struct {
	Team    int         `json:"team"`
	Seat    int         `json:"seat"`
	Status  string      `json:"status"`
	Port    *SeatPort   `json:"seat_port,omitempty"`
	Entries []SeatEntry `json:"entries"`
}

// Team is one team with its seats.
type Team struct {
	Team   int            `json:"team"`
	Seats  []Seat         `json:"seats"`
	Counts map[string]int `json:"counts"`
}

// View is the published player / tournament data of one Workspace.
type View struct {
	Layout   Layout         `json:"layout"`
	Order    []int          `json:"team_order"`
	Rows     [][]int        `json:"rows"`
	Teams    []Team         `json:"teams"`
	Extra    []Seat         `json:"unplaced_seats"`
	Counts   map[string]int `json:"counts"`
	Warnings []string       `json:"warnings,omitempty"`
	// Discovery is how seats are found: "static" (configured entries) or
	// "arp_fdb" (V1 parity, B3-R04: seat ports by ifAlias "team X-Y",
	// addresses by SNMP ARP, MACs by FDB on the seat port), or
	// "arp_fdb_wireless" (plus wireless seats by a known seat MAC in ARP).
	Discovery string `json:"discovery"`
	FDBErrors int    `json:"fdb_errors"`
}

// Targets returns the player-ping targets of a configuration (V1 dedupe:
// static entries only, first wins).
func Targets(c Config) []ping.Target {
	return TargetsFromEntries(c.Static)
}

// TargetsFromEntries converts ordered entry slices (static, wired, wireless)
// into deduplicated player-ping targets. Never emits AP targets.
func TargetsFromEntries(groups ...[]Entry) []ping.Target {
	kept, _ := Dedupe(groups...)
	out := make([]ping.Target, 0, len(kept))
	for _, e := range kept {
		out = append(out, ping.Target{Key: infra.PlayerPingJob + "|" + e.Address, Job: infra.PlayerPingJob, Category: ping.CategoryPlayer,
			Group: ping.GroupPlayer, Name: "T" + strconv.Itoa(e.Team) + "-S" + strconv.Itoa(e.Seat), Address: e.Address,
			Origin: ping.OriginPlayer, Team: e.Team, Seat: e.Seat, Network: e.Network, Scope: "ok"})
	}
	return out
}

// Build computes the seat view. results are the Workspace's published Ping
// results (player-ping only are used); fdb may be nil (positions unknown).
func Build(ctx context.Context, ws string, c Config, results []ping.Result, fdb FDBLookup, now time.Time) View {
	return BuildWithDiscovery(ctx, ws, c, DiscoverResult{
		Static:    c.Static,
		MACs:      c.MACs,
		SeatPorts: c.SeatPorts,
		Discovery: "static_only",
		Warnings:  c.Warnings,
	}, results, fdb, now)
}

// BuildWithDiscovery computes the seat view using combined static, wired ARP+FDB,
// and wireless ARP-MAC discovery inputs.
func BuildWithDiscovery(ctx context.Context, ws string, c Config, disc DiscoverResult, results []ping.Result, fdb FDBLookup, now time.Time) View {
	discovery := disc.Discovery
	if discovery == "" {
		discovery = "static_only"
	}
	v := View{Layout: c.Layout, Order: c.Order, Rows: c.Rows, Counts: map[string]int{}, Warnings: disc.Warnings, Discovery: discovery}
	byAddr := map[string]ping.Result{}
	for _, r := range results {
		if r.Job == infra.PlayerPingJob {
			if r.Expired(now) {
				r.State = ping.StateExpired
			}
			byAddr[r.Address] = r
		}
	}
	kept, dropped := Dedupe(disc.Static, disc.Wired, disc.Wireless)
	var entries []SeatEntry
	for _, e := range kept {
		if why, occ := disc.Occupied[e.Address]; occ {
			entries = append(entries, SeatEntry{Entry: e, Status: StatusStale, Reasons: []string{"player_target_" + why},
				Position: PositionUnknown, LatencyLevel: "unknown"})
			continue
		}
		entries = append(entries, SeatEntry{Entry: e, Probed: true})
	}
	for _, e := range dropped {
		se := SeatEntry{Entry: e, Status: StatusDuplicateIP, Position: PositionUnknown, LatencyLevel: "unknown"}
		// Dropped by IP or by seat+network: name the actual duplicate.
		ipTaken := false
		for _, k := range kept {
			ipTaken = ipTaken || k.Address == e.Address
		}
		if ipTaken {
			se.Reasons = []string{"ip_already_assigned"}
		} else {
			se.Reasons = []string{"seat_network_already_assigned"}
		}
		entries = append(entries, se)
	}
	macs := disc.MACs
	if macs == nil {
		macs = c.MACs
	}
	seatPorts := disc.SeatPorts
	if seatPorts == nil {
		seatPorts = c.SeatPorts
	}
	// MAC duplicates: the same MAC bound to several probed entries (excluding
	// wired+wireless entries belonging to the exact same (team, seat)).
	macSeats := map[string]map[SeatKey]bool{}
	for i := range entries {
		if a, err := netip.ParseAddr(entries[i].Address); err == nil {
			entries[i].MAC = macs[a]
		}
		if entries[i].Probed && entries[i].MAC != "" {
			if macSeats[entries[i].MAC] == nil {
				macSeats[entries[i].MAC] = map[SeatKey]bool{}
			}
			macSeats[entries[i].MAC][SeatKey{entries[i].Team, entries[i].Seat}] = true
		}
	}
	pol := inventory.FDBEvidencePolicy{FDBIDs: c.FDBIDs, MaxAge: c.FDBMaxAge}
	seatPortSet := make(map[string]bool, len(seatPorts))
	for _, sp := range seatPorts {
		seatPortSet[sp.Device+"#"+strconv.Itoa(sp.IfIndex)] = true
	}
	for i := range entries {
		se := &entries[i]
		if !se.Probed {
			continue
		}
		sk := SeatKey{se.Team, se.Seat}
		sp, hasPort := seatPorts[sk]
		pin, hasPin := disc.Pins[sk]
		in := posInput{meta: disc.SeatPortMeta[sk], down: disc.DownPorts[sk], arpAt: disc.ARPObservedAt[se.Address],
			pin: pin, hasPin: hasPin && se.Network == NetworkWired, pinsUnav: disc.PinsUnavailable, seatPorts: seatPortSet}
		se.position(ctx, ws, sp, hasPort, in, fdb, pol, now, &v)
		se.health(byAddr[se.Address], byAddr)
		switch {
		case se.MAC != "" && len(macSeats[se.MAC]) > 1:
			se.Status, se.Reasons = StatusDuplicateMAC, append(se.Reasons, "mac_bound_to_several_entries")
		case se.Position == PositionConflict:
			se.Status = StatusPositionConflict
		case se.Status == StatusOnline && (se.Position == PositionSuspected || se.Position == PositionUnknown):
			se.Status = StatusDiscoveredUnconfirmed
		}
	}
	sortEntries2(entries)
	seats := map[SeatKey]*Seat{}
	for _, e := range entries {
		k := SeatKey{e.Team, e.Seat}
		s := seats[k]
		if s == nil {
			s = &Seat{Team: e.Team, Seat: e.Seat}
			seats[k] = s
		}
		s.Entries = append(s.Entries, e)
	}
	for k, sp := range seatPorts {
		if seats[k] == nil {
			seats[k] = &Seat{Team: k.Team, Seat: k.Seat}
		}
		p := sp
		seats[k].Port = &p
	}
	inLayout := map[int]bool{}
	for _, t := range c.Layout.Teams {
		inLayout[t] = true
		team := Team{Team: t, Counts: map[string]int{}}
		for n := 1; n <= c.Layout.TeamSize; n++ {
			k := SeatKey{t, n}
			s := seats[k]
			if s == nil {
				s = &Seat{Team: t, Seat: n}
			}
			s.finish()
			team.Seats = append(team.Seats, *s)
			team.Counts[s.Status]++
			v.Counts[s.Status]++
			delete(seats, k)
		}
		v.Teams = append(v.Teams, team)
	}
	// Seats outside the layout (other teams or seat numbers) are reported,
	// never dropped or silently mapped onto the stage.
	for _, s := range seats {
		s.finish()
		v.Extra = append(v.Extra, *s)
	}
	sort.Slice(v.Extra, func(i, j int) bool {
		if v.Extra[i].Team != v.Extra[j].Team {
			return v.Extra[i].Team < v.Extra[j].Team
		}
		return v.Extra[i].Seat < v.Extra[j].Seat
	})
	if v.Extra == nil {
		v.Extra = []Seat{}
	}
	return v
}

func sortEntries2(es []SeatEntry) {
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

// finish sets the seat status: an alert of any entry (duplicate, conflict)
// wins; otherwise the best entry like V1 dedupePlayersBySeat (online first,
// then lower latency).
func (s *Seat) finish() {
	if s.Entries == nil {
		s.Entries = []SeatEntry{}
	}
	if len(s.Entries) == 0 {
		s.Status = StatusNotConfigured
		if s.Port != nil {
			s.Status = StatusNotDiscovered
		}
		return
	}
	best := -1
	for i, e := range s.Entries {
		if statusRank[e.Status] <= statusRank[StatusPositionConflict] {
			if best < 0 || statusRank[e.Status] < statusRank[s.Entries[best].Status] || statusRank[s.Entries[best].Status] > statusRank[StatusPositionConflict] {
				best = i
			}
		}
	}
	if best >= 0 {
		s.Status = s.Entries[best].Status
		return
	}
	for i, e := range s.Entries {
		if best < 0 || better(e, s.Entries[best]) {
			best = i
		}
	}
	s.Status = s.Entries[best].Status
}

func healthy(e SeatEntry) bool {
	return e.Status == StatusOnline || e.Status == StatusDiscoveredUnconfirmed || e.Status == StatusLatency
}

func better(a, b SeatEntry) bool {
	if healthy(a) != healthy(b) {
		return healthy(a)
	}
	if a.RTTms != nil && b.RTTms != nil && *a.RTTms != *b.RTTms {
		return *a.RTTms < *b.RTTms
	}
	if (a.RTTms != nil) != (b.RTTms != nil) {
		return a.RTTms != nil
	}
	return statusRank[a.Status] > statusRank[b.Status]
}

// health maps the Ping result of the entry's address (V2 ping semantics:
// failures, loss and stale data are separate; latency levels are V1's).
func (se *SeatEntry) health(r ping.Result, _ map[string]ping.Result) {
	se.LatencyLevel = "unknown"
	if r.Key == "" {
		se.Status, se.Reasons = StatusStale, append(se.Reasons, "no_ping_result")
		return
	}
	se.PingKey, se.PingState, se.RTTms, se.Loss = r.Key, r.State, r.RTTms, r.Loss
	if r.Scope != "ok" {
		se.Status, se.Reasons = StatusStale, append(se.Reasons, r.Scope)
		return
	}
	switch r.State {
	case "down":
		se.Status, se.LatencyLevel = StatusOffline, "offline"
		return
	case "stale", "unknown", ping.StateExpired:
		se.Status, se.Reasons = StatusStale, append(se.Reasons, "ping_"+r.State)
		return
	}
	if r.RTTms != nil {
		switch {
		case *r.RTTms >= LatencyBadMs:
			se.LatencyLevel = "bad"
		case *r.RTTms >= LatencyWarnMs:
			se.LatencyLevel = "warn"
		default:
			se.LatencyLevel = "good"
		}
	}
	switch {
	case r.Loss != nil && *r.Loss > 0:
		se.Status = StatusLoss
	case se.LatencyLevel == "bad":
		se.Status = StatusLatency
	default:
		se.Status = StatusOnline
	}
}

// position checks the entry's seat with every classified FDB location of
// its MAC: confirmed only when the MAC is confirmed on the seat's edge port
// (stable DeviceID/PortID equal to the collected seat port's, observed
// within EvidenceSkewMax of the ARP observation) and on no other edge
// port, with no weak evidence on another seat port, the seat link not
// known down, and no confirmed binding in force on another port identity;
// LAG, uplink and shared (trunk) ports are never a seat.
func (se *SeatEntry) position(ctx context.Context, ws string, sp SeatPort, hasPort bool, in posInput, fdb FDBLookup, pol inventory.FDBEvidencePolicy, now time.Time, v *View) {
	switch {
	case se.MAC == "":
		se.Position, se.PositionReasons = PositionDeclared, []string{"no_mac_binding"}
		return
	case !hasPort && se.Source != "wireless_scan":
		se.Position, se.PositionReasons = PositionDeclared, []string{"no_seat_port"}
		return
	case fdb == nil:
		if se.Source == "wireless_scan" {
			se.Position, se.PositionReasons = PositionDeclared, []string{"wireless_mac_matched"}
			return
		}
		se.Position, se.PositionReasons = PositionUnknown, []string{"fdb_unavailable"}
		return
	}
	locs, err := fdb.LookupFDBEvidence(ctx, ws, se.MAC, pol, now)
	if err != nil {
		v.FDBErrors++
		if se.Source == "wireless_scan" {
			se.Position, se.PositionReasons = PositionDeclared, []string{"wireless_mac_matched"}
			return
		}
		se.Position, se.PositionReasons = PositionUnknown, []string{"fdb_lookup_failed"}
		return
	}
	var onSeat, elsewhere, suspectSeat, nonEdge, otherSeatWeak int
	var weak []string
	var idDev, idPort string
	seatKey := sp.Device + "#" + strconv.Itoa(sp.IfIndex)
	for _, l := range locs {
		on := hasPort && l.Address == sp.Device && l.IfIndex == sp.IfIndex
		ref := LocationRef{Device: l.Address, IfIndex: l.IfIndex, OnSeat: on, Level: l.Evidence.Level, Role: l.Evidence.PortRole}
		se.Evidence = append(se.Evidence, ref)
		pk := l.Address + "#" + strconv.Itoa(l.IfIndex)
		switch {
		case on && in.down:
			weak = append(weak, "seat_port_link_down")
		case ref.Level == inventory.FDBConfirmed && ref.OnSeat:
			switch {
			case !l.PortMapped || l.DeviceID == "" || l.PortID == "":
				suspectSeat++
				weak = append(weak, "seat_port_identity_unknown")
			case in.meta.PortID != "" && (in.meta.DeviceID != l.DeviceID || in.meta.PortID != l.PortID):
				suspectSeat++
				weak = append(weak, "seat_port_identity_mismatch")
			case !in.arpAt.IsZero() && absDur(l.ObservedAt.Sub(in.arpAt)) > EvidenceSkewMax:
				suspectSeat++
				weak = append(weak, "observation_time_skew")
			default:
				onSeat++
				idDev, idPort = l.DeviceID, l.PortID
			}
		case ref.Level == inventory.FDBConfirmed:
			elsewhere++
		case ref.Level == inventory.FDBSuspected && ref.OnSeat:
			suspectSeat++
		case ref.Level == inventory.FDBSuspected:
			nonEdge++
			if in.seatPorts[pk] && pk != seatKey {
				otherSeatWeak++
			}
		}
	}
	switch {
	case elsewhere > 0:
		se.Position, se.PositionReasons = PositionConflict, []string{"mac_confirmed_on_other_edge_port"}
	case se.Source == "wireless_scan":
		se.Position, se.PositionReasons = PositionDeclared, []string{"wireless_mac_matched"}
	case onSeat > 0 && otherSeatWeak > 0:
		se.Position, se.PositionReasons = PositionSuspected, []string{"conflicting_evidence_on_other_seat_port"}
	case onSeat > 0 && in.pinsUnav:
		se.Position, se.PositionReasons = PositionSuspected, []string{"seat_binding_unverified"}
	case onSeat > 0 && in.hasPin && (in.pin.DeviceID != idDev || in.pin.PortID != idPort):
		// Same seat, another physical port: the confirmed binding stays
		// until the player leaves the seat; never silently rebound.
		se.Position, se.PositionReasons = PositionSuspected, []string{"seat_port_replaced"}
		se.keepBinding = true
	case onSeat > 0:
		se.Position = PositionConfirmed
		se.boundDevice, se.boundPort = idDev, idPort
	case suspectSeat > 0:
		se.Position, se.PositionReasons = PositionSuspected, append([]string{"weak_evidence_on_seat_port"}, uniq(weak)...)
	case len(weak) > 0:
		se.Position, se.PositionReasons = PositionUnknown, uniq(weak)
	case nonEdge > 0:
		se.Position, se.PositionReasons = PositionUnknown, []string{"only_non_edge_locations"}
	case len(locs) > 0:
		se.Position, se.PositionReasons = PositionUnknown, []string{"no_current_evidence"}
	default:
		se.Position, se.PositionReasons = PositionUnknown, []string{"mac_not_learned"}
	}
}

func uniq(xs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
