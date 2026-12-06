package infra

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// Wireless (B2-7). Two independent facts:
//   - controller: the unpoller exporter scrape (up{job="unifi"}) and the
//     AP identities it reports (unpoller_device_info{type="uap"} with
//     mac, ip, name, site_name: the labels V1 ap_placement.py and
//     network_inspector.py read from unpoller v2.15.3). No real label
//     capture exists in this repository: the contract is fixture-only and
//     UNVERIFIED. unpoller's UAP uptime is not a heartbeat (V1), so an
//     AP's controller-side state stays Unverified.
//   - AP ICMP: Blackbox infra-ap-ping (V1 job, file_sd targets) results
//     of the published targets, computed like any ICMP target.
//
// APs and players are never in the infrastructure denominator.
const (
	WirelessJob    = "unifi"
	APPingJob      = "infra-ap-ping"
	V1APTargetFile = "/etc/prometheus/targets/topology/ap-ping-targets.json"
	V1APTargetDir  = "/etc/prometheus/targets/topology"
	// APTargetMaxStale: after this long without a successful controller
	// read the held targets are expired: the published file is emptied
	// and the list is never shown as current (B2-R05).
	APTargetMaxStale = time.Hour
	// A new set losing at least half of a previous set of at least
	// MassDropMin targets is held until a second consecutive read confirms
	// it.
	MassDropMin = 10
	MaxAPs      = 4096
	apInfoAge   = 90 * time.Second
)

// CanPublish reports whether AP targets are allowed to be written to the
// controlled file_sd directory. Both PublishTargets and explicit label
// contract verification are required.
func (w Wireless) CanPublish() bool {
	return w.Enabled && w.PublishTargets && w.LabelContractVerified
}

// WirelessQueries: the AP identities of the Workspace's controller and
// sites, and the controller's scrape status (B2-R05: always scoped to the
// configured controller instance; never every unifi series).
func WirelessQueries(w Wireless) []Query {
	if !w.Enabled || w.Controller == "" || len(w.Sites) == 0 {
		return nil
	}
	var out []Query
	if sel, err := selector([]string{"unpoller_device_info"}, WirelessJob, [][3]string{equal("instance", w.Controller),
		inSet("site_name", w.Sites, false), equal("type", "uap")}, apInfoAge); err == nil {
		out = append(out, Query{Domain: "wireless", PromQL: sel})
	}
	if sel, err := selector([]string{"up"}, WirelessJob, [][3]string{equal("instance", w.Controller)}, apInfoAge); err == nil {
		out = append(out, Query{Domain: "wireless", PromQL: sel})
	}
	return out
}

// CandidateAPAddresses returns the bounded, sorted, deduplicated candidate
// AP IPv4 addresses matching w's controller, sites, freshness, MAC, and AP
// ranges so holder/scope checks cover first-seen APs before publication.
func CandidateAPAddresses(series []Series, w Wireless, now time.Time) []string {
	if !w.Enabled || w.Controller == "" || len(w.Sites) == 0 {
		return nil
	}
	var addrs []string
	for _, s := range series {
		if s.Labels["__name__"] != "unpoller_device_info" || s.Labels["job"] != WirelessJob || s.Labels["type"] != "uap" ||
			s.Labels["instance"] != w.Controller || !inStrings(w.Sites, s.Labels["site_name"]) {
			continue
		}
		if l, ok := latest(s.Samples); !ok || now.Sub(l.At) > apInfoAge {
			continue
		}
		mac := normalizeMAC(s.Labels["mac"])
		ip, err := netip.ParseAddr(s.Labels["ip"])
		if mac == "" || err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsLoopback() {
			continue
		}
		if !inRanges(w.APRanges, ip) {
			continue
		}
		addrs = append(addrs, ip.String())
	}
	addrs = uniqueStrings(addrs)
	if len(addrs) > MaxAPs {
		addrs = addrs[:MaxAPs]
	}
	return addrs
}

// APTarget is one AP ICMP target.
type APTarget struct {
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
	Name string `json:"name,omitempty"`
	Site string `json:"site,omitempty"`
}

// APTargetSet is the published AP target list with its generation.
type APTargetSet struct {
	Generation  int64      `json:"generation"`
	Targets     []APTarget `json:"targets"`
	PublishedAt string     `json:"published_at,omitempty"`
	// LastSuccess is the last controller read that produced this set.
	LastSuccess string `json:"last_success,omitempty"`
	// State: current, stale (controller read failed, previous targets
	// held), expired (held longer than APTargetMaxStale), held_mass_drop
	// (a large drop awaits confirmation), empty, scope_conflict,
	// workspace_inactive, unverified_candidate, retired.
	State string `json:"state"`
	// Excluded counts identities left out, by reason.
	Excluded    map[string]int `json:"excluded"`
	SourceError string         `json:"source_error,omitempty"`
	// PendingDrop is the digest of an unconfirmed large drop: only the
	// same target set on the next consecutive successful read confirms
	// it (a different set, or any failed read in between, does not).
	PendingDrop string `json:"pending_drop,omitempty"`
}

func cloneCounts(src map[string]int) map[string]int {
	out := make(map[string]int, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// FilterAPTargets removes targets outside w.APRanges or rejected by exclude,
// recording exclusion counts and bumping Generation when anything is removed.
func FilterAPTargets(set APTargetSet, w Wireless, exclude func(ip string) string) (APTargetSet, bool) {
	kept := make([]APTarget, 0, len(set.Targets))
	excl := cloneCounts(set.Excluded)
	removed := false
	for _, t := range set.Targets {
		ip, err := netip.ParseAddr(t.IP)
		if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsLoopback() || !inRanges(w.APRanges, ip) {
			excl["outside_ap_ranges"]++
			removed = true
			continue
		}
		if exclude != nil {
			if why := exclude(ip.String()); why != "" {
				excl[why]++
				removed = true
				continue
			}
		}
		kept = append(kept, t)
	}
	if !removed {
		return set, false
	}
	out := set
	out.Targets = kept
	out.Excluded = excl
	out.Generation = set.Generation + 1
	return out, true
}

// BuildAPTargets derives the next target set from the controller series.
// A failed read never empties a valid set (V1 published an empty list on
// failure; labelled difference); duplicates are excluded, never chosen.
//
// Only identities of the configured controller and sites with an address
// inside the Workspace's AP ranges are trusted; exclude names a reason to
// leave an address out (held by another Workspace, a gateway target).
func BuildAPTargets(prev APTargetSet, series []Series, fetchErr string, w Wireless, exclude func(ip string) string, now time.Time) APTargetSet {
	next := prev
	next.Excluded = map[string]int{}
	next.SourceError = ""
	held := func(reason string) APTargetSet {
		base := prev
		base.Excluded = map[string]int{}
		filtered, _ := FilterAPTargets(base, w, exclude)
		filtered.SourceError = reason
		filtered.PendingDrop = ""
		last := parseStamp(prev.LastSuccess)
		switch {
		case len(filtered.Targets) == 0 && prev.LastSuccess == "":
			filtered.State = "empty"
		case !last.IsZero() && now.Sub(last) > APTargetMaxStale:
			filtered.State = "expired"
		default:
			filtered.State = "stale"
		}
		return filtered
	}
	if fetchErr != "" {
		return held(fetchErr)
	}
	ups := pick(series, map[string]string{"__name__": "up", "job": WirelessJob, "instance": w.Controller})
	if len(ups) != 1 {
		return held("controller_scrape_missing")
	}
	if u, ok := latest(ups[0].Samples); !ok || u.V != 1 || now.Sub(u.At) > apInfoAge {
		return held("controller_scrape_down")
	}
	byMAC := map[string][]APTarget{}
	for _, s := range series {
		if s.Labels["__name__"] != "unpoller_device_info" || s.Labels["job"] != WirelessJob || s.Labels["type"] != "uap" ||
			s.Labels["instance"] != w.Controller || !inStrings(w.Sites, s.Labels["site_name"]) {
			continue
		}
		if l, ok := latest(s.Samples); !ok || now.Sub(l.At) > apInfoAge {
			next.Excluded["stale_identity"]++
			continue
		}
		mac := normalizeMAC(s.Labels["mac"])
		ip, err := netip.ParseAddr(s.Labels["ip"])
		if mac == "" || err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsLoopback() {
			next.Excluded["invalid_identity"]++
			continue
		}
		if !inRanges(w.APRanges, ip) {
			next.Excluded["outside_ap_ranges"]++
			continue
		}
		if exclude != nil {
			if why := exclude(ip.String()); why != "" {
				next.Excluded[why]++
				continue
			}
		}
		byMAC[mac] = append(byMAC[mac], APTarget{MAC: mac, IP: ip.String(), Name: s.Labels["name"], Site: s.Labels["site_name"]})
	}
	byIP := map[string][]string{}
	var cand []APTarget
	for mac, ts := range byMAC {
		ips := map[string]bool{}
		sites := map[string]bool{}
		for _, t := range ts {
			ips[t.IP] = true
			sites[t.Site] = true
		}
		if len(ips) > 1 {
			next.Excluded["mac_with_several_ips"]++
			continue
		}
		if len(sites) > 1 {
			next.Excluded["ap_in_several_sites"]++
			continue
		}
		cand = append(cand, ts[0])
		byIP[ts[0].IP] = append(byIP[ts[0].IP], mac)
	}
	var targets []APTarget
	for _, t := range cand {
		if len(byIP[t.IP]) > 1 {
			next.Excluded["ip_shared_by_macs"]++
			continue
		}
		targets = append(targets, t)
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].MAC < targets[j].MAC })
	if len(targets) > MaxAPs {
		next.Excluded["over_limit"] += len(targets) - MaxAPs
		targets = targets[:MaxAPs]
	}
	if targets == nil {
		targets = []APTarget{}
	}
	if n := len(prev.Targets); n >= MassDropMin && len(targets)*2 <= n && prev.PendingDrop != digest(targets) {
		// First sight of this large drop: hold the previous set, still
		// stripping any target that is now conflicting or out of range.
		base := prev
		base.Excluded = cloneCounts(next.Excluded)
		filtered, _ := FilterAPTargets(base, w, exclude)
		filtered.State, filtered.PendingDrop = "held_mass_drop", digest(targets)
		filtered.SourceError = ""
		return filtered
	}
	next.PendingDrop = ""
	next.LastSuccess = stamp(now)
	next.State = "current"
	if len(targets) == 0 {
		next.State = "empty"
	}
	if !sameTargets(prev.Targets, targets) {
		next.Generation = prev.Generation + 1
		next.Targets = targets
	}
	if next.Targets == nil {
		next.Targets = []APTarget{}
	}
	return next
}

func inRanges(rs []netip.Prefix, ip netip.Addr) bool {
	for _, r := range rs {
		if r.Contains(ip) {
			return true
		}
	}
	return false
}

// digest identifies a target set (sorted MAC / IP pairs).
func digest(ts []APTarget) string {
	h := sha256.New()
	for _, t := range ts {
		h.Write([]byte(t.MAC + "|" + t.IP + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func normalizeMAC(s string) string {
	h := strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
			return r
		case r >= 'A' && r <= 'F':
			return r + 32
		case r == ':' || r == '-' || r == '.':
			return -1
		}
		return 'x'
	}, s)
	if len(h) != 12 || strings.ContainsRune(h, 'x') || h == "000000000000" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < 12; i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(h[i : i+2])
	}
	return b.String()
}

func sameTargets(a, b []APTarget) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].MAC != b[i].MAC || a[i].IP != b[i].IP {
			return false
		}
	}
	return true
}

// FileSD renders the file_sd document: one group per AP, display_name the
// address (V1 shape, so the existing infra-ap-ping job scrapes it with no
// new job).
func FileSD(set APTargetSet) ([]byte, error) {
	type group struct {
		Targets []string          `json:"targets"`
		Labels  map[string]string `json:"labels"`
	}
	groups := make([]group, 0, len(set.Targets))
	for _, t := range set.Targets {
		groups = append(groups, group{Targets: []string{t.IP}, Labels: map[string]string{"display_name": t.IP}})
	}
	return json.Marshal(groups)
}

// WirelessSummary is the wireless domain of a snapshot.
type WirelessSummary struct {
	State      string `json:"state"` // ready, unconfigured, error
	Contract   string `json:"label_contract"`
	Controller struct {
		Scrape      string `json:"scrape"` // up, down, unknown
		APsReported int    `json:"aps_reported"`
		// APState is Unverified: unpoller UAP uptime is not a heartbeat.
		APState string `json:"ap_state"`
	} `json:"controller"`
	Targets APTargetSet `json:"targets"`
	// AP ICMP of the published targets (independent of the controller).
	ICMP struct {
		Total   int `json:"total"`
		Up      int `json:"up"`
		Down    int `json:"down"`
		Lossy   int `json:"lossy"`
		Unknown int `json:"unknown"`
		Stale   int `json:"stale"`
	} `json:"icmp"`
	Anomalies []string `json:"anomalies"`
}

// ComputeWireless summarises the controller and AP ICMP. icmp are the
// ComputeGateways results of the AP targets.
func ComputeWireless(enabled bool, set APTargetSet, series []Series, fetchErr string, icmp []GatewayResult, now time.Time) WirelessSummary {
	var w WirelessSummary
	w.Anomalies = []string{}
	w.Contract = "fixture_only_unverified"
	if !enabled {
		w.State = "unconfigured"
		w.Targets = APTargetSet{State: "empty", Targets: []APTarget{}, Excluded: map[string]int{}}
		return w
	}
	w.State = "ready"
	w.Controller.APState = "unverified"
	w.Controller.Scrape = "unknown"
	if fetchErr != "" {
		w.State = "error"
	} else if ups := pick(series, map[string]string{"__name__": "up", "job": WirelessJob}); len(ups) == 1 {
		// (the request is scoped to the configured controller instance)
		if u, ok := latest(ups[0].Samples); ok && now.Sub(u.At) <= apInfoAge {
			w.Controller.Scrape = map[bool]string{true: "up", false: "down"}[u.V == 1]
		}
	}
	w.Controller.APsReported = len(set.Targets)
	switch set.State {
	case "expired", "retired", "scope_conflict", "workspace_inactive":
		// An expired, retired, conflicting or inactive list is never current state.
		w.Controller.APsReported = 0
	}
	w.Targets = set
	for _, r := range icmp {
		w.ICMP.Total++
		switch r.State {
		case "up":
			w.ICMP.Up++
		case "down":
			w.ICMP.Down++
			w.Anomalies = append(w.Anomalies, "ap_icmp_down:"+r.Address)
		case "lossy":
			w.ICMP.Lossy++
		case "stale":
			w.ICMP.Stale++
		default:
			w.ICMP.Unknown++
		}
	}
	sort.Strings(w.Anomalies)
	return w
}

// APGatewayTargets turns the published AP targets into ICMP targets of the
// V1 infra-ap-ping job (never key infrastructure targets). An expired,
// retired, conflicting, inactive or unverified list has none.
func APGatewayTargets(set APTargetSet) []GatewayTarget {
	switch set.State {
	case "expired", "retired", "scope_conflict", "workspace_inactive", "unverified_candidate":
		return []GatewayTarget{}
	}
	out := make([]GatewayTarget, 0, len(set.Targets))
	for _, t := range set.Targets {
		out = append(out, GatewayTarget{ID: "ap:" + t.MAC, Name: t.Name, Kind: "ap", Address: t.IP, Job: APPingJob, Origin: "ap_targets"})
	}
	return out
}
