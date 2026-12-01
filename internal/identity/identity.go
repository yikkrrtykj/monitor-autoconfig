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
	// Component is the ID() of the stack member or module the interface is
	// on (B0-3); empty when the source does not report it.
	Component string `json:"component,omitempty"`
}

// Observation is a single device observation from one source.
type Observation struct {
	ObservedAt        time.Time `json:"observed_at"`
	Source            string    `json:"source"`
	ManagementAddress string    `json:"management_address"`
	Hostname          string    `json:"hostname,omitempty"`
	SysObjectID       string    `json:"sys_object_id,omitempty"`
	Vendor            string    `json:"vendor,omitempty"`
	Serial            string    `json:"serial,omitempty"`
	ChassisID         string    `json:"chassis_id,omitempty"`
	// ChassisIDSubtype is the LLDP chassis ID subtype; only "mac" can be identity.
	ChassisIDSubtype string      `json:"chassis_id_subtype,omitempty"`
	ChassisVerified  bool        `json:"chassis_verified,omitempty"`
	BootEpoch        string      `json:"boot_epoch"`
	Kind             string      `json:"kind"`
	Role             string      `json:"role"`
	Interfaces       []Interface `json:"interfaces,omitempty"`
	// CompleteInterfaces marks a full interface walk; only then may ports not
	// seen be marked absent (never deleted).
	CompleteInterfaces bool `json:"complete_interfaces,omitempty"`
	// Components are the stack members and modules reported (B0-3).
	Components []Component `json:"components,omitempty"`
	// CompleteComponents marks a full component inventory; only then may a
	// component not reported be closed (left or removed).
	CompleteComponents bool `json:"complete_components,omitempty"`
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
	for name, value := range map[string]string{"source": o.Source, "hostname": o.Hostname, "sys_object_id": o.SysObjectID,
		"vendor": o.Vendor, "serial": o.Serial, "chassis_id": o.ChassisID, "boot_epoch": o.BootEpoch} {
		if len(value) > 255 {
			return fmt.Errorf("%s is longer than 255 bytes", name)
		}
	}
	if o.ChassisIDSubtype != "" && !chassisSubtypes[o.ChassisIDSubtype] {
		return fmt.Errorf("invalid chassis_id_subtype %q", o.ChassisIDSubtype)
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
		if len(itf.Component) > 80 {
			return fmt.Errorf("interface component reference too long")
		}
	}
	if err := validateComponents(o); err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, c := range o.Components {
		ids[c.ID()] = true
	}
	for _, itf := range o.Interfaces {
		if itf.Component != "" && !ids[itf.Component] {
			return fmt.Errorf("interface %q references an unknown component", itf.Name)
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

// StrongKeys returns the strong identity keys the observation proves. A
// serial is identity only within a canonical vendor scope (vendor registry);
// a chassis ID only when verified and of the LLDP MAC address subtype.
func (o Observation) StrongKeys() []Key {
	var keys []Key
	if vendor := o.ResolveVendor(); vendor.Canonical != "" && UsableSerial(o.Serial) {
		keys = append(keys, Key{Kind: KindSerial, Scope: vendor.Canonical, Value: strings.ToUpper(strings.TrimSpace(o.Serial))})
	}
	if o.ChassisVerified && o.ChassisIDSubtype == ChassisSubtypeMAC && UsableChassisMAC(o.ChassisID) {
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
	Hostname      string // active hostname evidence, if any
}

// View is everything the resolver may consult.
type View struct {
	ByStrongKey   map[Key][]string     // strong key -> device ids holding it actively
	AddressHolder string               // device holding the observation's address actively, if any
	HostnameMatch []string             // devices whose current hostname equals the observation's
	Devices       map[string]Candidate // every device referenced above
	// MemberOwners maps a scoped serial to the devices holding it as an
	// active stack member (B0-3).
	MemberOwners map[ComponentKey][]string
	// StackMembers lists each referenced device's active member serials.
	StackMembers map[string][]string
}

// Action is the resolver outcome.
type Action string

const (
	ActionAttach Action = "attach"
	ActionCreate Action = "create"
	ActionReview Action = "review"
	// ActionRefresh updates a provisional device under the weak continuity
	// rule without changing its identity state.
	ActionRefresh Action = "refresh"
)

// Conflict types recorded on reviews (DATA-MODEL "待确认身份").
const (
	ConflictMultipleStrong     = "multiple_strong_matches"
	ConflictSameKind           = "same_kind_conflict"
	ConflictModelMismatch      = "model_mismatch"
	ConflictDeviceInConflict   = "device_in_conflict"
	ConflictProvisionalStrong  = "provisional_strong_claim"
	ConflictWeakOnly           = "weak_only_match"
	ConflictVendor             = "vendor_conflict"
	ConflictDuplicateInterface = "duplicate_interface_name"
	ConflictPortKind           = "port_kind_conflict"
	ConflictLinkLocal          = "link_local_unresolved"
	ConflictLinkRemote         = "link_remote_unresolved"
	ConflictLinkSamePort       = "link_same_port"
)

// Decision is the deterministic resolver output.
type Decision struct {
	Action        Action   `json:"action"`
	DeviceID      string   `json:"device_id,omitempty"`
	IdentityState string   `json:"identity_state,omitempty"`
	ReleaseFrom   string   `json:"release_address_from,omitempty"`
	Reason        string   `json:"reason"`
	ConflictType  string   `json:"conflict_type,omitempty"`
	Candidates    []string `json:"candidates,omitempty"`
	// MarkConflict lists devices whose identity becomes 'conflict' until a
	// human resolves the review (fail closed for later observations too).
	MarkConflict []string `json:"mark_conflict,omitempty"`
	// Continuity records why an attach or refresh is the same device.
	Continuity string `json:"continuity,omitempty"`
}

func review(conflictType, reason string, candidates ...string) Decision {
	d := reviewOf(reason, candidates...)
	d.ConflictType = conflictType
	return d
}

func reviewOf(reason string, candidates ...string) Decision {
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
	// B0-3: devices holding the observation's chassis serial or one of its
	// stack member serials as an active stack member.
	memberOwners := map[string]bool{}
	for _, key := range o.MemberKeys() {
		for _, id := range view.MemberOwners[key] {
			memberOwners[id] = true
		}
	}
	candidates := map[string]bool{}
	for _, id := range matchedIDs {
		candidates[id] = true
	}
	for id := range memberOwners {
		candidates[id] = true
	}
	var candidateIDs []string
	for id := range candidates {
		candidateIDs = append(candidateIDs, id)
	}
	sort.Strings(candidateIDs)

	if vendor := o.ResolveVendor(); vendor.Conflict && UsableSerial(o.Serial) {
		// sysObjectID and vendor text name different vendors: the serial has
		// no trustworthy scope. Nothing is attached or created.
		return review(ConflictVendor, "sysObjectID and vendor text disagree; serial scope unknown",
			append(append([]string{}, matchedIDs...), view.AddressHolder)...)
	}
	switch {
	case len(matchedIDs) > 1:
		d := review(ConflictMultipleStrong, "strong evidence matches multiple devices", matchedIDs...)
		d.MarkConflict = matchedIDs
		return d
	case len(candidateIDs) > 1:
		d := review(ConflictStackMember, "stack member serials belong to several devices", candidateIDs...)
		d.MarkConflict = candidateIDs
		return d
	case len(candidateIDs) == 1:
		device := view.Devices[candidateIDs[0]]
		if device.IdentityState == "conflict" {
			return review(ConflictDeviceInConflict, "matched device has an unresolved identity conflict", device.DeviceID)
		}
		stack := stackContinuity(o, view, device.DeviceID)
		if len(matchedIDs) == 0 {
			// Matched only through stack membership.
			if !o.IsStack() {
				return review(ConflictStackMember, "a standalone device reports the serial of another device's stack member", device.DeviceID)
			}
			if !stack {
				return review(ConflictStackContinuity, "stack members overlap a known stack but continuity is not proven", device.DeviceID)
			}
		}
		for _, held := range device.StrongKeys {
			for _, seen := range keys {
				// Same kind, different value or different vendor scope: e.g.
				// chassis unchanged but serial changed (supervisor swap, stack
				// switchover, replacement, misreport). Never auto-inherit,
				// except a stack switchover whose continuity is proven by its
				// members (B0-3).
				if held.Kind == seen.Kind && (held.Value != seen.Value || held.Scope != seen.Scope) && !stack {
					d := review(ConflictSameKind, "conflicting strong evidence of the same kind", device.DeviceID)
					d.MarkConflict = []string{device.DeviceID}
					return d
				}
			}
		}
		if device.SysObjectID != "" && o.SysObjectID != "" && device.SysObjectID != o.SysObjectID && !stack {
			d := review(ConflictModelMismatch, "strong evidence matches a device of a different model", device.DeviceID)
			d.MarkConflict = []string{device.DeviceID}
			return d
		}
		decision := Decision{Action: ActionAttach, DeviceID: device.DeviceID, IdentityState: "verified",
			Reason: "matched by strong evidence", Continuity: "strong"}
		if stack && (len(matchedIDs) == 0 || stackChanged(o, device)) {
			decision.Reason, decision.Continuity = "stack continuity proven by its members", "stack"
		}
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
			return review(ConflictProvisionalStrong, "provisional device at this address cannot be proven to be the same device", holder)
		}
		return Decision{Action: ActionCreate, IdentityState: "verified", Reason: "new strong identity"}
	}
	if holder := view.AddressHolder; holder != "" && weakContinuity(o, view, holder) {
		return Decision{Action: ActionRefresh, DeviceID: holder, IdentityState: "provisional", Continuity: "weak_consistent",
			Reason: "provisional device re-observed with identical weak evidence; identity unchanged"}
	}
	if view.AddressHolder != "" || len(view.HostnameMatch) > 0 {
		return review(ConflictWeakOnly, "only weak evidence (address or hostname) matches existing devices",
			append([]string{view.AddressHolder}, view.HostnameMatch...)...)
	}
	return Decision{Action: ActionCreate, IdentityState: "provisional", Reason: "no strong evidence; new provisional device"}
}

// weakContinuity is the only rule that lets weak evidence update an existing
// device (Owner decision F-09): the device is provisional with no strong
// evidence, it holds the observed address, its hostname is non-empty and
// equal to the observation's and matches no other device, and the
// sysObjectID is identical (both may be absent). The update never changes
// identity_state, never merges history and never touches a verified device.
func weakContinuity(o Observation, view View, holder string) bool {
	device, ok := view.Devices[holder]
	if !ok || device.IdentityState != "provisional" || len(device.StrongKeys) > 0 {
		return false
	}
	if o.Hostname == "" || device.Hostname != o.Hostname || len(view.HostnameMatch) != 1 || view.HostnameMatch[0] != holder {
		return false
	}
	return device.SysObjectID == o.SysObjectID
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
