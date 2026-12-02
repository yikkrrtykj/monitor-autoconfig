package infra

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// B/C traffic (V1 traffic_bc.py): Remote OB tunnels on firewall-snmp
// (address in instance, 40 s max age) and business VLAN SVIs on
// infra-switch-ifmib (address in target_ip, 95 s max age).
const (
	DomainRemoteOB     = "remote_ob"
	DomainBusinessVLAN = "business_vlan"
)

type bcJob struct {
	job, label string
	maxAge     time.Duration
}

var bcJobs = map[string]bcJob{
	DomainRemoteOB:     {"firewall-snmp", "instance", 40 * time.Second},
	DomainBusinessVLAN: {"infra-switch-ifmib", "target_ip", 95 * time.Second},
}

var bcMetrics = []string{"ifHCInOctets", "ifHCOutOctets", "ifOperStatus", "ifCounterDiscontinuityTime"}

// bcItem is one configured interface of either domain.
type bcItem struct {
	ID, Name, Target string
	// Names are the interface names that identify it (a VLAN SVI is
	// VlanN or VlN, case-insensitive).
	Names []string
	// Display interface name.
	Interface                                     string
	Service, Purpose, ConfiguredISP, RemoteTarget string
}

func tunnelItems(ts []Tunnel) []bcItem {
	var out []bcItem
	for _, t := range ts {
		out = append(out, bcItem{ID: t.ID, Name: t.Name, Target: t.Target, Names: []string{t.Interface}, Interface: t.Interface,
			Service: t.Service, ConfiguredISP: t.ConfiguredISP, RemoteTarget: t.RemoteTarget})
	}
	return out
}

func vlanItems(vs []VLAN) []bcItem {
	var out []bcItem
	for _, v := range vs {
		n := strconv.Itoa(v.VLAN)
		out = append(out, bcItem{ID: v.ID, Name: v.Name, Target: v.Target, Names: []string{"Vl" + n, "Vlan" + n}, Interface: v.Interface, Purpose: v.Purpose})
	}
	return out
}

// BCQueries returns the bounded requests of one domain: counters and
// status matched by ifName, the same matched by ifDescr where ifName is
// empty (V1), and the scrape up of the targets.
func BCQueries(domain string, items []bcItem) []Query {
	if len(items) == 0 {
		return nil
	}
	j := bcJobs[domain]
	var targets, names []string
	for _, it := range items {
		targets = append(targets, it.Target)
		names = append(names, it.Names...)
	}
	window := TrendWindow + time.Minute
	var out []Query
	for _, extra := range [][][3]string{
		{inSet("ifName", names, true)},
		{equal("ifName", ""), inSet("ifDescr", names, true)},
	} {
		m := append([][3]string{inSet(j.label, targets, false)}, extra...)
		if sel, err := selector(bcMetrics, j.job, m, window); err == nil {
			out = append(out, Query{Domain: domain, PromQL: sel})
		}
	}
	if sel, err := selector([]string{"up"}, j.job, [][3]string{inSet(j.label, targets, false)}, window); err == nil {
		out = append(out, Query{Domain: domain, PromQL: sel})
	}
	return out
}

// BCItem is one tunnel or SVI card. The five facts of a tunnel are kept
// apart: interface usable (InterfaceStatus), traffic present
// (TrafficPresence), SA established (SAStatus), remote target reachable
// (RemoteReachability, filled by the projection from ICMP) and the ISP
// exit (EgressISP). None stands in for another.
type BCItem struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	Service           string    `json:"service,omitempty"`
	Purpose           string    `json:"purpose,omitempty"`
	Target            string    `json:"target"`
	Interface         string    `json:"interface"`
	IfIndex           int       `json:"if_index,omitempty"`
	DeviceID          string    `json:"device_id,omitempty"`
	PortID            string    `json:"port_id,omitempty"`
	InterfaceStatus   string    `json:"interface_status"` // up, down, unknown
	InterfaceSampleAt *string   `json:"interface_sample_at"`
	TrafficPresence   string    `json:"traffic_presence"` // present, zero, unknown
	TrafficValidity   string    `json:"traffic_validity"` // valid, unknown, stale
	RX                Direction `json:"rx"`
	TX                Direction `json:"tx"`
	// Remote OB only.
	SAStatus           string `json:"sa_status,omitempty"`  // unverified: no trusted SA metric
	EgressISP          string `json:"egress_isp,omitempty"` // unknown: no trusted exit evidence
	ConfiguredISP      string `json:"configured_isp,omitempty"`
	RemoteTarget       string `json:"remote_target,omitempty"`
	RemoteReachability string `json:"remote_reachability,omitempty"`
	// Kind names the traffic: svi_l3 (SVI L3 gateway interface, not VLAN
	// L2 switching, not trunk) or tunnel_interface.
	Kind   string `json:"kind"`
	Reason string `json:"reason,omitempty"`
	Source string `json:"source"`
}

// BCResult is one domain.
type BCResult struct {
	State      string   `json:"state"` // ready, unconfigured, error
	MaxAgeSecs int      `json:"max_age_seconds"`
	Items      []BCItem `json:"items"`
	Error      string   `json:"error,omitempty"`
}

func matchesName(s Series, names []string) bool {
	name, descr := s.Labels["ifName"], s.Labels["ifDescr"]
	got := descr
	if name != "" {
		// ifName is authoritative: an old matching ifDescr never keeps a
		// renamed or deleted interface alive (V1).
		got = name
	}
	for _, n := range names {
		if strings.EqualFold(got, n) {
			return true
		}
	}
	return false
}

// ComputeBC computes one domain from the series of BCQueries.
func ComputeBC(domain string, items []bcItem, series []Series, fetchErr string, interval time.Duration, end, now time.Time) BCResult {
	j := bcJobs[domain]
	res := BCResult{State: "ready", MaxAgeSecs: int(j.maxAge / time.Second), Items: []BCItem{}, Error: fetchErr}
	if len(items) == 0 {
		res.State = "unconfigured"
		return res
	}
	if fetchErr != "" {
		res.State = "error"
	}
	rules := RateRules{Mode: ModeStep, Lookback: 35 * time.Second, MaxAge: j.maxAge}
	if domain == DomainRemoteOB {
		// V1: no missed scrape between the two step samples.
		rules.MaxElapsed = minDur(j.maxAge, 45*time.Second)
		rules.MaxGap = interval + interval/2
	} else {
		rules.MaxElapsed = minDur(j.maxAge, 45*time.Second)
		rules.MaxGap = 45 * time.Second
	}
	for _, it := range items {
		card := BCItem{ID: it.ID, Name: it.Name, Target: it.Target, Interface: it.Interface, Source: j.job,
			Service: it.Service, Purpose: it.Purpose, ConfiguredISP: it.ConfiguredISP, RemoteTarget: it.RemoteTarget,
			InterfaceStatus: "unknown", TrafficPresence: "unknown", TrafficValidity: "unknown"}
		if domain == DomainRemoteOB {
			card.Kind, card.SAStatus, card.EgressISP = "tunnel_interface", "unverified", "unknown"
		} else {
			card.Kind = "svi_l3"
		}
		if fetchErr != "" {
			card.Reason = "source_error"
			card.RX, card.TX = emptyDirection(Direction{}, "source_error", end), emptyDirection(Direction{}, "source_error", end)
			res.Items = append(res.Items, card)
			continue
		}
		var up []Series
		var ports []Series
		for _, s := range series {
			if s.Labels["job"] != j.job || s.Labels[j.label] != it.Target {
				continue
			}
			if s.Labels["__name__"] == "up" {
				up = append(up, s)
			} else if matchesName(s, it.Names) {
				ports = append(ports, s)
			}
		}
		ifIndex, reason := chooseIfIndex(ports, j.maxAge, now)
		if ifIndex == "" || len(up) != 1 {
			if reason == "" {
				reason = "scrape_status_missing_or_duplicate"
			}
			card.Reason = reason
			card.RX, card.TX = emptyDirection(Direction{}, reason, end), emptyDirection(Direction{}, reason, end)
			res.Items = append(res.Items, card)
			continue
		}
		card.IfIndex, _ = strconv.Atoi(ifIndex)
		if reason != "" {
			card.Reason = reason
		}
		field := func(metric string) ([]Sample, bool) {
			var found []Series
			for _, s := range ports {
				if s.Labels["ifIndex"] == ifIndex && s.Labels["__name__"] == metric {
					found = append(found, s)
				}
			}
			if len(found) > 1 {
				return nil, false
			}
			return samplesOf(found), true
		}
		in, ok1 := field("ifHCInOctets")
		out, ok2 := field("ifHCOutOctets")
		oper, ok3 := field("ifOperStatus")
		disc, ok4 := field("ifCounterDiscontinuityTime")
		if !ok1 || !ok2 || !ok3 || !ok4 {
			card.Reason = "duplicate_series"
			card.RX, card.TX = emptyDirection(Direction{}, card.Reason, end), emptyDirection(Direction{}, card.Reason, end)
			res.Items = append(res.Items, card)
			continue
		}
		upS := up[0].Samples
		active := func(at time.Time) bool {
			o, ok := valueAt(oper, at)
			u, ok2 := valueAt(upS, at)
			return ok && ok2 && o == 1 && u == 1
		}
		requireDisc := domain == DomainBusinessVLAN || len(disc) > 0
		var epoch Epoch
		if requireDisc {
			epoch = func(at time.Time) (string, bool) {
				v, ok := valueAt(disc, at)
				return strconv.FormatFloat(v, 'f', -1, 64), ok
			}
		}
		card.RX = ComputeDirection(in, active, epoch, rules, end, now)
		card.TX = ComputeDirection(out, active, epoch, rules, end, now)
		switch {
		case card.RX.Validity == "valid" && card.TX.Validity == "valid":
			card.TrafficValidity = "valid"
			if *card.RX.BPS > 0 || *card.TX.BPS > 0 {
				card.TrafficPresence = "present"
			} else {
				card.TrafficPresence = "zero"
			}
		case card.RX.Validity == "stale" || card.TX.Validity == "stale":
			card.TrafficValidity = "stale"
		}
		// Interface status: the newest oper sample whose scrape was up,
		// within the max age.
		if last, ok := latest(oper); ok {
			u, okU := valueAt(upS, last.At)
			if okU && u == 1 && now.Sub(last.At) <= j.maxAge && !last.At.After(now) {
				switch last.V {
				case 1:
					card.InterfaceStatus = "up"
				case 2, 6, 7:
					card.InterfaceStatus = "down"
				}
				if card.InterfaceStatus != "unknown" {
					s := stamp(last.At)
					card.InterfaceSampleAt = &s
				}
			}
		}
		res.Items = append(res.Items, card)
	}
	return res
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// chooseIfIndex returns the single ifIndex behind the interface name. Two
// ifIndexes that were both live within the max age are ambiguous (two
// interfaces with one name): Unknown, as in V1. When one series ended
// before the other started, the ifIndex changed (reboot renumbering or
// reuse): only the newest is used and the trend starts with it (V1
// reported Unknown for the whole window; labelled difference).
func chooseIfIndex(ports []Series, maxAge time.Duration, now time.Time) (string, string) {
	type span struct {
		first, last time.Time
	}
	spans := map[string]*span{}
	for _, s := range ports {
		idx := s.Labels["ifIndex"]
		n, err := strconv.Atoi(idx)
		if err != nil || n <= 0 || n > 1<<31-1 || strconv.Itoa(n) != idx || len(s.Samples) == 0 {
			return "", "invalid_ifindex"
		}
		sp := spans[idx]
		if sp == nil {
			sp = &span{first: s.Samples[0].At, last: s.Samples[len(s.Samples)-1].At}
			spans[idx] = sp
		}
		if s.Samples[0].At.Before(sp.first) {
			sp.first = s.Samples[0].At
		}
		if l := s.Samples[len(s.Samples)-1].At; l.After(sp.last) {
			sp.last = l
		}
	}
	if len(spans) == 0 {
		return "", "interface_not_found"
	}
	keys := make([]string, 0, len(spans))
	for k := range spans {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return spans[keys[i]].last.Before(spans[keys[j]].last) })
	if len(keys) == 1 {
		return keys[0], ""
	}
	newest := spans[keys[len(keys)-1]]
	for _, k := range keys[:len(keys)-1] {
		if !spans[k].last.Before(newest.first) {
			return "", "interface_name_ambiguous"
		}
	}
	return keys[len(keys)-1], "ifindex_changed"
}
