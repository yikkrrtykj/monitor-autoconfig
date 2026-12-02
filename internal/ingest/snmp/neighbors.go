package snmp

import (
	"sort"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// Neighbour states (B1-6). Only "resolvable" may be submitted to the B0
// link intake, which still decides the remote end by verified chassis
// evidence; everything else is an evidence gap, kept and counted.
const (
	NeighborResolvable       = "resolvable"
	NeighborLocalUnresolved  = "local_port_unresolved"
	NeighborRemoteUnverified = "remote_identity_unverified"
	NeighborConflict         = "conflict"
)

// Neighbor is one neighbour candidate on a local port.
type Neighbor struct {
	Source       string `json:"source"` // lldp or cdp
	LocalIfIndex int    `json:"local_if_index,omitempty"`
	LocalPort    string `json:"local_port,omitempty"`
	// RemoteChassisMAC is set only for an LLDP MAC-subtype chassis ID.
	RemoteChassisMAC string `json:"remote_chassis_mac,omitempty"`
	RemotePort       string `json:"remote_port,omitempty"`
	// RemoteName and RemoteAddress are display hints only: a name or an
	// address never identifies a physical device.
	RemoteName    string `json:"remote_name,omitempty"`
	RemoteAddress string `json:"remote_address,omitempty"`
	State         string `json:"state"`
}

// resolveLLDPLocal maps an LLDP local port to an interface. The port
// number is only trusted when the interface at that ifIndex also carries
// the advertised port ID or description (BRIDGE-port numbering, as on
// some small-business switches, otherwise resolves by name only).
func resolveLLDPLocal(n LLDPNeighbor, byIndex map[int]IfRow, byName map[string][]IfRow) (IfRow, bool) {
	names := []string{n.LocalPortID, n.LocalPortDesc}
	matches := func(itf IfRow) bool {
		for _, want := range names {
			key := identity.NormalizePortName(want)
			if key != "" && (key == identity.NormalizePortName(itf.Name) || key == identity.NormalizePortName(itf.Descr)) {
				return true
			}
		}
		return false
	}
	if itf, ok := byIndex[n.LocalPortNum]; ok && matches(itf) {
		return itf, true
	}
	var found []IfRow
	seen := map[int]bool{}
	for _, want := range names {
		for _, itf := range byName[identity.NormalizePortName(want)] {
			if !seen[itf.IfIndex] {
				seen[itf.IfIndex] = true
				found = append(found, itf)
			}
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return IfRow{}, false
}

// Neighbors turns the LLDP and CDP sections into deduplicated candidates.
// Only rows of usable sections count. When LLDP and CDP name different
// remote devices on one local port, both are marked conflict.
func Neighbors(r Report) []Neighbor {
	byIndex := map[int]IfRow{}
	byName := map[string][]IfRow{}
	for _, itf := range r.Interfaces {
		byIndex[itf.IfIndex] = itf
		for _, n := range []string{itf.Name, itf.Descr} {
			if k := identity.NormalizePortName(n); k != "" {
				byName[k] = append(byName[k], itf)
			}
		}
	}
	var out []Neighbor
	if r.Sections[CapLLDP].Usable() || r.Sections[CapLLDP].Status == SectionParseError {
		for _, n := range r.LLDP {
			nb := Neighbor{Source: "lldp", RemoteName: n.SysName, RemotePort: n.PortID}
			if n.PortIDSubtype != 5 && n.PortIDSubtype != 7 && n.PortDesc != "" {
				// Only interfaceName(5) and local(7) port IDs are names;
				// otherwise the description names the remote port.
				nb.RemotePort = n.PortDesc
			}
			if n.ChassisIDSubtype == 4 && identity.UsableChassisMAC(n.ChassisID) {
				nb.RemoteChassisMAC = n.ChassisID
			}
			if itf, ok := resolveLLDPLocal(n, byIndex, byName); ok {
				nb.LocalIfIndex, nb.LocalPort = itf.IfIndex, itf.Name
			}
			nb.State = neighborState(nb)
			out = append(out, nb)
		}
	}
	if r.Sections[CapCDP].Usable() || r.Sections[CapCDP].Status == SectionParseError {
		for _, n := range r.CDP {
			nb := Neighbor{Source: "cdp", RemoteName: n.DeviceID, RemotePort: n.DevicePort, RemoteAddress: n.Address}
			if itf, ok := byIndex[n.LocalIfIndex]; ok {
				nb.LocalIfIndex, nb.LocalPort = itf.IfIndex, itf.Name
			}
			// CDP carries no chassis MAC: never a verified remote identity.
			nb.State = neighborState(nb)
			out = append(out, nb)
		}
	}
	markConflicts(out)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LocalIfIndex != out[j].LocalIfIndex {
			return out[i].LocalIfIndex < out[j].LocalIfIndex
		}
		return out[i].Source < out[j].Source
	})
	return out
}

func neighborState(n Neighbor) string {
	switch {
	case n.LocalPort == "":
		return NeighborLocalUnresolved
	case n.RemoteChassisMAC == "" || n.RemotePort == "":
		return NeighborRemoteUnverified
	}
	return NeighborResolvable
}

// markConflicts: several different remote devices on one local port (by
// chassis MAC where known, else by name) cannot all be right; none of
// them is submitted.
func markConflicts(list []Neighbor) {
	remotes := map[int]map[string]bool{}
	for _, n := range list {
		if n.LocalPort == "" {
			continue
		}
		key := n.RemoteChassisMAC
		if key == "" {
			key = "name:" + hostKey(n.RemoteName)
		}
		if remotes[n.LocalIfIndex] == nil {
			remotes[n.LocalIfIndex] = map[string]bool{}
		}
		remotes[n.LocalIfIndex][key] = true
	}
	for i, n := range list {
		if n.LocalPort == "" || len(remotes[n.LocalIfIndex]) < 2 {
			continue
		}
		// An LLDP MAC and a CDP name of the same device differ in kind,
		// not in device: compare names when both sides have one.
		if lldpCDPSameName(list, n.LocalIfIndex) {
			continue
		}
		list[i].State = NeighborConflict
	}
}

func lldpCDPSameName(list []Neighbor, ifIndex int) bool {
	macs, names := map[string]bool{}, map[string]bool{}
	for _, n := range list {
		if n.LocalIfIndex != ifIndex || n.LocalPort == "" {
			continue
		}
		if n.RemoteChassisMAC != "" {
			macs[n.RemoteChassisMAC] = true
		}
		names[hostKey(n.RemoteName)] = true
	}
	return len(macs) <= 1 && len(names) == 1
}

// hostKey compares neighbour names only for conflict detection (never for
// identity): lower case, without a CDP "(serial)" suffix or a domain.
func hostKey(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if i := strings.IndexByte(name, '('); i > 0 {
		name = name[:i]
	}
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	return name
}
