// Package dhcp is the V1 DHCP pool monitor migrated to Go (V2.0-D F01):
// read-only pool, lease, conflict and statistics views of a Workspace's
// DHCP server. Two sources are supported: the V1 Cisco IOS/IOS-XE core
// switch read over Telnet (show ip dhcp ...), and a Kea DHCPv4 server
// through its Control Agent (config-get, stat-lease4-get, lease4-get-all).
//
// Every read is bounded (connection, per-step and total deadlines, output
// size, page count, address expansion) and serialised per Workspace; a
// cached result is reused for at least MinInterval so several browsers
// cannot open more than one device session per interval (V1 contract).
package dhcp

import (
	"math"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Pool levels (V1 cisco_dhcp.py: bad >= 90 %, warn >= 80 %).
const (
	LevelGood = "good"
	LevelWarn = "warn"
	LevelBad  = "bad"
)

// MaxBindings bounds a lease or ARP table (V1: 65536).
const MaxBindings = 65536

// maxExclusionSpan refuses pathological excluded-address ranges (V1).
const maxExclusionSpan = 65535

// Pool is one address pool.
type Pool struct {
	Name              string   `json:"name"`
	Subnet            string   `json:"subnet,omitempty"`
	Range             string   `json:"range"`
	Total             int      `json:"total"`
	Leased            int      `json:"leased"`
	Excluded          int      `json:"excluded"`
	Declined          int      `json:"declined,omitempty"`
	Available         int      `json:"available"`
	Utilization       float64  `json:"utilization"`
	Level             string   `json:"level"`
	ExcludedAddresses []string `json:"excluded_addresses"`
	Conflicts         []string `json:"conflicts"`
}

// Statistics are the server counters V1 shows.
type Statistics struct {
	AutomaticBindings int `json:"automatic_bindings"`
	ManualBindings    int `json:"manual_bindings"`
	ExpiredBindings   int `json:"expired_bindings"`
	MalformedMessages int `json:"malformed_messages"`
}

// Binding is one active lease or one observed neighbour.
type Binding struct {
	IP     string `json:"ip"`
	Detail string `json:"detail"`
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// level is the V1 anomaly rule of a pool.
func level(util float64) string {
	switch {
	case util >= 90:
		return LevelBad
	case util >= 80:
		return LevelWarn
	}
	return LevelGood
}

// finish computes the derived fields of a pool (V1: usable = total -
// excluded, available = usable - leased, utilization = leased / usable).
func finish(p *Pool) {
	usable := p.Total - p.Excluded
	if usable < 0 {
		usable = 0
	}
	p.Available = usable - p.Leased - p.Declined
	if p.Available < 0 {
		p.Available = 0
	}
	if usable > 0 {
		p.Utilization = round1(float64(p.Leased) / float64(usable) * 100)
	}
	p.Level = level(p.Utilization)
	if p.ExcludedAddresses == nil {
		p.ExcludedAddresses = []string{}
	}
	if p.Conflicts == nil {
		p.Conflicts = []string{}
	}
}

var (
	poolStart  = regexp.MustCompile(`(?im)^\s*Pool\s+(.+?)\s*:\s*$`)
	ipv4Range  = regexp.MustCompile(`(?m)(\d{1,3}(?:\.\d{1,3}){3})\s*-\s*(\d{1,3}(?:\.\d{1,3}){3})`)
	exclusion  = regexp.MustCompile(`(?im)^\s*ip\s+dhcp\s+excluded-address\s+(\d{1,3}(?:\.\d{1,3}){3})(?:\s+(\d{1,3}(?:\.\d{1,3}){3}))?\s*$`)
	leadingIP  = regexp.MustCompile(`(?m)^\s*(\d{1,3}(?:\.\d{1,3}){3})\s+`)
	bindingRow = regexp.MustCompile(`^\s*(\d{1,3}(?:\.\d{1,3}){3})(?:\s+(.+?))?\s*$`)
	arpRow     = regexp.MustCompile(`^\s*(?:Internet|IP)\s+(\d{1,3}(?:\.\d{1,3}){3})\s+(\S+)\s+([0-9A-Fa-f.:-]{11,})\s+\S+(?:\s+(.+?))?\s*$`)
	spaces     = regexp.MustCompile(`\s+`)
	incomplete = regexp.MustCompile(`(?i)\bincomplete\b`)
)

func number(block, label string) int {
	re := regexp.MustCompile(`(?im)^\s*` + regexp.QuoteMeta(label) + `\s*:\s*(\d+)\s*$`)
	m := re.FindStringSubmatch(block)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func clean(text string) string { return strings.ReplaceAll(text, "\r", "") }

// ParseCiscoPools parses the stable fields of "show ip dhcp pool".
func ParseCiscoPools(text string) []Pool {
	src := clean(text)
	starts := poolStart.FindAllStringSubmatchIndex(src, -1)
	out := []Pool{}
	for i, m := range starts {
		end := len(src)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		block := src[m[1]:end]
		p := Pool{Name: strings.TrimSpace(src[m[2]:m[3]]),
			Total: number(block, "Total addresses"), Leased: number(block, "Leased addresses"), Excluded: number(block, "Excluded addresses")}
		if r := ipv4Range.FindStringSubmatch(block); r != nil {
			p.Range = r[1] + " - " + r[2]
		}
		finish(&p)
		out = append(out, p)
	}
	return out
}

// ParseCiscoConflicts parses "show ip dhcp conflict" (first-seen order).
func ParseCiscoConflicts(text string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, m := range leadingIP.FindAllStringSubmatch(clean(text), -1) {
		a, err := netip.ParseAddr(m[1])
		if err != nil || !a.Is4() || seen[a.String()] {
			continue
		}
		seen[a.String()] = true
		out = append(out, a.String())
	}
	return out
}

func u32(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func fromU32(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// ParseCiscoExcluded expands "ip dhcp excluded-address" lines, refusing
// ranges wider than 65536 addresses (V1).
func ParseCiscoExcluded(text string) []string {
	set := map[uint32]bool{}
	for _, m := range exclusion.FindAllStringSubmatch(clean(text), -1) {
		start, err := netip.ParseAddr(m[1])
		if err != nil || !start.Is4() {
			continue
		}
		end := start
		if m[2] != "" {
			if end, err = netip.ParseAddr(m[2]); err != nil || !end.Is4() {
				continue
			}
		}
		lo, hi := u32(start), u32(end)
		if hi < lo {
			lo, hi = hi, lo
		}
		if hi-lo > maxExclusionSpan {
			continue
		}
		for v := lo; ; v++ {
			set[v] = true
			if v == hi {
				break
			}
		}
	}
	vals := make([]uint32, 0, len(set))
	for v := range set {
		vals = append(vals, v)
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		out = append(out, fromU32(v).String())
	}
	return out
}

// parseRange reads "a - b".
func parseRange(r string) (uint32, uint32, bool) {
	m := regexp.MustCompile(`^\s*(\d{1,3}(?:\.\d{1,3}){3})\s*-\s*(\d{1,3}(?:\.\d{1,3}){3})\s*$`).FindStringSubmatch(r)
	if m == nil {
		return 0, 0, false
	}
	a, err1 := netip.ParseAddr(m[1])
	b, err2 := netip.ParseAddr(m[2])
	if err1 != nil || err2 != nil || !a.Is4() || !b.Is4() {
		return 0, 0, false
	}
	return u32(a), u32(b), true
}

// AttachPoolAddresses attaches the exclusions and conflicts that fall
// inside each pool's range (V1 attach_dhcp_pool_exclusions; conflicts per
// pool drive the V1 "attention" filter).
func AttachPoolAddresses(pools []Pool, excluded, conflicts []string) {
	parse := func(list []string) []netip.Addr {
		var out []netip.Addr
		for _, s := range list {
			if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
				out = append(out, a)
			}
		}
		return out
	}
	ex, cf := parse(excluded), parse(conflicts)
	for i := range pools {
		pools[i].ExcludedAddresses, pools[i].Conflicts = []string{}, []string{}
		lo, hi, ok := parseRange(pools[i].Range)
		if !ok {
			continue
		}
		for _, a := range ex {
			if v := u32(a); v >= lo && v <= hi {
				pools[i].ExcludedAddresses = append(pools[i].ExcludedAddresses, a.String())
			}
		}
		for _, a := range cf {
			if v := u32(a); v >= lo && v <= hi {
				pools[i].Conflicts = append(pools[i].Conflicts, a.String())
			}
		}
		if len(pools[i].Conflicts) > 0 && pools[i].Level == LevelGood {
			pools[i].Level = LevelWarn
		}
	}
}

// ParseCiscoStatistics parses "show ip dhcp server statistics".
func ParseCiscoStatistics(text string) Statistics {
	src := clean(text)
	val := func(label string) int {
		m := regexp.MustCompile(`(?im)^\s*` + regexp.QuoteMeta(label) + `\s+(\d+)\s*$`).FindStringSubmatch(src)
		if m == nil {
			return 0
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return Statistics{AutomaticBindings: val("Automatic bindings"), ManualBindings: val("Manual bindings"),
		ExpiredBindings: val("Expired bindings"), MalformedMessages: val("Malformed messages")}
}

// ParseCiscoBindings parses the active leases of "show ip dhcp binding".
func ParseCiscoBindings(text string) []Binding {
	seen := map[string]bool{}
	out := []Binding{}
	for _, line := range strings.Split(clean(text), "\n") {
		m := bindingRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		a, err := netip.ParseAddr(m[1])
		if err != nil || !a.Is4() || seen[a.String()] {
			continue
		}
		seen[a.String()] = true
		detail := strings.TrimSpace(spaces.ReplaceAllString(m[2], " "))
		if len(detail) > 512 {
			detail = detail[:512]
		}
		out = append(out, Binding{IP: a.String(), Detail: detail})
		if len(out) >= MaxBindings {
			break
		}
	}
	return out
}

// ParseCiscoARP parses complete IPv4 neighbours of "show ip arp".
func ParseCiscoARP(text string) []Binding {
	seen := map[string]bool{}
	out := []Binding{}
	for _, line := range strings.Split(clean(text), "\n") {
		if incomplete.MatchString(line) {
			continue
		}
		m := arpRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		a, err := netip.ParseAddr(m[1])
		if err != nil || !a.Is4() || seen[a.String()] {
			continue
		}
		seen[a.String()] = true
		detail := "ARP " + m[3]
		if iface := strings.TrimSpace(spaces.ReplaceAllString(m[4], " ")); iface != "" {
			detail += " · " + iface
		}
		out = append(out, Binding{IP: a.String(), Detail: detail})
		if len(out) >= MaxBindings {
			break
		}
	}
	return out
}

// unsupported matches an IOS "% Invalid input" / "% Unknown command".
var unsupported = regexp.MustCompile(`(?im)^\s*%\s*(?:Invalid input|Unknown command)`)
