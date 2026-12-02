package snmp

import (
	"strconv"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
)

// ObservationSource is the intake source of this collector.
const ObservationSource = "snmp"

// TargetMeta is the operator-declared part of an observation: SNMP cannot
// tell a device's role in the event network.
type TargetMeta struct {
	Address string
	Kind    string
	Role    string
}

// Conversion is a report turned into an intake delivery.
type Conversion struct {
	// OK is false when the run produced no observation (identity GET
	// failed): nothing is submitted, and nothing is inferred.
	OK       bool
	Quality  string
	Epoch    string
	Verdict  string
	Envelope intake.Envelope
	// Gaps counts evidence gaps by fixed reason (bounded label set).
	Gaps map[string]int
}

// Gap reasons.
const (
	GapIfNumberMismatch   = "if_number_mismatch"
	GapStackSerial        = "stack_member_serial_missing"
	GapEntityChassisCount = "entity_chassis_ambiguous"
	// B1-R05 hardware port evidence.
	GapEntityAliasUnavailable  = "entity_alias_unavailable"     // stack without an alias mapping
	GapEntityAliasIncomplete   = "entity_alias_incomplete"      // mapping or ENTITY tree not fully read
	GapPortContainment         = "port_containment_unproven"    // alias entity not under exactly one member
	GapEntityAliasConflict     = "entity_alias_conflict"        // one ifIndex on several members
	GapInterfaceComponentUnmap = "interface_component_unmapped" // physical interface without evidence
)

// maxContainmentDepth bounds the ENTITY containment walk (loops and
// absurd trees are unproven, never followed).
const maxContainmentDepth = 16

// Quality derives the intake quality of a run from its sections:
// complete only when every requested section is a full statement.
func (r Report) Quality() string {
	q := intake.QualityComplete
	for _, s := range r.Sections {
		switch s.Status {
		case SectionComplete, SectionEmpty, SectionUnsupported, SectionNotRequested:
		case SectionTimeout:
			return intake.QualityTimeout
		case SectionError:
			q = intake.QualityError
		case SectionTruncated, SectionParseError:
			if q == intake.QualityComplete {
				q = intake.QualityPartial
			}
		}
	}
	return q
}

// Convert builds the intake envelope. Interfaces are complete only when
// the IF-MIB section is complete, non-empty and agrees with ifNumber; the
// run quality can withdraw that again (intake does). Component inventory
// is never claimed complete in B1 (device capability is Unknown).
func Convert(ws, collector string, meta TargetMeta, r Report, epochs *EpochTracker) Conversion {
	conv := Conversion{Gaps: map[string]int{}}
	if !r.SystemOK {
		return conv
	}
	conv.OK = true
	conv.Quality = r.Quality()
	conv.Epoch, conv.Verdict = epochs.Resolve(ws+"|"+meta.Address, r.Finished, r.System.UptimeTicks)
	obs := identity.Observation{
		ObservedAt: r.Finished.UTC(), Source: ObservationSource, ManagementAddress: meta.Address,
		Hostname: r.System.SysName, SysObjectID: r.System.SysObjectID, Vendor: identity.VendorFromOID(r.System.SysObjectID),
		BootEpoch: conv.Epoch, Kind: meta.Kind, Role: meta.Role,
	}
	if r.LocalChassis.Subtype == 4 && identity.UsableChassisMAC(r.LocalChassis.ID) {
		// The agent's own lldpLocChassisId read over the authenticated
		// session: verified, MAC subtype.
		obs.ChassisID, obs.ChassisIDSubtype, obs.ChassisVerified = r.LocalChassis.ID, identity.ChassisSubtypeMAC, true
	}
	byIndex := map[int]IfRow{}
	for _, itf := range r.Interfaces {
		byIndex[itf.IfIndex] = itf
	}
	components := stackComponents(r, conv.Gaps)
	if len(components) == 0 {
		obs.Serial = chassisSerial(r, conv.Gaps)
	}
	obs.Components = components
	placed := interfaceComponents(r, components, conv.Gaps)
	for _, itf := range r.Interfaces {
		row := identity.Interface{IfIndex: itf.IfIndex, Name: itf.Name, Type: itf.Type}
		if p, ok := byIndex[itf.LagParent]; ok && itf.LagParent > 0 {
			row.LagParent = p.Name
		}
		if placed != nil {
			row.Component = placed[itf.IfIndex]
			if row.Component == "" && physicalIfType(itf.Type) {
				conv.Gaps[GapInterfaceComponentUnmap]++
			}
		}
		obs.Interfaces = append(obs.Interfaces, row)
	}
	ifs := r.Sections[CapIfMIB]
	if ifs.Status == SectionComplete && len(r.Interfaces) > 0 {
		if r.System.IfNumber == len(r.Interfaces) {
			obs.CompleteInterfaces = true
		} else {
			conv.Gaps[GapIfNumberMismatch]++
			if conv.Quality == intake.QualityComplete {
				conv.Quality = intake.QualityPartial
			}
		}
	}
	conv.Envelope = intake.Envelope{Workspace: ws, Collector: collector, Quality: conv.Quality, Observation: obs}
	return conv
}

// chassisSerial is the serial of the single top-level chassis entity; with
// zero or several chassis there is no device serial (evidence gap).
func chassisSerial(r Report, gaps map[string]int) string {
	if !r.Sections[CapEntity].Usable() {
		return ""
	}
	var serials []string
	for _, e := range r.Entities {
		if e.Class == entClassChassis && e.ContainedIn == 0 {
			serials = append(serials, e.Serial)
		}
	}
	if len(serials) != 1 {
		if len(serials) > 1 {
			gaps[GapEntityChassisCount]++
		}
		return ""
	}
	return serials[0]
}

// stackComponents maps StackWise members (with ENTITY serial and model at
// the member's entPhysicalIndex) to B0 components. Only a usable
// StackWise section with more than one member is a stack.
func stackComponents(r Report, gaps map[string]int) []identity.Component {
	if !r.Sections[CapStackWise].Usable() || len(r.Stack) < 2 {
		return nil
	}
	ents := map[int]EntityRow{}
	if r.Sections[CapEntity].Usable() {
		for _, e := range r.Entities {
			ents[e.Index] = e
		}
	}
	var out []identity.Component
	for _, m := range r.Stack {
		role := ""
		switch m.Role {
		case 1:
			role = identity.RoleActive
		case 4:
			role = identity.RoleStandby
		case 2:
			role = identity.RoleMember
		default:
			continue // notMember or unknown: not part of the stack
		}
		c := identity.Component{Class: identity.ComponentStackMember, Slot: strconv.Itoa(m.Number), Role: role}
		if e, ok := ents[m.EntPhysicalIndex]; ok {
			c.Serial, c.Model = e.Serial, e.Model
		}
		if !c.UsableSerial() {
			gaps[GapStackSerial]++
		}
		out = append(out, c)
	}
	if len(out) > identity.MaxComponents {
		return nil
	}
	return out
}

// interfaceComponents places interfaces on stack members from verified
// hardware evidence only (B1-R05): the ENTITY alias mapping names the port
// entity of an ifIndex, and the containment tree must lead from it to
// exactly one StackWise member's entity. Names and stack numbers are never
// used. Without a complete ENTITY tree and alias mapping nothing is placed
// (nil); an ifIndex whose evidence is missing, broken or contradictory
// stays unplaced, which B0 treats as missing hardware evidence.
func interfaceComponents(r Report, components []identity.Component, gaps map[string]int) map[int]string {
	if len(components) == 0 {
		return nil
	}
	if r.Sections[CapEntity].Status != SectionComplete {
		gaps[GapEntityAliasIncomplete]++
		return nil
	}
	switch r.EntityAliasStatus {
	case SectionComplete:
	case SectionEmpty, SectionUnsupported, "":
		gaps[GapEntityAliasUnavailable]++
		return nil
	default:
		gaps[GapEntityAliasIncomplete]++
		return nil
	}
	emitted := map[string]bool{}
	for _, c := range components {
		emitted[c.ID()] = true
	}
	member := map[int]string{}
	ambiguous := map[int]bool{}
	for _, m := range r.Stack {
		id := identity.Component{Class: identity.ComponentStackMember, Slot: strconv.Itoa(m.Number)}.ID()
		if !emitted[id] || m.EntPhysicalIndex <= 0 {
			continue
		}
		if prev, dup := member[m.EntPhysicalIndex]; dup && prev != id {
			ambiguous[m.EntPhysicalIndex] = true
		}
		member[m.EntPhysicalIndex] = id
	}
	parent := map[int]int{}
	for _, e := range r.Entities {
		parent[e.Index] = e.ContainedIn
	}
	// The whole chain up to the root must contain exactly one member: a
	// member nested in another member is contradictory evidence.
	memberOf := func(idx int) (string, bool) {
		found := ""
		for depth := 0; depth < maxContainmentDepth; depth++ {
			if ambiguous[idx] {
				return "", false
			}
			if id, ok := member[idx]; ok {
				if found != "" {
					return "", false
				}
				found = id
			}
			up, ok := parent[idx]
			if !ok {
				return "", false
			}
			if up <= 0 {
				return found, found != ""
			}
			idx = up
		}
		return "", false
	}
	// Every alias of an ifIndex must agree: one unproven or different
	// member makes the placement contradictory (order-independent).
	verdicts := map[int]map[string]bool{}
	for _, a := range r.EntityAliases {
		id, ok := memberOf(a.Physical)
		if !ok {
			gaps[GapPortContainment]++
		}
		if verdicts[a.IfIndex] == nil {
			verdicts[a.IfIndex] = map[string]bool{}
		}
		verdicts[a.IfIndex][id] = true
	}
	placed := map[int]string{}
	for idx, ids := range verdicts {
		if len(ids) > 1 {
			gaps[GapEntityAliasConflict]++
			continue
		}
		for id := range ids {
			if id != "" {
				placed[idx] = id
			}
		}
	}
	return placed
}

// physicalIfType reports interface types that sit on hardware (logical
// interfaces such as VLANs, LAGs and loopbacks are not expected to have a
// port entity).
func physicalIfType(t int) bool {
	switch t {
	case 6, 62, 69, 117: // ethernetCsmacd, fastEther, fastEtherFX, gigabitEthernet
		return true
	}
	return false
}
