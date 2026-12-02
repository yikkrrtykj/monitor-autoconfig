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
)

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
	for _, itf := range r.Interfaces {
		row := identity.Interface{IfIndex: itf.IfIndex, Name: itf.Name, Type: itf.Type}
		if p, ok := byIndex[itf.LagParent]; ok && itf.LagParent > 0 {
			row.LagParent = p.Name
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
