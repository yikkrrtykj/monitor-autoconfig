package ping

import (
	"net/netip"
)

// Address policy of custom targets (V1 custom_ping_store.BLOCKED and
// custom_ping.BLOCKED_WRITE_NETWORKS / TargetInventory.check).
var (
	alwaysBlocked = mustPrefixes("0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/3")
	writeBlocked  = mustPrefixes("100.64.0.0/10", "168.63.129.16/32", "192.0.0.0/24", "192.0.2.0/24",
		"192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24")
	rfc1918 = mustPrefixes("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func inAny(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// mostSpecific returns the longest prefix containing a.
func mostSpecific(a netip.Addr, ps []netip.Prefix) (netip.Prefix, bool) {
	var best netip.Prefix
	ok := false
	for _, p := range ps {
		if p.Contains(a) && (!ok || p.Bits() > best.Bits()) {
			best, ok = p, true
		}
	}
	return best, ok
}

// edgeAddress reports the network or broadcast address of a prefix
// shorter than /31 (never a host).
func edgeAddress(a netip.Addr, p netip.Prefix) bool {
	if p.Bits() >= 31 {
		return false
	}
	if a == p.Masked().Addr() {
		return true
	}
	b := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v |= host
	return a == netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// Policy errors (language neutral codes, V1 names).
const (
	PolicyOK              = ""
	PolicyReserved        = "custom_ping_ip_reserved" // V1 validate_ip reserved IPv4
	PolicyOutsideAllowed  = "custom_ping_ip_outside_allowed_cidrs"
	PolicyDuplicate       = "custom_ping_duplicate_ip"
	PolicyPrivateNotAllow = "custom_ping_private_ip_not_allowed"
)

// AddressPolicy decides whether a custom target may probe an address.
// Taken is the set of addresses another target of the Workspace already
// probes (infrastructure, player and other custom targets): a custom
// target never duplicates one (V1 checks the active Prometheus targets).
type AddressPolicy struct {
	Allowed  []netip.Prefix
	Reserved []netip.Prefix
	Taken    map[netip.Addr]string // address -> source
}

// Check returns a policy error code and, for a duplicate, the source.
func (p AddressPolicy) Check(a netip.Addr) (string, string) {
	if !a.Is4() || inAny(a, alwaysBlocked) {
		return PolicyReserved, ""
	}
	if inAny(a, p.Reserved) {
		return PolicyDuplicate, "player-network"
	}
	if inAny(a, writeBlocked) {
		return PolicyOutsideAllowed, ""
	}
	if len(p.Allowed) > 0 {
		n, ok := mostSpecific(a, p.Allowed)
		if !ok || edgeAddress(a, n) {
			return PolicyOutsideAllowed, ""
		}
	}
	if src, ok := p.Taken[a]; ok {
		return PolicyDuplicate, src
	}
	return PolicyOK, ""
}

// privateAllowed applies the per-target private CIDR rule to a resolved
// address (V1 DNSState.apply): an RFC 1918 answer is used only when the
// target lists a private CIDR containing it (and it is not that CIDR's
// network or broadcast address). Public answers pass.
func privateAllowed(a netip.Addr, private []netip.Prefix) bool {
	if !inAny(a, rfc1918) {
		return true
	}
	n, ok := mostSpecific(a, private)
	return ok && !edgeAddress(a, n)
}
