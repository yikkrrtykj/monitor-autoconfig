package infra

import (
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
)

// Evidence of a discovered WAN line (B2-1). Every discovered line names
// the evidence that made it a WAN line; a line is never created from an
// interface or device name alone.
const (
	// The default route's own ifIndex is an interface matching the
	// operator-configured WAN filter.
	EvidenceRouteIfIndexWANFilter = "route_ifindex_wan_filter"
	// The default route's ifIndex owns a public (routable) address.
	EvidenceRouteIfIndexPublic = "route_ifindex_public_address"
	// The route had no usable ifIndex; the next hop lies inside the subnet
	// of a WAN-filter or public interface address (connected route).
	EvidenceNextHopInSubnet = "next_hop_in_interface_subnet"
	// A public interface address without any default route on it: the
	// line is real inventory; its gateway is inferred (or absent).
	EvidencePublicAddressNoRoute = "public_address_without_route"
)

// Gateway evidence.
const (
	GatewayFromRoute    = "default_route"
	GatewayInferred     = "subnet_first_host_inferred"
	GatewayNone         = "none"
	GatewayConfigured   = "configured"
	sourceGateway       = "gateway"        // V1 discovery_source
	sourceSubnetGateway = "subnet_gateway" // V1 discovery_source
)

// DiscoveredLine is one WAN line found on one discovery target. Its V1
// fields (Name, MetricName, Gateway, WANIP, MetricIfIndex, Source,
// MetadataConflict) follow discover-isp-targets.py exactly; Evidence,
// GatewayEvidence and RouteTable are the V2 explanation of the same
// decision.
type DiscoveredLine struct {
	Name             string   `json:"name"`
	MetricName       string   `json:"metric_name"`
	MetricTarget     string   `json:"metric_target"`
	MetricIfIndex    int      `json:"metric_ifindex"`
	Gateway          string   `json:"gateway"`
	WANIP            string   `json:"wan_ip"`
	Source           string   `json:"source"`
	MetadataConflict bool     `json:"metadata_conflict,omitempty"`
	Labels           []string `json:"labels,omitempty"`
	Evidence         string   `json:"evidence"`
	GatewayEvidence  string   `json:"gateway_evidence"`
	RouteTable       string   `json:"route_table,omitempty"`
	// ManualName is set when manual metadata was bound to this line.
	ManualName string `json:"manual_name,omitempty"`
}

// fold is the case folding used for name comparisons (V1 str.casefold;
// identical for the names V1 accepts outside a few special letters).
func fold(s string) string { return strings.ToLower(s) }

// isWANLabel matches V1 is_wan_label: keywords ending in a digit bind on
// a boundary so eth1 does not also claim eth10..eth15.
func isWANLabel(label string, keywords []string) bool {
	lower := strings.ToLower(label)
	for _, k := range keywords {
		if k == "" {
			continue
		}
		if c := k[len(k)-1]; c >= '0' && c <= '9' {
			if regexp.MustCompile(regexp.QuoteMeta(k) + `(?:\D|$)`).MatchString(lower) {
				return true
			}
		} else if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// pyPrivate is CPython 3.13 ipaddress IPv4 _private_networks (minus its
// exceptions): V1 _public_wan_address treats these as not routable.
var pyPrivate = func() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range []string{"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
		"192.0.0.170/31", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32"} {
		out = append(out, netip.MustParsePrefix(p))
	}
	return out
}()

var pyPrivateExceptions = []netip.Addr{netip.MustParseAddr("192.0.0.9"), netip.MustParseAddr("192.0.0.10")}

// publicWANAddress is V1 _public_wan_address: not private, loopback,
// link-local, multicast or unspecified (CPython semantics).
func publicWANAddress(s string) bool {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return false
	}
	if a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsUnspecified() {
		return false
	}
	for _, e := range pyPrivateExceptions {
		if a == e {
			return true
		}
	}
	for _, p := range pyPrivate {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

func ipUint(s string) (uint32, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return 0, false
	}
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]), true
}

func sameSubnet(a, b, mask string) bool {
	x, ok1 := ipUint(a)
	y, ok2 := ipUint(b)
	m, ok3 := ipUint(mask)
	return ok1 && ok2 && ok3 && x&m == y&m
}

// subnetGateway is V1 _subnet_gateway: the first usable host of a /30 or
// larger static subnet, never the firewall's own address; /31, /32 and
// malformed masks infer nothing.
func subnetGateway(wanIP, mask string) string {
	ip, ok1 := ipUint(wanIP)
	m, ok2 := ipUint(mask)
	if !ok1 || !ok2 {
		return ""
	}
	// A valid netmask is contiguous ones.
	inv := ^m
	if inv&(inv+1) != 0 {
		return ""
	}
	prefix := 32 - bitsLen(inv)
	if prefix > 30 {
		return ""
	}
	network := ip & m
	broadcast := network | inv
	candidate := network + 1
	if candidate == ip || candidate >= broadcast {
		return ""
	}
	return netip.AddrFrom4([4]byte{byte(candidate >> 24), byte(candidate >> 16), byte(candidate >> 8), byte(candidate)}).String()
}

func bitsLen(x uint32) int {
	n := 0
	for x != 0 {
		n++
		x >>= 1
	}
	return n
}

// ManualMetadata is V1 ISP_NAMES / ISP_IPS: display names bound to
// discovered lines only through stable evidence.
type ManualMetadata struct {
	Names []string
	// IPs are name -> WAN IP pairs in configuration order; a later name
	// that folds to the same key replaces an earlier one (V1 dict).
	IPs [][2]string
}

// DiscoverWAN maps one target's IF-MIB rows and WAN evidence to WAN lines
// exactly as V1 discover_from_walks does, and explains each decision.
// The default-route count is never the ISP count: a default route through
// an interface without WAN evidence is not a line, repeated next hops are
// one line, and a public address without a route is a line.
func DiscoverWAN(ifs []snmp.IfRow, ev snmp.WANEvidence, keywords []string, manual ManualMetadata, metricTarget string) []DiscoveredLine {
	labels := map[int]string{}
	allLabels := map[int][]string{}
	add := func(index int, value string) {
		if value == "" {
			return
		}
		for _, l := range allLabels[index] {
			if fold(l) == fold(value) {
				goto first
			}
		}
		allLabels[index] = append(allLabels[index], value)
	first:
		if _, ok := labels[index]; !ok {
			labels[index] = value
		}
	}
	// V1 order: every ifAlias, then every ifName, then every ifDescr.
	sorted := append([]snmp.IfRow(nil), ifs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].IfIndex < sorted[j].IfIndex })
	for _, f := range sorted {
		add(f.IfIndex, f.Alias)
	}
	for _, f := range sorted {
		if f.Name != f.Descr {
			add(f.IfIndex, f.Name)
		}
	}
	for _, f := range sorted {
		add(f.IfIndex, f.Descr)
	}
	wanIf := map[int]bool{}
	for index, label := range labels {
		if isWANLabel(label, keywords) {
			wanIf[index] = true
		}
	}
	// interface_ips: one address per ifIndex (the last in walk order),
	// iterated in the order the ifIndex first appeared (Python dict).
	var ifOrder []int
	interfaceIP := map[int]string{}
	mask := map[string]string{}
	for _, a := range ev.Addresses {
		if _, ok := interfaceIP[a.IfIndex]; !ok {
			ifOrder = append(ifOrder, a.IfIndex)
		}
		interfaceIP[a.IfIndex] = a.Address
		if a.Mask != "" {
			mask[a.Address] = a.Mask
		}
	}
	maskOf := func(ip string) string {
		if m, ok := mask[ip]; ok {
			return m
		}
		return "255.255.255.255"
	}
	type hop struct {
		gateway string
		ifIndex int
		table   string
	}
	var hops []hop
	for _, r := range ev.Routes {
		if r.Table == "cidr" {
			hops = append(hops, hop{r.NextHop, r.IfIndex, r.Table})
		}
	}
	if len(hops) == 0 {
		for _, r := range ev.Routes {
			if r.Table == "rfc1213" {
				hops = append(hops, hop{r.NextHop, r.IfIndex, r.Table})
			}
		}
	}
	var out []DiscoveredLine
	seenGW := map[string]bool{}
	represented := map[int]bool{}
	for _, h := range hops {
		if seenGW[h.gateway] || h.gateway == "0.0.0.0" {
			continue
		}
		ifIndex, evidence := 0, ""
		switch {
		case h.ifIndex > 0 && wanIf[h.ifIndex]:
			ifIndex, evidence = h.ifIndex, EvidenceRouteIfIndexWANFilter
		case h.ifIndex > 0 && interfaceIP[h.ifIndex] != "" && publicWANAddress(interfaceIP[h.ifIndex]):
			ifIndex, evidence = h.ifIndex, EvidenceRouteIfIndexPublic
		}
		if ifIndex == 0 {
			// Labelled WAN addresses first, then other public addresses.
			var cands []int
			for _, i := range ifOrder {
				if wanIf[i] {
					cands = append(cands, i)
				}
			}
			for _, i := range ifOrder {
				if !wanIf[i] && publicWANAddress(interfaceIP[i]) {
					cands = append(cands, i)
				}
			}
			for _, i := range cands {
				if sameSubnet(h.gateway, interfaceIP[i], maskOf(interfaceIP[i])) {
					ifIndex, evidence = i, EvidenceNextHopInSubnet
					break
				}
			}
		}
		if ifIndex == 0 {
			continue // the default route is not on a WAN interface: not an ISP line
		}
		seenGW[h.gateway] = true
		represented[ifIndex] = true
		name := labels[ifIndex]
		if name == "" {
			name = h.gateway
		}
		out = append(out, DiscoveredLine{Name: name, MetricName: name, MetricTarget: metricTarget, MetricIfIndex: ifIndex,
			Gateway: h.gateway, WANIP: interfaceIP[ifIndex], Source: sourceGateway, Labels: allLabels[ifIndex],
			Evidence: evidence, GatewayEvidence: GatewayFromRoute, RouteTable: h.table})
	}
	indexes := make([]int, 0, len(interfaceIP))
	for i := range interfaceIP {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)
	for _, i := range indexes {
		ip := interfaceIP[i]
		if represented[i] || !publicWANAddress(ip) {
			continue
		}
		gw := subnetGateway(ip, maskOf(ip))
		gwEvidence := GatewayInferred
		if gw == "" {
			gwEvidence = GatewayNone
		}
		name := labels[i]
		if name == "" {
			name = ip
		}
		out = append(out, DiscoveredLine{Name: name, MetricName: name, MetricTarget: metricTarget, MetricIfIndex: i,
			Gateway: gw, WANIP: ip, Source: sourceSubnetGateway, Labels: allLabels[i],
			Evidence: EvidencePublicAddressNoRoute, GatewayEvidence: gwEvidence})
	}
	return finalizeDiscovered(out, manual)
}

// bindManualMetadata is V1 bind_manual_metadata: a manual name is bound
// only when every available stable evidence (unique WAN IP, unique label)
// names the same line; ambiguity, disagreement or duplicates leave every
// native identity untouched and mark the candidates as conflicting.
func bindManualMetadata(lines []DiscoveredLine, manual ManualMetadata) {
	var names []string
	seenRaw := map[string]bool{}
	counts := map[string]int{}
	for _, raw := range manual.Names {
		n := strings.TrimSpace(raw)
		if n == "" {
			continue
		}
		counts[fold(n)]++
		if !seenRaw[n] {
			seenRaw[n] = true
			names = append(names, n)
		}
	}
	ipByName := map[string]string{}
	for _, pair := range manual.IPs {
		name, value := strings.TrimSpace(pair[0]), strings.TrimSpace(pair[1])
		if a, err := netip.ParseAddr(value); name != "" && err == nil && a.Is4() {
			ipByName[fold(name)] = value
		}
	}
	ownersByIP := map[string]map[string]bool{}
	for _, n := range names {
		if ip := ipByName[fold(n)]; ip != "" {
			if ownersByIP[ip] == nil {
				ownersByIP[ip] = map[string]bool{}
			}
			ownersByIP[ip][fold(n)] = true
		}
	}
	type plan struct {
		name                                string
		candidate                           int
		sets                                [][]int
		ambiguous, conflict, dupName, dupIP bool
	}
	var plans []*plan
	owners := map[int][]int{}
	for pi, n := range names {
		ip := ipByName[fold(n)]
		var byIP, byLabel []int
		for i, l := range lines {
			if ip != "" && l.WANIP == ip {
				byIP = append(byIP, i)
			}
			match := false
			for _, label := range append([]string{l.Name}, l.Labels...) {
				if strings.TrimSpace(label) != "" && fold(strings.TrimSpace(label)) == fold(n) {
					match = true
				}
			}
			if match {
				byLabel = append(byLabel, i)
			}
		}
		p := &plan{name: n, candidate: -1}
		for _, set := range [][]int{byIP, byLabel} {
			if len(set) > 0 {
				p.sets = append(p.sets, set)
			}
		}
		unique := map[int]bool{}
		for _, set := range p.sets {
			if len(set) == 1 {
				unique[set[0]] = true
			}
			if len(set) > 1 {
				p.ambiguous = true
			}
		}
		p.conflict = len(unique) > 1
		p.dupName = counts[fold(n)] > 1
		p.dupIP = ip != "" && len(ownersByIP[ip]) > 1
		if !p.ambiguous && !p.conflict && !p.dupName && !p.dupIP {
			for c := range unique {
				p.candidate = c
			}
		}
		plans = append(plans, p)
		if p.candidate >= 0 {
			owners[p.candidate] = append(owners[p.candidate], pi)
		}
	}
	for c, list := range owners {
		if len(list) <= 1 {
			continue
		}
		for _, pi := range list {
			plans[pi].candidate = -1
			plans[pi].ambiguous = true
			plans[pi].sets = append(plans[pi].sets, []int{c})
		}
	}
	for _, p := range plans {
		if p.candidate >= 0 {
			lines[p.candidate].Name = p.name
			lines[p.candidate].ManualName = p.name
			continue
		}
		if p.conflict || p.ambiguous || p.dupName || p.dupIP {
			for _, set := range p.sets {
				for _, i := range set {
					lines[i].MetadataConflict = true
				}
			}
		}
	}
}

// finalizeDiscovered is V1 finalize_discovered_results: bind manual
// metadata, then make equal names unique with stable evidence (WAN IP or
// gateway, never an ifIndex rank), then sort by name.
func finalizeDiscovered(lines []DiscoveredLine, manual ManualMetadata) []DiscoveredLine {
	bindManualMetadata(lines, manual)
	groups := map[string][]int{}
	var order []string
	for i, l := range lines {
		k := fold(l.Name)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	for _, k := range order {
		idx := groups[k]
		if len(idx) < 2 {
			continue
		}
		native := lines[idx[0]].Name
		for _, i := range idx {
			stable := lines[i].WANIP
			if stable == "" {
				stable = lines[i].Gateway
			}
			lines[i].Name = native + "@" + stable
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Name < lines[j].Name })
	if lines == nil {
		lines = []DiscoveredLine{}
	}
	return lines
}

// ifIndexText formats an ifIndex for V1 metric_ifindex labels.
func ifIndexText(i int) string { return strconv.Itoa(i) }
