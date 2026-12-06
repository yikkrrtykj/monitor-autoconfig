package players

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
)

// ARPLookup provides re-verified cached SNMP ARP entries (collect.Engine.LookupARPEvidence).
type ARPLookup interface {
	LookupARPEvidence(ctx context.Context, ws string, now time.Time) ([]collect.ARPEvidenceEntry, error)
}

// SeatPortLookup provides confirmed switch seat ports parsed from ifAlias.
type SeatPortLookup interface {
	LookupDeviceSeatPorts(ctx context.Context, ws string) ([]collect.DeviceSeatPort, error)
}

// SeatPortMeta carries durable B0 device/port identity metadata for a seat port.
type SeatPortMeta struct {
	DeviceID  string
	PortID    string
	PortName  string
	BootEpoch string
}

// DiscoverResult is the combined static + wired ARP/FDB + wireless scan input to Build.
type DiscoverResult struct {
	Static       []Entry
	Wired        []Entry
	Wireless     []Entry
	MACs         map[netip.Addr]string
	SeatPorts    map[SeatKey]SeatPort
	SeatPortMeta map[SeatKey]SeatPortMeta
	Discovery    string
	Warnings     []string
	EarliestExp  time.Time
	// SkippedLinkDown counts wired candidates seen only on seat ports whose
	// link is down (V1 skipped_link_down).
	SkippedLinkDown int
	// DownPorts are seat ports whose collected ifOperStatus is known and
	// not up, configured and ifAlias seat ports alike (B3-R2-1).
	DownPorts map[SeatKey]bool
	// ARPObservedAt is the ARP observation time of each discovered address;
	// FDB evidence observed more than EvidenceSkewMax apart never confirms.
	ARPObservedAt map[string]time.Time
	// Pins are the confirmed wired seat bindings in force (stable device
	// and port identity); PinsUnavailable: they could not be read.
	Pins            map[SeatKey]SeatPortMeta
	PinsUnavailable bool
	// Occupied are discovered addresses the occupancy check refused (held
	// by another Workspace or domain): never probed, never bound.
	Occupied map[string]string
}

// Seat port origins: an operator-configured seat port, or a candidate
// parsed from a collected ifAlias (never overrides a configured one).
const (
	SeatPortConfigured = "configured"
	SeatPortIfAlias    = "ifalias_candidate"
)

// EvidenceSkewMax bounds the distance between the ARP observation of an
// address and the FDB observation that places its MAC on a seat port.
const EvidenceSkewMax = 2 * time.Minute

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func minExp(cur, cand time.Time) time.Time {
	if cand.IsZero() {
		return cur
	}
	if cur.IsZero() || cand.Before(cur) {
		return cand
	}
	return cur
}

// Discover merges static configuration with confirmed IF-MIB seat ports,
// bounded SNMP ARP+FDB wired discovery, and ARP-MAC wireless discovery.
// Static golden behaviour is unchanged when arp == nil && seats == nil.
func Discover(ctx context.Context, ws string, c Config, arp ARPLookup, seats SeatPortLookup, fdb FDBLookup, now time.Time) DiscoverResult {
	res := DiscoverResult{
		Static:        append([]Entry(nil), c.Static...),
		MACs:          make(map[netip.Addr]string, len(c.MACs)),
		SeatPorts:     make(map[SeatKey]SeatPort, len(c.SeatPorts)),
		SeatPortMeta:  map[SeatKey]SeatPortMeta{},
		Discovery:     "static_only",
		Warnings:      append([]string(nil), c.Warnings...),
		DownPorts:     map[SeatKey]bool{},
		ARPObservedAt: map[string]time.Time{},
	}
	for k, v := range c.MACs {
		res.MACs[k] = v
	}
	portByDevIf := map[string]SeatKey{}
	// downPorts are seat ports whose collected ifOperStatus is known and not
	// up: like V1 (require_link_up), their stale MAC / ARP entries are skipped.
	downPorts := map[string]bool{}
	for k, sp := range c.SeatPorts {
		sp.Origin = SeatPortConfigured
		res.SeatPorts[k] = sp
		portByDevIf[sp.Device+"#"+strconv.Itoa(sp.IfIndex)] = k
	}
	markDown := func(k SeatKey, pk string, oper int) {
		if oper != 0 && oper != 1 {
			downPorts[pk] = true
			res.DownPorts[k] = true
		}
	}
	if seats != nil {
		dspList, err := seats.LookupDeviceSeatPorts(ctx, ws)
		if err != nil {
			res.Warnings = append(res.Warnings, "seat_port_lookup_failed")
		} else {
			for _, dsp := range dspList {
				k := SeatKey{Team: dsp.Team, Seat: dsp.Seat}
				pk := dsp.Address + "#" + strconv.Itoa(dsp.IfIndex)
				sp := SeatPort{Team: dsp.Team, Seat: dsp.Seat, Device: dsp.Address, IfIndex: dsp.IfIndex, Origin: SeatPortIfAlias}
				if exist, dupSeat := res.SeatPorts[k]; dupSeat {
					if exist.Device == sp.Device && exist.IfIndex == sp.IfIndex {
						// The configured port is collected: same identity and
						// the same known link-down rule as an ifAlias port.
						res.SeatPortMeta[k] = SeatPortMeta{DeviceID: dsp.DeviceID, PortID: dsp.PortID, PortName: dsp.PortName, BootEpoch: dsp.BootEpoch}
						markDown(k, pk, dsp.OperStatus)
					} else {
						res.Warnings = append(res.Warnings, fmt.Sprintf("seat_port_conflict:%d-%d", k.Team, k.Seat))
					}
					continue
				}
				if otherSeat, dupPort := portByDevIf[pk]; dupPort && otherSeat != k {
					res.Warnings = append(res.Warnings, fmt.Sprintf("device_seat_port_conflict:%s", pk))
					continue
				}
				res.SeatPorts[k] = sp
				portByDevIf[pk] = k
				markDown(k, pk, dsp.OperStatus)
				res.SeatPortMeta[k] = SeatPortMeta{DeviceID: dsp.DeviceID, PortID: dsp.PortID, PortName: dsp.PortName, BootEpoch: dsp.BootEpoch}
			}
		}
	}
	if arp == nil {
		return res
	}
	res.Discovery = "arp_fdb"
	if len(c.WirelessCIDRs) > 0 {
		res.Discovery = "arp_fdb_wireless"
	}
	arpRows, err := arp.LookupARPEvidence(ctx, ws, now)
	if err != nil {
		res.Warnings = append(res.Warnings, "arp_lookup_failed")
		return res
	}

	// Keep only current, confirmed, complete, non-future ARP rows within ARPMaxAge.
	arpMaxAge := c.ARPMaxAge
	if arpMaxAge <= 0 {
		arpMaxAge = 5 * time.Minute
	}
	var validARP []collect.ARPEvidenceEntry
	ipMACs := map[string]map[string]bool{}
	for _, r := range arpRows {
		if !r.Confirmed || r.Incomplete || r.Truncated || r.ObservedAt.After(now.Add(time.Minute)) {
			continue
		}
		if now.Sub(r.ObservedAt) > arpMaxAge {
			continue
		}
		if _, err := netip.ParseAddr(r.IP); err != nil {
			continue
		}
		validARP = append(validARP, r)
		if ipMACs[r.IP] == nil {
			ipMACs[r.IP] = map[string]bool{}
		}
		ipMACs[r.IP][r.MAC] = true
	}

	// Reject IPs claiming multiple distinct MACs, keeping deterministic order.
	conflictingIP := map[string]bool{}
	var ipList []string
	for ip, macs := range ipMACs {
		if len(macs) > 1 {
			conflictingIP[ip] = true
			ipList = append(ipList, ip)
		}
	}
	sort.Strings(ipList)
	for _, ip := range ipList {
		res.Warnings = append(res.Warnings, "arp_ip_conflict:"+ip)
	}

	type arpCand struct {
		ip       netip.Addr
		ipStr    string
		mac      string
		obsAt    time.Time
		wireless bool
	}
	// Deduplicate clean (ip, mac) pairs keeping freshest observation per IP.
	bestByIP := map[string]arpCand{}
	for _, r := range validARP {
		if conflictingIP[r.IP] {
			continue
		}
		a, _ := netip.ParseAddr(r.IP)
		isW := len(c.WirelessCIDRs) > 0 && contains(c.WirelessCIDRs, a)
		if prev, ok := bestByIP[r.IP]; !ok || r.ObservedAt.After(prev.obsAt) {
			bestByIP[r.IP] = arpCand{ip: a, ipStr: r.IP, mac: r.MAC, obsAt: r.ObservedAt, wireless: isW}
		}
	}
	for ip, cand := range bestByIP {
		res.ARPObservedAt[ip] = cand.obsAt
	}

	// Track MACs having multiple wired or multiple wireless IPs.
	wiredByMAC := map[string][]arpCand{}
	wirelessByMAC := map[string][]arpCand{}
	for _, cand := range bestByIP {
		if res.MACs[cand.ip] == "" {
			res.MACs[cand.ip] = cand.mac
		}
		if cand.wireless {
			wirelessByMAC[cand.mac] = append(wirelessByMAC[cand.mac], cand)
		} else if len(c.WiredCIDRs) == 0 || contains(c.WiredCIDRs, cand.ip) {
			wiredByMAC[cand.mac] = append(wiredByMAC[cand.mac], cand)
		}
	}

	staticIPs := map[string]bool{}
	for _, s := range c.Static {
		staticIPs[s.Address] = true
	}

	// Wired discovery: unambiguous confirmed ARP in wired scope + classified FDB on a seat port.
	var wiredCands []arpCand
	var wMACKeys []string
	for mac := range wiredByMAC {
		wMACKeys = append(wMACKeys, mac)
	}
	sort.Strings(wMACKeys)
	for _, mac := range wMACKeys {
		cs := wiredByMAC[mac]
		if len(cs) > 1 {
			res.Warnings = append(res.Warnings, "wired_mac_multiple_ips:"+mac)
			continue
		}
		wiredCands = append(wiredCands, cs[0])
	}

	pol := inventory.FDBEvidencePolicy{FDBIDs: c.FDBIDs, MaxAge: c.FDBMaxAge}
	confirmedWiredMAC := map[string]SeatKey{}
	ambiguousMAC := map[string]bool{}
	if fdb != nil && len(res.SeatPorts) > 0 {
		for _, cand := range wiredCands {
			if staticIPs[cand.ipStr] {
				continue
			}
			locs, err := fdb.LookupFDBEvidence(ctx, ws, cand.mac, pol, now)
			if err != nil {
				res.Warnings = append(res.Warnings, "fdb_lookup_failed")
				break
			}
			confirmedSeats := map[SeatKey]time.Time{}
			suspectedSeats := map[SeatKey]time.Time{}
			confirmedOther := 0
			linkDown := false
			for _, l := range locs {
				pk := l.Address + "#" + strconv.Itoa(l.IfIndex)
				sk, onSeat := portByDevIf[pk]
				if onSeat && downPorts[pk] {
					linkDown = true
					continue
				}
				level := l.Evidence.Level
				if onSeat && level == inventory.FDBConfirmed && !stableOnSeat(l, res.SeatPortMeta[sk], cand.obsAt) {
					// Another port identity on the seat's ifIndex, or
					// ARP/FDB observed too far apart: weak evidence only.
					level = inventory.FDBSuspected
				}
				switch level {
				case inventory.FDBConfirmed:
					if onSeat {
						confirmedSeats[sk] = minExp(confirmedSeats[sk], l.ObservedAt.Add(c.FDBMaxAge))
					} else {
						confirmedOther++
					}
				case inventory.FDBSuspected:
					if onSeat {
						suspectedSeats[sk] = minExp(suspectedSeats[sk], l.ObservedAt.Add(c.FDBMaxAge))
					}
				}
			}
			if linkDown && len(confirmedSeats) == 0 && len(suspectedSeats) == 0 {
				res.SkippedLinkDown++
				continue
			}
			if len(confirmedSeats) > 1 {
				res.Warnings = append(res.Warnings, "fdb_mac_multiple_seats:"+cand.mac)
				ambiguousMAC[cand.mac] = true
				continue
			}
			if len(confirmedSeats) == 1 {
				for sk, fdbExp := range confirmedSeats {
					res.Wired = append(res.Wired, Entry{Address: cand.ipStr, Team: sk.Team, Seat: sk.Seat, Network: NetworkWired, Source: "arp_fdb"})
					if confirmedOther == 0 {
						if prev, ok := confirmedWiredMAC[cand.mac]; ok && prev != sk {
							ambiguousMAC[cand.mac] = true
						} else {
							confirmedWiredMAC[cand.mac] = sk
						}
					}
					res.EarliestExp = minExp(res.EarliestExp, cand.obsAt.Add(arpMaxAge))
					res.EarliestExp = minExp(res.EarliestExp, fdbExp)
				}
				continue
			}
			if confirmedOther == 0 && len(suspectedSeats) == 1 {
				for sk, fdbExp := range suspectedSeats {
					res.Wired = append(res.Wired, Entry{Address: cand.ipStr, Team: sk.Team, Seat: sk.Seat, Network: NetworkWired, Source: "arp_fdb"})
					res.EarliestExp = minExp(res.EarliestExp, cand.obsAt.Add(arpMaxAge))
					res.EarliestExp = minExp(res.EarliestExp, fdbExp)
				}
			}
		}
	}

	// Wireless discovery: ARP in WirelessCIDRs whose MAC uniquely identifies a known seat MAC.
	if len(c.WirelessCIDRs) > 0 {
		macToSeat := map[string]SeatKey{}
		addMACSeat := func(mac string, sk SeatKey) {
			if mac == "" || ambiguousMAC[mac] {
				return
			}
			if prev, ok := macToSeat[mac]; ok && prev != sk {
				ambiguousMAC[mac] = true
				delete(macToSeat, mac)
				res.Warnings = append(res.Warnings, "seat_mac_ambiguous:"+mac)
				return
			}
			macToSeat[mac] = sk
		}
		for _, se := range c.Static {
			if a, err := netip.ParseAddr(se.Address); err == nil {
				addMACSeat(res.MACs[a], SeatKey{se.Team, se.Seat})
			}
		}
		for mac, sk := range confirmedWiredMAC {
			addMACSeat(mac, sk)
		}
		var wlMACKeys []string
		for mac := range wirelessByMAC {
			wlMACKeys = append(wlMACKeys, mac)
		}
		sort.Strings(wlMACKeys)
		for _, mac := range wlMACKeys {
			cs := wirelessByMAC[mac]
			if len(cs) > 1 {
				res.Warnings = append(res.Warnings, "wireless_mac_multiple_ips:"+mac)
				continue
			}
			cand := cs[0]
			if staticIPs[cand.ipStr] || ambiguousMAC[mac] {
				continue
			}
			if sk, ok := macToSeat[mac]; ok {
				res.Wireless = append(res.Wireless, Entry{Address: cand.ipStr, Team: sk.Team, Seat: sk.Seat, Network: NetworkWireless, Source: "wireless_scan"})
				res.EarliestExp = minExp(res.EarliestExp, cand.obsAt.Add(arpMaxAge))
			}
		}
	}

	sortEntries(res.Wired)
	sortEntries(res.Wireless)
	return res
}

// stableOnSeat: a confirmed FDB location on the seat's address and ifIndex
// places the MAC on the seat only with a mapped stable port identity equal
// to the collected seat port's (when known), observed within
// EvidenceSkewMax of the address's ARP observation (when known).
func stableOnSeat(l collect.FDBEvidenceLocation, meta SeatPortMeta, arpAt time.Time) bool {
	if !l.PortMapped || l.DeviceID == "" || l.PortID == "" {
		return false
	}
	if meta.PortID != "" && (meta.DeviceID != l.DeviceID || meta.PortID != l.PortID) {
		return false
	}
	return arpAt.IsZero() || absDur(l.ObservedAt.Sub(arpAt)) <= EvidenceSkewMax
}
