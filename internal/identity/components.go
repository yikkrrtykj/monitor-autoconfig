package identity

import (
	"fmt"
	"strings"
)

// Component classes (B0-3).
const (
	ComponentStackMember = "stack_member"
	ComponentModule      = "module"
)

// Stack member roles as reported by the source.
const (
	RoleActive  = "active"
	RoleStandby = "standby"
	RoleMember  = "member"
)

// Conflict types added in B0-3.
const (
	ConflictStackMember       = "stack_member_conflict"
	ConflictStackContinuity   = "stack_continuity_unproven"
	ConflictComponent         = "component_conflict"
	ConflictComponentEvidence = "component_evidence_missing"
	// ConflictDuplicateIfIndex: one ifIndex reported by several interfaces
	// of one walk (B0-R11).
	ConflictDuplicateIfIndex = "duplicate_if_index"
)

// MaxComponents bounds the components of one observation.
const MaxComponents = 256

// Component is one stack member or module reported by an observation
// (ENTITY-MIB style). Slot is the position as reported: the stack member
// number for a member, the bay path for a module. Interfaces reference a
// component by ID() in Interface.Component.
type Component struct {
	Class  string `json:"class"`
	Slot   string `json:"slot"`
	Serial string `json:"serial,omitempty"`
	Model  string `json:"model,omitempty"`
	// Role applies to stack members only.
	Role string `json:"role,omitempty"`
}

// ID is the reference interfaces use, e.g. "stack_member:2" or "module:2/1".
func (c Component) ID() string { return c.Class + ":" + c.Slot }

// UsableSerial reports whether the component's serial can serve as
// evidence (the chassis serial rules apply).
func (c Component) UsableSerial() bool { return UsableSerial(c.Serial) }

// NormalSerial is the stored form of a usable serial, "" otherwise.
func (c Component) NormalSerial() string {
	if !c.UsableSerial() {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(c.Serial))
}

func validateComponents(o Observation) error {
	if len(o.Components) > MaxComponents {
		return fmt.Errorf("too many components")
	}
	for _, c := range o.Components {
		switch c.Class {
		case ComponentStackMember, ComponentModule:
		default:
			return fmt.Errorf("invalid component class %q", c.Class)
		}
		if c.Slot == "" || len(c.Slot) > 64 || len(c.Serial) > 64 || len(c.Model) > 64 {
			return fmt.Errorf("component slot, serial or model out of bounds")
		}
		switch c.Role {
		case "":
		case RoleActive, RoleStandby, RoleMember:
			if c.Class != ComponentStackMember {
				return fmt.Errorf("only stack members carry a role")
			}
		default:
			return fmt.Errorf("invalid component role %q", c.Role)
		}
	}
	return nil
}

// ComponentProblems reports contradictions inside one observation: two
// components in one slot, or one serial in two places. Components named
// here are not applied and their ports are not re-bound.
func (o Observation) ComponentProblems() map[string]string {
	problems := map[string]string{}
	slots := map[string]int{}
	serials := map[string][]string{}
	for _, c := range o.Components {
		slots[c.ID()]++
		if s := c.NormalSerial(); s != "" {
			serials[s] = append(serials[s], c.ID())
		}
	}
	for id, n := range slots {
		if n > 1 {
			problems[id] = "duplicate slot"
		}
	}
	for _, ids := range serials {
		if len(ids) > 1 {
			for _, id := range ids {
				problems[id] = "serial reported in several places"
			}
		}
	}
	return problems
}

// StackMembers returns the usable member serials (stored form).
func (o Observation) StackMembers() []string {
	var out []string
	for _, c := range o.Components {
		if c.Class == ComponentStackMember {
			if s := c.NormalSerial(); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// IsStack reports whether the observation describes a stack (at least one
// member listed).
func (o Observation) IsStack() bool {
	for _, c := range o.Components {
		if c.Class == ComponentStackMember {
			return true
		}
	}
	return false
}

// ComponentKey identifies a serial in its vendor scope.
type ComponentKey struct {
	Scope  string
	Serial string
}

// MemberKeys returns the usable stack member serials of the observation and
// its chassis serial, scoped by the canonical vendor (none without a
// vendor: unscoped serials never identify anything). Module serials are not
// device identity (a spare module can move between devices).
func (o Observation) MemberKeys() []ComponentKey {
	vendor := o.ResolveVendor().Canonical
	if vendor == "" {
		return nil
	}
	seen := map[string]bool{}
	var keys []ComponentKey
	add := func(serial string) {
		if serial != "" && !seen[serial] {
			seen[serial] = true
			keys = append(keys, ComponentKey{Scope: vendor, Serial: serial})
		}
	}
	for _, c := range o.Components {
		if c.Class == ComponentStackMember {
			add(c.NormalSerial())
		}
	}
	if UsableSerial(o.Serial) {
		add(strings.ToUpper(strings.TrimSpace(o.Serial)))
	}
	return keys
}

// stackContinuity decides whether a stack observation is the same stack as
// device d although its chassis serial (the active member's serial on
// Cisco stacks) or chassis MAC changed. Continuity is proven only when:
//   - the observation lists stack members and d has known active members;
//   - the reported chassis serial is a known member of d (the new active
//     member was already part of this stack);
//   - at least half of d's known members are still reported;
//   - no reported member serial belongs to a different device.
//
// Anything else is not proof; the caller sends the observation to review.
func stackContinuity(o Observation, view View, d string) bool {
	known := view.StackMembers[d]
	if !o.IsStack() || len(known) == 0 {
		return false
	}
	knownSet := map[string]bool{}
	for _, s := range known {
		knownSet[s] = true
	}
	chassis := strings.ToUpper(strings.TrimSpace(o.Serial))
	if !UsableSerial(o.Serial) || !knownSet[chassis] {
		return false
	}
	still := 0
	for _, s := range o.StackMembers() {
		if knownSet[s] {
			still++
		}
	}
	if 2*still < len(known) {
		return false
	}
	for _, key := range o.MemberKeys() {
		for _, owner := range view.MemberOwners[key] {
			if owner != d {
				return false
			}
		}
	}
	return true
}

// stackChanged reports whether the observation's strong evidence differs
// from the device's (a switchover the members proved).
func stackChanged(o Observation, d Candidate) bool {
	for _, held := range d.StrongKeys {
		for _, seen := range o.StrongKeys() {
			if held.Kind == seen.Kind && (held.Value != seen.Value || held.Scope != seen.Scope) {
				return true
			}
		}
	}
	return false
}
