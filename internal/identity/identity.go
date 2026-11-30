// Package identity decides stable device and port identity from observations.
//
// The rules (DATA-MODEL.md "稳定身份规则") are deterministic and fail closed:
//
//   - Only strong evidence (chassis serial scoped by vendor, or a verified LLDP
//     chassis ID) can attach an observation to an existing device.
//   - Management IP, hostname, a single ifIndex or an unverified MAC never
//     merge history. Weak-only matches go to review.
//   - Conflicting or multi-device strong evidence goes to review.
//   - A new strong identity at an address held by a verified device is a
//     different device: the address moves, history does not.
//
// The package is pure: callers supply the candidate view and apply decisions.
package identity

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// Evidence kinds.
const (
	KindSerial      = "serial"
	KindChassisID   = "chassis_id"
	KindSysObjectID = "sys_object_id"
	KindHostname    = "hostname"
)

// Interface is one row of an interface walk.
type Interface struct {
	IfIndex   int    `json:"if_index"`
	Name      string `json:"name"`
	Type      int    `json:"if_type"`
	LagParent string `json:"lag_parent,omitempty"`
}

// Observation is a single device observation from one source.
type Observation struct {
	ObservedAt        time.Time   `json:"observed_at"`
	Source            string      `json:"source"`
	ManagementAddress string      `json:"management_address"`
	Hostname          string      `json:"hostname,omitempty"`
	SysObjectID       string      `json:"sys_object_id,omitempty"`
	Vendor            string      `json:"vendor,omitempty"`
	Serial            string      `json:"serial,omitempty"`
	ChassisID         string      `json:"chassis_id,omitempty"`
	ChassisVerified   bool        `json:"chassis_verified,omitempty"`
	BootEpoch         string      `json:"boot_epoch"`
	Kind              string      `json:"kind"`
	Role              string      `json:"role"`
	Interfaces        []Interface `json:"interfaces,omitempty"`
	// CompleteInterfaces marks a full interface walk; only then may ports not
	// seen be marked absent (never deleted).
	CompleteInterfaces bool `json:"complete_interfaces,omitempty"`
}

// Key is a strong identity key.
type Key struct {
	Kind  string `json:"kind"`
	Scope string `json:"scope"`
	Value string `json:"value"`
}

// Validate checks the observation shape.
func (o Observation) Validate() error {
	if o.ObservedAt.IsZero() {
		return fmt.Errorf("observed_at is required")
	}
	if o.Source == "" {
		return fmt.Errorf("source is required")
	}
	if _, err := netip.ParseAddr(o.ManagementAddress); err != nil {
		return fmt.Errorf("management_address must be an IP address")
	}
	if o.BootEpoch == "" {
		return fmt.Errorf("boot_epoch is required")
	}
	switch o.Kind {
	case "switch", "router", "firewall", "server", "ap", "unknown":
	default:
		return fmt.Errorf("invalid kind %q", o.Kind)
	}
	switch o.Role {
	case "core", "firewall", "stage", "access", "server", "ap", "other":
	default:
		return fmt.Errorf("invalid role %q", o.Role)
	}
	if len(o.Interfaces) > 4096 {
		return fmt.Errorf("too many interfaces")
	}
	for _, itf := range o.Interfaces {
		if itf.IfIndex <= 0 || itf.IfIndex > 1<<31-1 {
			return fmt.Errorf("invalid ifIndex %d", itf.IfIndex)
		}
		if len(itf.Name) > 128 {
			return fmt.Errorf("interface name too long")
		}
	}
	return nil
}

var placeholderSerials = map[string]bool{"": true, "0": true, "n/a": true, "na": true, "none": true,
	"unknown": true, "null": true, "default": true, "serial": true, "123456789": true}

// UsableSerial rejects empty, placeholder and repeated-character serials.
func UsableSerial(serial string) bool {
	clean := strings.ToLower(strings.TrimSpace(serial))
	if placeholderSerials[clean] || len(clean) < 4 {
		return false
	}
	return strings.Trim(clean, clean[:1]) != ""
}

// NormalizeMAC returns lower-case colon form or "" when invalid.
func NormalizeMAC(mac string) string {
	clean := strings.ToLower(strings.NewReplacer(":", "", "-", "", ".", "", " ", "").Replace(mac))
	if len(clean) != 12 {
		return ""
	}
	for _, r := range clean {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return ""
		}
	}
	parts := make([]string, 6)
	for i := range parts {
		parts[i] = clean[2*i : 2*i+2]
	}
	return strings.Join(parts, ":")
}

// UsableChassisMAC rejects zero, broadcast and multicast addresses.
func UsableChassisMAC(mac string) bool {
	norm := NormalizeMAC(mac)
	if norm == "" || norm == "00:00:00:00:00:00" || norm == "ff:ff:ff:ff:ff:ff" {
		return false
	}
	var first byte
	fmt.Sscanf(norm[:2], "%x", &first)
	return first&1 == 0
}

// StrongKeys returns the strong identity keys the observation proves.
func (o Observation) StrongKeys() []Key {
	var keys []Key
	vendor := strings.ToLower(strings.TrimSpace(o.Vendor))
	if vendor != "" && UsableSerial(o.Serial) {
		keys = append(keys, Key{Kind: KindSerial, Scope: vendor, Value: strings.ToUpper(strings.TrimSpace(o.Serial))})
	}
	if o.ChassisVerified && UsableChassisMAC(o.ChassisID) {
		keys = append(keys, Key{Kind: KindChassisID, Value: NormalizeMAC(o.ChassisID)})
	}
	return keys
}

// Candidate is an existing device as seen by the resolver.
type Candidate struct {
	DeviceID      string
	IdentityState string // verified, provisional, conflict
	StrongKeys    []Key  // active strong evidence
	SysObjectID   string // active sys_object_id evidence, if any
}

// View is everything the resolver may consult.
type View struct {
	ByStrongKey   map[Key][]string     // strong key -> device ids holding it actively
	AddressHolder string               // device holding the observation's address actively, if any
	HostnameMatch []string             // devices whose current hostname equals the observation's
	Devices       map[string]Candidate // every device referenced above
}

// Action is the resolver outcome.
type Action string

const (
	ActionAttach Action = "attach"
	ActionCreate Action = "create"
	ActionReview Action = "review"
)

// Decision is the deterministic resolver output.
type Decision struct {
	Action        Action   `json:"action"`
	DeviceID      string   `json:"device_id,omitempty"`
	IdentityState string   `json:"identity_state,omitempty"`
	ReleaseFrom   string   `json:"release_address_from,omitempty"`
	Reason        string   `json:"reason"`
	Candidates    []string `json:"candidates,omitempty"`
}

func review(reason string, candidates ...string) Decision {
	unique := map[string]bool{}
	var list []string
	for _, c := range candidates {
		if c != "" && !unique[c] {
			unique[c] = true
			list = append(list, c)
		}
	}
	sort.Strings(list)
	return Decision{Action: ActionReview, Reason: reason, Candidates: list}
}

// Resolve applies the identity rules. It never returns Attach based on weak
// evidence alone.
func Resolve(o Observation, view View) Decision {
	keys := o.StrongKeys()
	matched := map[string]bool{}
	for _, key := range keys {
		for _, id := range view.ByStrongKey[key] {
			matched[id] = true
		}
	}
	var matchedIDs []string
	for id := range matched {
		matchedIDs = append(matchedIDs, id)
	}
	sort.Strings(matchedIDs)

	switch {
	case len(matchedIDs) > 1:
		return review("strong evidence matches multiple devices", matchedIDs...)
	case len(matchedIDs) == 1:
		device := view.Devices[matchedIDs[0]]
		if device.IdentityState == "conflict" {
			return review("matched device has an unresolved identity conflict", device.DeviceID)
		}
		for _, held := range device.StrongKeys {
			for _, seen := range keys {
				if held.Kind == seen.Kind && held.Scope == seen.Scope && held.Value != seen.Value {
					return review("conflicting strong evidence of the same kind", device.DeviceID)
				}
			}
		}
		if device.SysObjectID != "" && o.SysObjectID != "" && device.SysObjectID != o.SysObjectID {
			return review("strong evidence matches a device of a different model", device.DeviceID)
		}
		decision := Decision{Action: ActionAttach, DeviceID: device.DeviceID, IdentityState: "verified",
			Reason: "matched by strong evidence"}
		if view.AddressHolder != "" && view.AddressHolder != device.DeviceID {
			decision.ReleaseFrom = view.AddressHolder
			decision.Reason = "matched by strong evidence; management address moved from another device"
		}
		return decision
	}

	// No strong match.
	if len(keys) > 0 {
		if holder := view.AddressHolder; holder != "" {
			if len(view.Devices[holder].StrongKeys) > 0 {
				return Decision{Action: ActionCreate, IdentityState: "verified", ReleaseFrom: holder,
					Reason: "new strong identity at an address reused from a different verified device"}
			}
			return review("provisional device at this address cannot be proven to be the same device", holder)
		}
		return Decision{Action: ActionCreate, IdentityState: "verified", Reason: "new strong identity"}
	}
	if view.AddressHolder != "" || len(view.HostnameMatch) > 0 {
		return review("only weak evidence (address or hostname) matches existing devices",
			append([]string{view.AddressHolder}, view.HostnameMatch...)...)
	}
	return Decision{Action: ActionCreate, IdentityState: "provisional", Reason: "no strong evidence; new provisional device"}
}

// RetirementEligible reports whether a device may ever enter an automatic
// retirement flow. Unknown, provisional and conflicting identities never may.
func RetirementEligible(identityState, lifecycle string) bool {
	return identityState == "verified" && lifecycle == "unreachable"
}

// Port kinds.
const (
	PortPhysical = "physical"
	PortLAG      = "lag"
	PortLogical  = "logical"
	PortUnknown  = "unknown"
)

var abbreviations = []struct{ short, long string }{
	{"hundredgige", "hundredgigabitethernet"}, {"fortygige", "fortygigabitethernet"},
	{"twentyfivegige", "twentyfivegigabitethernet"}, {"tengige", "tengigabitethernet"},
	{"hu", "hundredgigabitethernet"}, {"fo", "fortygigabitethernet"}, {"twe", "twentyfivegigabitethernet"},
	{"tw", "twogigabitethernet"}, {"te", "tengigabitethernet"}, {"gi", "gigabitethernet"},
	{"fa", "fastethernet"}, {"po", "port-channel"}, {"vl", "vlan"}, {"eth", "ethernet"}, {"lo", "loopback"},
	{"tu", "tunnel"},
}

// NormalizePortName returns the stable per-device port name key. Cisco-style
// abbreviations are expanded only when directly followed by a digit.
func NormalizePortName(name string) string {
	clean := strings.ToLower(strings.Join(strings.Fields(name), ""))
	if clean == "" {
		return ""
	}
	digit := strings.IndexFunc(clean, func(r rune) bool { return r >= '0' && r <= '9' })
	if digit <= 0 {
		return clean
	}
	prefix := clean[:digit]
	for _, a := range abbreviations {
		if prefix == a.short {
			return a.long + clean[digit:]
		}
	}
	return clean
}

// ClassifyPort derives the port kind from the IANA ifType and name.
func ClassifyPort(ifType int, name string) string {
	key := NormalizePortName(name)
	switch {
	case ifType == 161 || strings.HasPrefix(key, "port-channel") || strings.HasPrefix(key, "ae") && len(key) > 2 && key[2] >= '0' && key[2] <= '9':
		return PortLAG
	case ifType == 6 || ifType == 62 || ifType == 117:
		return PortPhysical
	case ifType == 24 || ifType == 53 || ifType == 131 || ifType == 135 || ifType == 136 ||
		strings.HasPrefix(key, "vlan") || strings.HasPrefix(key, "loopback") || strings.HasPrefix(key, "tunnel"):
		return PortLogical
	}
	return PortUnknown
}
