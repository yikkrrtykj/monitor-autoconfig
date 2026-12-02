package infra

import (
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Line origins.
const (
	OriginManualFixed  = "manual_fixed" // metric_target + metric_ifindex configured
	OriginDiscovered   = "discovered"   // found by WAN discovery
	OriginBoth         = "manual_fixed+discovered"
	OriginManualNoBind = "manual_unbound" // a configured name with no trusted interface identity
)

// Line states.
const (
	LineCurrent    = "current"
	LineStale      = "stale"      // last known good: the latest discovery of its target is incomplete, failed or too old
	LineHistorical = "historical" // ended: removed, port changed, device replaced
	LineUnbound    = "unbound"    // no target + ifIndex: traffic cannot be attributed
)

// Generation semantics (B2-R03). A line's Generation starts at 1 when its
// key first appears and increases on every change of its trusted
// (DeviceID, PortID) binding, including none -> confirmed (binding
// gained), confirmed -> another device or port (changed) and confirmed
// -> none (binding lost). The ended generation goes to History with the
// reason; traffic is attributed to a generation only from its ValidFrom
// and, sample by sample, to the B0 binding segments (binding.go).

// Line observation roles (HA dedup).
const (
	ObservationLogical = "logical" // the VIP / single unit: counted in WAN totals
	ObservationMember  = "member"  // an HA physical member's view of a WAN: never summed
)

// Capacity is the trusted capacity of one line per direction.
type Capacity struct {
	DownBps *float64 `json:"down_bps"`
	UpBps   *float64 `json:"up_bps"`
	Source  string   `json:"source,omitempty"`
	// State: configured, unknown (none or one direction missing), conflict
	// (two configured values disagree), untrusted (wildcard default).
	State string `json:"state"`
}

// Line is one ISP / WAN line of the inventory. ID (metric_target +
// metric_ifindex) is the external, language-neutral key (V1 canonical);
// Generation increases when the same key starts to mean another port or
// device, and ValidFrom is when the current generation started: traffic is
// attributed to a generation only from ValidFrom on.
type Line struct {
	ID               string   `json:"id"`
	Generation       int      `json:"generation"`
	Name             string   `json:"name"`
	MetricName       string   `json:"metric_name,omitempty"`
	MetricTarget     string   `json:"metric_target,omitempty"`
	MetricIfIndex    int      `json:"metric_ifindex,omitempty"`
	DeviceID         string   `json:"device_id,omitempty"`
	PortID           string   `json:"port_id,omitempty"`
	Gateway          string   `json:"gateway,omitempty"`
	GatewayEvidence  string   `json:"gateway_evidence"`
	WANIP            string   `json:"wan_ip,omitempty"`
	Origin           string   `json:"origin"`
	Evidence         string   `json:"evidence,omitempty"`
	MetadataConflict bool     `json:"metadata_conflict,omitempty"`
	Conflicts        []string `json:"conflicts,omitempty"`
	Role             string   `json:"role"`
	Order            int      `json:"order"`
	Observation      string   `json:"observation"`
	DuplicateOf      string   `json:"duplicate_of,omitempty"`
	Capacity         Capacity `json:"capacity"`
	State            string   `json:"state"`
	StateReason      string   `json:"state_reason,omitempty"`
	ValidFrom        string   `json:"valid_from,omitempty"`
	ValidTo          string   `json:"valid_to,omitempty"`
	// Ambiguous is set when two logical lines share one WAN IP without
	// cluster or line evidence telling whether they are one exit: neither
	// is counted and the WAN total is not complete (no first-wins).
	Ambiguous bool `json:"ambiguous,omitempty"`
}

// Counted reports whether the line takes part in WAN totals.
func (l Line) Counted() bool {
	return l.State != LineHistorical && l.State != LineUnbound && l.Observation == ObservationLogical && l.DuplicateOf == "" && !l.Ambiguous
}

// Discovery is one WAN discovery run of one target (B1 collector, wan
// capability). Ports maps ifIndex to the stable Port ID in the device's
// current boot epoch when the device is confirmed (B1 attribution);
// DeviceID is empty when it is not.
type Discovery struct {
	Target   string
	At       time.Time
	Complete bool
	Error    string
	Lines    []DiscoveredLine
	DeviceID string
	Ports    map[int]string
	// Confirmed is true only when the run's identity was accepted by this
	// run's intake (created, attached, refreshed, or a low-write refresh
	// applied). An isolated, late or failed identity leaves the run
	// unconfirmed: its lines are kept apart (TargetDiscovery.Unconfirmed)
	// and never become trusted WAN lines. Reason says why.
	Confirmed bool
	Reason    string
}

// TargetDiscovery is the persisted discovery state of one target.
type TargetDiscovery struct {
	Target string `json:"target"`
	// Status: ok, partial (LKG kept), error (no LKG), never.
	Status      string `json:"status"`
	LastAttempt string `json:"last_attempt,omitempty"`
	LastSuccess string `json:"last_success,omitempty"`
	Error       string `json:"error,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
	// Lines is the last complete discovery (last known good).
	Lines []DiscoveredLine `json:"lines"`
	Ports map[int]string   `json:"ports,omitempty"`
	// Unconfirmed is the newest complete run whose identity was not
	// accepted (shown, never counted), with its time and reason.
	Unconfirmed       []DiscoveredLine `json:"unconfirmed_lines,omitempty"`
	UnconfirmedAt     string           `json:"unconfirmed_at,omitempty"`
	UnconfirmedReason string           `json:"unconfirmed_reason,omitempty"`
	// Rejected counts reports not newer than LastAttempt (late or
	// replayed): they never move the watermarks back.
	Rejected int `json:"rejected_reports,omitempty"`
}

// Inventory is the ISP inventory of a Workspace.
type Inventory struct {
	Lines      []Line            `json:"lines"`
	History    []Line            `json:"history"`
	Discovery  []TargetDiscovery `json:"discovery"`
	Generation int64             `json:"generation"`
}

// historyLimit bounds ended lines kept in the inventory document.
const historyLimit = 64

// ApplyDiscovery folds one discovery run into the per-target state: a
// complete, confirmed run replaces the target's last known good lines; a
// complete unconfirmed run is kept apart; an incomplete or failed run
// keeps them (and their true last success) and only records the attempt.
// A first failure never creates an empty inventory. A run not newer than
// the target's LastAttempt is rejected (counted): LastAttempt and
// LastSuccess never move backwards. ok reports whether it was applied.
func ApplyDiscovery(inv Inventory, d Discovery) (Inventory, bool) {
	out := inv
	out.Discovery = append([]TargetDiscovery(nil), inv.Discovery...)
	idx := -1
	for i, td := range out.Discovery {
		if td.Target == d.Target {
			idx = i
		}
	}
	if idx < 0 {
		out.Discovery = append(out.Discovery, TargetDiscovery{Target: d.Target, Status: "never", Lines: []DiscoveredLine{}})
		idx = len(out.Discovery) - 1
	}
	td := out.Discovery[idx]
	if last, err := timefmt.Parse(td.LastAttempt); err == nil && td.LastAttempt != "" && !d.At.After(last) {
		td.Rejected++
		out.Discovery[idx] = td
		return out, false
	}
	td.LastAttempt = timefmt.Format(d.At)
	switch {
	case d.Complete && d.Error == "" && d.Confirmed:
		td.Status, td.Error, td.LastSuccess = "ok", "", timefmt.Format(d.At)
		td.Lines = append([]DiscoveredLine{}, d.Lines...)
		td.DeviceID, td.Ports = d.DeviceID, d.Ports
		td.Unconfirmed, td.UnconfirmedAt, td.UnconfirmedReason = nil, "", ""
	case d.Complete && d.Error == "":
		reason := d.Reason
		if reason == "" {
			reason = "identity_not_accepted"
		}
		td.Unconfirmed = append([]DiscoveredLine{}, d.Lines...)
		td.UnconfirmedAt, td.UnconfirmedReason = timefmt.Format(d.At), reason
		td.Error = reason
		if td.LastSuccess == "" {
			td.Status = "unconfirmed"
		} else {
			td.Status = "partial"
		}
	default:
		td.Error = d.Error
		if td.Error == "" {
			td.Error = "discovery_incomplete"
		}
		if td.LastSuccess == "" {
			td.Status = "error"
		} else {
			td.Status = "partial"
		}
	}
	out.Discovery[idx] = td
	sort.Slice(out.Discovery, func(i, j int) bool { return out.Discovery[i].Target < out.Discovery[j].Target })
	return out, true
}

// Reconcile builds the current lines from the configuration and the
// per-target discovery state. Identity is frozen on metric_target +
// metric_ifindex and the stable port behind it: when the same key comes
// to mean another port (module swap, ifIndex reuse) or another device
// (replacement), the old generation ends and a new one starts at now —
// its history is never stitched to the old one. Names never decide
// identity.
func Reconcile(cfg Config, inv Inventory, now time.Time) Inventory {
	return ReconcileWith(cfg, inv, nil, now)
}

// ReconcileWith is Reconcile with the trusted bindings of manual fixed
// lines (line ID -> current segment, from the B0 binding history): a
// manual line carries the device and port its target and ifIndex are
// bound to, and a change of that binding starts a new generation like a
// discovered one. A manual line with no binding has none (its traffic is
// not attributed).
func ReconcileWith(cfg Config, inv Inventory, resolved map[string]Seg, now time.Time) Inventory {
	stamp := timefmt.Format(now)
	prev := map[string]Line{}
	for _, l := range inv.Lines {
		prev[l.ID] = l
	}
	units := map[string]bool{}
	if cfg.Firewall != nil {
		for _, u := range cfg.Firewall.Units {
			units[u.Address] = true
		}
	}
	targets := map[string]bool{}
	for _, t := range cfg.ISP.DiscoveryTargets {
		targets[t] = true
	}
	var lines []Line
	byID := map[string]int{}
	add := func(l Line) {
		if i, ok := byID[l.ID]; ok {
			lines[i] = mergeLine(lines[i], l)
			return
		}
		byID[l.ID] = len(lines)
		lines = append(lines, l)
	}
	for _, td := range inv.Discovery {
		if !cfg.ISP.AutoDiscovery || !targets[td.Target] || td.LastSuccess == "" {
			continue
		}
		state, reason := LineCurrent, ""
		last, _ := timefmt.Parse(td.LastSuccess)
		switch {
		case td.Status == "partial":
			state, reason = LineStale, "discovery_incomplete"
		case now.Sub(last) > cfg.ISP.DiscoveryMaxAge:
			state, reason = LineStale, "discovery_too_old"
		}
		for _, d := range td.Lines {
			l := Line{ID: lineID(d.MetricTarget, d.MetricIfIndex), Name: d.Name, MetricName: d.MetricName, MetricTarget: d.MetricTarget,
				MetricIfIndex: d.MetricIfIndex, Gateway: d.Gateway, GatewayEvidence: d.GatewayEvidence, WANIP: d.WANIP,
				Origin: OriginDiscovered, Evidence: d.Evidence, MetadataConflict: d.MetadataConflict, Role: "independent",
				State: state, StateReason: reason, DeviceID: td.DeviceID, PortID: td.Ports[d.MetricIfIndex]}
			add(l)
		}
	}
	for i, m := range cfg.ISP.Lines {
		role := m.Role
		if role == "" {
			role = "independent"
		}
		if m.MetricTarget == "" {
			continue // metadata only: bound through discovery (ManualMetadata)
		}
		l := Line{ID: lineID(m.MetricTarget, m.MetricIfIndex), Name: m.Name, MetricName: m.Name, MetricTarget: m.MetricTarget,
			MetricIfIndex: m.MetricIfIndex, Gateway: m.Gateway, GatewayEvidence: GatewayConfigured, WANIP: m.WANIP,
			Origin: OriginManualFixed, Role: role, Order: m.Order, State: LineCurrent}
		if seg, ok := resolved[l.ID]; ok {
			l.DeviceID, l.PortID = seg.DeviceID, seg.PortID
		}
		if m.Gateway == "" {
			l.GatewayEvidence = GatewayNone
		}
		if l.Order == 0 {
			l.Order = i + 1
		}
		add(l)
	}
	// Manual metadata that bound no discovered line stays visible as an
	// unbound line: its traffic cannot be attributed (V1 queried by label
	// name here; V2 never matches series by a display name).
	bound := map[string]bool{}
	for _, l := range lines {
		bound[fold(l.Name)] = true
	}
	for i, m := range cfg.ISP.Lines {
		if m.MetricTarget != "" || bound[fold(m.Name)] {
			continue
		}
		role := m.Role
		if role == "" {
			role = "independent"
		}
		order := m.Order
		if order == 0 {
			order = i + 1
		}
		add(Line{ID: "manual:" + m.Name, Name: m.Name, Origin: OriginManualNoBind, Role: role, Order: order, WANIP: m.WANIP,
			Gateway: m.Gateway, GatewayEvidence: GatewayConfigured, State: LineUnbound, StateReason: "no_trusted_interface_identity"})
	}
	// Roles and order from manual metadata bound by name.
	for i := range lines {
		for j, m := range cfg.ISP.Lines {
			if m.MetricTarget == "" && fold(m.Name) == fold(lines[i].Name) && lines[i].Origin == OriginDiscovered {
				if m.Role != "" {
					lines[i].Role = m.Role
				}
				lines[i].Order = m.Order
				if lines[i].Order == 0 {
					lines[i].Order = j + 1
				}
			}
		}
	}
	// HA dedup: a line seen through a configured physical member is an
	// observation of the member, never a second WAN (cluster evidence:
	// the configured units); a member line with the WAN IP of a logical
	// line is that line's member view. Two logical lines sharing one WAN
	// IP have no evidence that they are one exit: both are ambiguous and
	// neither is counted (no first-wins that would hide another exit).
	logicalByIP := map[string][]int{}
	for i := range lines {
		lines[i].Observation = ObservationLogical
		if units[lines[i].MetricTarget] {
			lines[i].Observation = ObservationMember
		} else if lines[i].WANIP != "" && lines[i].State != LineUnbound {
			logicalByIP[lines[i].WANIP] = append(logicalByIP[lines[i].WANIP], i)
		}
	}
	for i := range lines {
		l := &lines[i]
		if l.WANIP == "" || l.State == LineUnbound {
			continue
		}
		same := logicalByIP[l.WANIP]
		switch {
		case l.Observation == ObservationMember && len(same) == 1:
			l.DuplicateOf = lines[same[0]].ID
		case l.Observation == ObservationLogical && len(same) > 1:
			l.Ambiguous = true
			l.Conflicts = append(l.Conflicts, "wan_ip_shared_by_lines")
		}
	}
	// Generations: any change of the trusted (device, port) binding of a
	// key, including gaining or losing it, starts a new generation.
	var history []Line
	for i := range lines {
		l := &lines[i]
		p, ok := prev[l.ID]
		switch {
		case !ok:
			l.Generation, l.ValidFrom = 1, stamp
		case p.PortID != l.PortID || p.DeviceID != l.DeviceID:
			ended := p
			ended.State, ended.ValidTo = LineHistorical, stamp
			switch {
			case p.DeviceID == "" && p.PortID == "":
				ended.StateReason = "binding_gained"
			case l.DeviceID == "" && l.PortID == "":
				ended.StateReason = "binding_lost"
			case p.DeviceID != l.DeviceID:
				ended.StateReason = "device_replaced"
			default:
				ended.StateReason = "port_changed"
			}
			history = append(history, ended)
			l.Generation, l.ValidFrom = p.Generation+1, stamp
		default:
			l.Generation, l.ValidFrom = p.Generation, p.ValidFrom
		}
		l.Capacity = resolveCapacity(cfg.ISP.Capacity, *l)
	}
	current := map[string]bool{}
	for _, l := range lines {
		current[l.ID] = true
	}
	for _, p := range inv.Lines {
		if !current[p.ID] && p.State != LineUnbound {
			p.State, p.ValidTo, p.StateReason = LineHistorical, stamp, "removed"
			history = append(history, p)
		}
	}
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].Order != lines[j].Order {
			if lines[i].Order == 0 || lines[j].Order == 0 {
				return lines[j].Order == 0
			}
			return lines[i].Order < lines[j].Order
		}
		return lines[i].Name < lines[j].Name
	})
	out := inv
	if lines == nil {
		lines = []Line{}
	}
	out.Lines = lines
	out.History = append(append([]Line{}, history...), inv.History...)
	if len(out.History) > historyLimit {
		out.History = out.History[:historyLimit]
	}
	return out
}

// mergeLine merges a manual fixed line into the discovered line with the
// same key: the configured name and role win; disagreeing addresses are
// conflicts, never silently overwritten.
func mergeLine(disc, manual Line) Line {
	if disc.Origin == OriginManualFixed {
		disc, manual = manual, disc
	}
	out := disc
	out.Origin = OriginBoth
	out.Name, out.Role, out.Order = manual.Name, manual.Role, manual.Order
	if manual.WANIP != "" && disc.WANIP != "" && manual.WANIP != disc.WANIP {
		out.Conflicts = append(out.Conflicts, "wan_ip_differs_from_discovery")
		out.MetadataConflict = true
	}
	if manual.Gateway != "" {
		if disc.Gateway != "" && manual.Gateway != disc.Gateway {
			out.Conflicts = append(out.Conflicts, "gateway_differs_from_discovery")
		}
		out.Gateway, out.GatewayEvidence = manual.Gateway, GatewayConfigured
	}
	return out
}

// resolveCapacity finds the configured capacity of a line by ID or exact
// (case-insensitive) name. Two matching entries that disagree are a
// conflict (Unknown); a wildcard "*" default is shown but untrusted; a
// missing direction is Unknown in that direction only. 1 Gbps is never
// assumed, and down is never copied to up.
func resolveCapacity(entries []CapacityFile, l Line) Capacity {
	var specific, wildcard []CapacityFile
	for _, e := range entries {
		switch {
		case e.ISP == "*":
			wildcard = append(wildcard, e)
		case e.ISP == l.ID || fold(strings.TrimSpace(e.ISP)) == fold(l.Name):
			specific = append(specific, e)
		}
	}
	pick := func(list []CapacityFile) (Capacity, bool) {
		var c Capacity
		for i, e := range list {
			if i == 0 {
				c = Capacity{Source: e.Source}
				if e.DownMbps != nil {
					v := *e.DownMbps * 1e6
					c.DownBps = &v
				}
				if e.UpMbps != nil {
					v := *e.UpMbps * 1e6
					c.UpBps = &v
				}
				continue
			}
			if !samePtr(c.DownBps, mbps(e.DownMbps)) || !samePtr(c.UpBps, mbps(e.UpMbps)) {
				return Capacity{State: "conflict"}, false
			}
		}
		return c, true
	}
	if len(specific) > 0 {
		c, ok := pick(specific)
		if !ok {
			return c
		}
		c.State = "configured"
		if c.DownBps == nil || c.UpBps == nil {
			c.State = "partial"
		}
		return c
	}
	if len(wildcard) > 0 {
		c, ok := pick(wildcard)
		if !ok {
			return c
		}
		c.State = "untrusted"
		return c
	}
	return Capacity{State: "unknown"}
}

func mbps(v *float64) *float64 {
	if v == nil {
		return nil
	}
	x := *v * 1e6
	return &x
}

func samePtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
