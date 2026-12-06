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
	job, label, uptimeJob string
	maxAge                time.Duration
}

var bcJobs = map[string]bcJob{
	DomainRemoteOB:     {"firewall-snmp", "instance", WANUptimeJob, 40 * time.Second},
	DomainBusinessVLAN: {"infra-switch-ifmib", "target_ip", UptimeJob, 95 * time.Second},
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
// empty (V1), the scrape up of the targets, and sysUpTime for boot-epoch
// continuity evidence.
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
	if sel, err := selector([]string{"sysUpTime"}, j.uptimeJob, [][3]string{inSet("target_ip", targets, false)}, wanUptimeWindow); err == nil {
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
//
// The interface behind a card is the one the B0 binding history names
// (port_names -> stable port -> port_index_map ifIndex windows of one
// boot epoch, on the verified device holding the target address): a
// sample is used only when it comes from the ifIndex its segment maps at
// that time. An interface renumbered or reused is split at the segment
// boundary, never stitched; a name no trusted port carries yields no data.
func ComputeBC(domain string, items []bcItem, series []Series, fetchErr string, bind Bindings, interval time.Duration, end, now time.Time) BCResult {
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
		b := bind.Get(it.ID)
		fail := func(reason string) {
			card.Reason = reason
			card.RX, card.TX = emptyDirection(Direction{}, reason, end), emptyDirection(Direction{}, reason, end)
			res.Items = append(res.Items, card)
		}
		if !bind.Active {
			fail("workspace_inactive")
			continue
		}
		if b.State != BindingBound {
			fail("binding_" + b.State)
			continue
		}
		seg, ok := b.SegmentAt(end)
		if !ok {
			fail("binding_not_current")
			continue
		}
		card.DeviceID, card.PortID, card.IfIndex = seg.DeviceID, seg.PortID, seg.IfIndex
		var up, upt []Series
		ports := map[string][]Series{} // metric|ifIndex -> series
		for _, s := range series {
			if s.Labels["__name__"] == "sysUpTime" && s.Labels["job"] == j.uptimeJob && s.Labels["target_ip"] == it.Target {
				upt = append(upt, s)
				continue
			}
			if s.Labels["job"] != j.job || s.Labels[j.label] != it.Target {
				continue
			}
			if s.Labels["__name__"] == "up" {
				up = append(up, s)
			} else if matchesName(s, it.Names) {
				k := s.Labels["__name__"] + "|" + s.Labels["ifIndex"]
				ports[k] = append(ports[k], s)
			}
		}
		if len(up) != 1 {
			fail("scrape_status_missing_or_duplicate")
			continue
		}
		if len(upt) > 1 {
			fail("duplicate_series")
			continue
		}
		indexes := map[int]bool{}
		for _, sg := range b.Segments {
			indexes[sg.IfIndex] = true
		}
		// merged returns the samples of metric taken, at each time, from
		// the ifIndex the binding maps then.
		duplicate := false
		merged := func(metric string) []Sample {
			var out []Sample
			for idx := range indexes {
				found := ports[metric+"|"+strconv.Itoa(idx)]
				if len(found) > 1 {
					duplicate = true
					return nil
				}
				for _, x := range samplesOf(found) {
					if sg, ok := b.SegmentAt(x.At); ok && sg.IfIndex == idx {
						out = append(out, x)
					}
				}
			}
			sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
			return out
		}
		in, out, oper, disc := merged("ifHCInOctets"), merged("ifHCOutOctets"), merged("ifOperStatus"), merged("ifCounterDiscontinuityTime")
		if duplicate {
			fail("duplicate_series")
			continue
		}
		upS := up[0].Samples
		active := func(at time.Time) bool {
			o, ok := valueAt(oper, at)
			u, ok2 := valueAt(upS, at)
			return ok && ok2 && o == 1 && u == 1
		}
		curKey := seg.Key()
		var uptAttr []Sample
		for _, s := range samplesOf(upt) {
			if _, ok := b.SegmentAt(s.At); ok {
				uptAttr = append(uptAttr, s)
			}
		}
		bootAt := boots(uptAttr)
		curBoot := bootBefore(bootAt, end)
		var latestDiscVal float64
		haveLatestDisc := false
		for _, s := range disc {
			if sg, ok := b.SegmentAt(s.At); ok && sg.Key() == curKey && !s.At.After(end) {
				latestDiscVal = s.V
				haveLatestDisc = true
			}
		}
		requireDisc := domain == DomainBusinessVLAN || len(disc) > 0
		ev := Evidence{
			Active:          active,
			IntervalBlocked: b.OverlapsOther,
			CurrentSegment: func(at time.Time) bool {
				sg, ok := b.SegmentAt(at)
				if !ok || sg.Key() != curKey {
					return false
				}
				if !curBoot.IsZero() && !bootBefore(bootAt, at).Equal(curBoot) {
					return false
				}
				if haveLatestDisc {
					v, ok := valueAt(disc, at)
					if !ok || v != latestDiscVal {
						return false
					}
				}
				return true
			},
		}
		ev.Segment = func(at time.Time) (string, bool) {
			sg, ok := b.SegmentAt(at)
			if !ok {
				return "", false
			}
			key := sg.Key()
			if requireDisc {
				v, ok := valueAt(disc, at)
				if !ok {
					return "", false
				}
				key += "|d" + strconv.FormatFloat(v, 'f', -1, 64)
			}
			if bt := bootBefore(bootAt, at); !bt.IsZero() {
				key += "|b" + strconv.FormatInt(bt.Unix(), 10)
			}
			return key, true
		}
		ev.Confirmed = func(at time.Time) bool {
			if bootBefore(bootAt, at).IsZero() {
				return false
			}
			_, ok := valueAt(disc, at)
			u, ok2 := valueAt(upS, at)
			return ok && ok2 && u == 1
		}
		card.RX = ComputeDirection(in, ev, rules, end, now)
		card.TX = ComputeDirection(out, ev, rules, end, now)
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
		// Interface status: the newest attributed oper sample in the
		// current segment with no intervening holder and matching boot
		// whose scrape was up, within the max age.
		var curOper []Sample
		for _, x := range oper {
			sg, ok := b.SegmentAt(x.At)
			if !ok || sg.Key() != curKey || b.OverlapsOther(x.At, end) {
				continue
			}
			if !curBoot.IsZero() && !bootBefore(bootAt, x.At).Equal(curBoot) {
				continue
			}
			curOper = append(curOper, x)
		}
		if last, ok := latest(curOper); ok {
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
