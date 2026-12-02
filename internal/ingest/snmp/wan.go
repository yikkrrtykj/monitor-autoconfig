package snmp

import (
	"context"
	"net/netip"
)

// CapWAN reads the evidence of WAN discovery (B2-1): the interface owning
// each IPv4 address (IP-MIB ipAddrTable) and the default routes with their
// next hop and ifIndex (ipCidrRouteTable, RFC1213 ipRouteTable as the V1
// fallback). These are the objects V1 discover-isp-targets.py reads; the
// interface labels come from the ifmib section. The section only collects
// evidence: which interface is a WAN line is decided by infra.DiscoverWAN.
const CapWAN = "wan"

func init() { KnownCapabilities[CapWAN] = true }

var (
	oidIPAdEntIfIndex = mustOID("1.3.6.1.2.1.4.20.1.2") // index: the address
	oidIPAdEntNetMask = mustOID("1.3.6.1.2.1.4.20.1.3")
	// ipCidrRouteNextHop / ipCidrRouteIfIndex restricted to destination
	// 0.0.0.0 mask 0.0.0.0 (index dest.mask.tos.nexthop): only default
	// routes are read, however large the routing table.
	oidCidrDefaultNextHop = mustOID("1.3.6.1.2.1.4.24.4.1.4.0.0.0.0.0.0.0.0")
	oidCidrDefaultIfIndex = mustOID("1.3.6.1.2.1.4.24.4.1.5.0.0.0.0.0.0.0.0")
	// RFC1213 ipRouteNextHop.0.0.0.0 / ipRouteIfIndex.0.0.0.0 (one row).
	oidRouteDefaultNextHop = mustOID("1.3.6.1.2.1.4.21.1.7.0.0.0.0")
	oidRouteDefaultIfIndex = mustOID("1.3.6.1.2.1.4.21.1.2.0.0.0.0")
)

// IPAddrRow is one ipAddrTable row: an address and the interface owning it.
type IPAddrRow struct {
	Address string `json:"address"`
	IfIndex int    `json:"if_index"`
	Mask    string `json:"mask,omitempty"`
}

// DefaultRoute is one default route. IfIndex is 0 when the agent did not
// report the outgoing interface.
type DefaultRoute struct {
	NextHop string `json:"next_hop"`
	IfIndex int    `json:"if_index,omitempty"`
	// Table is "cidr" (ipCidrRouteTable) or "rfc1213" (ipRouteTable).
	Table string `json:"table"`
}

// WANEvidence is what the wan section read. Each table has its own
// Section status: a timed-out or truncated table is never "no rows".
type WANEvidence struct {
	Addresses      []IPAddrRow    `json:"addresses,omitempty"`
	AddressSection Section        `json:"address_section"`
	Routes         []DefaultRoute `json:"routes,omitempty"`
	CIDRSection    Section        `json:"cidr_section"`
	// LegacySection is not_requested when the CIDR table already gave a
	// default route (V1 reads the RFC1213 row only as a fallback).
	LegacySection Section `json:"legacy_section"`
}

// Complete reports whether every table needed for a full statement was
// read in full (complete or truly empty).
func (w WANEvidence) Complete() bool {
	if !w.AddressSection.Usable() || !w.CIDRSection.Usable() {
		return false
	}
	return w.LegacySection.Status == SectionNotRequested || w.LegacySection.Usable()
}

func (c Collector) wan(ctx context.Context, s *Session, r *Report) {
	ev := &WANEvidence{}
	r.WAN = ev
	addr := walkColumns(ctx, s, 0, oidIPAdEntIfIndex, oidIPAdEntNetMask)
	bad := 0
	for _, idx := range sortedIndexes(addr.rows) {
		row := addr.rows[idx]
		ip, err := netip.ParseAddr(idx)
		ifIndex, ok := intOf(row[0])
		if err != nil || !ip.Is4() || !ok || ifIndex <= 0 {
			bad++
			continue
		}
		mask := ""
		if m, ok := row[1].AsString(); ok {
			if a, err := netip.ParseAddr(m); err == nil && a.Is4() {
				mask = m
			}
		}
		ev.Addresses = append(ev.Addresses, IPAddrRow{Address: ip.String(), IfIndex: ifIndex, Mask: mask})
	}
	ev.AddressSection = sectionOf(addr, len(ev.Addresses), bad)

	cidr := walkColumns(ctx, s, 0, oidCidrDefaultNextHop, oidCidrDefaultIfIndex)
	bad = 0
	for _, idx := range sortedIndexes(cidr.rows) {
		row := cidr.rows[idx]
		hop, ok := row[0].AsString()
		a, err := netip.ParseAddr(hop)
		if !ok || err != nil || !a.Is4() {
			bad++
			continue
		}
		ifIndex := 0
		if v, ok := row[1]; ok {
			if n, ok := intOf(v); ok && n > 0 {
				ifIndex = n
			}
		}
		ev.Routes = append(ev.Routes, DefaultRoute{NextHop: a.String(), IfIndex: ifIndex, Table: "cidr"})
	}
	ev.CIDRSection = sectionOf(cidr, len(ev.Routes), bad)
	if len(ev.Routes) > 0 {
		ev.LegacySection = Section{Status: SectionNotRequested}
		return
	}
	vals, err := s.Get(ctx, []OID{oidRouteDefaultNextHop, oidRouteDefaultIfIndex})
	if err != nil {
		ev.LegacySection = failedSection(classify(ctx, err), 0)
		return
	}
	hop := vals[oidRouteDefaultNextHop.String()]
	if !hop.Exists() {
		ev.LegacySection = Section{Status: SectionEmpty}
		return
	}
	text, _ := hop.AsString()
	a, perr := netip.ParseAddr(text)
	if perr != nil || !a.Is4() {
		ev.LegacySection = Section{Status: SectionParseError, ParseErrors: 1}
		return
	}
	ifIndex := 0
	if n, ok := intOf(vals[oidRouteDefaultIfIndex.String()]); ok && n > 0 {
		ifIndex = n
	}
	ev.Routes = append(ev.Routes, DefaultRoute{NextHop: a.String(), IfIndex: ifIndex, Table: "rfc1213"})
	ev.LegacySection = Section{Status: SectionComplete, Rows: 1}
}

func sectionOf(t table, rows, parseErrors int) Section {
	sec := Section{Status: t.status, Rows: rows, ParseErrors: parseErrors}
	if t.err != nil {
		sec.Error = t.err.Category
	}
	if parseErrors > 0 && (sec.Status == SectionComplete || sec.Status == SectionEmpty) {
		sec.Status = SectionParseError
	}
	return sec
}

// wanSectionStatus summarises the three tables for Report.Sections.
func wanSectionStatus(w *WANEvidence) Section {
	st := w.AddressSection.Status
	for _, s := range []Section{w.CIDRSection, w.LegacySection} {
		if s.Status != SectionNotRequested {
			st = worst(st, s.Status)
		}
	}
	return Section{Status: st, Rows: len(w.Addresses) + len(w.Routes)}
}
