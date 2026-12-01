package inventory

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// B0-3: stack members, modules and the hardware a port is on.
//
// Rules (DATA-MODEL "Stack 与模块身份"):
//   - Components are recorded with validity windows per (class, slot); a
//     usable serial is active in one place only (unique index).
//   - A serial seen in another slot of the same device is a move or a
//     renumber; a different serial in a slot is a replacement; a usable
//     serial that is no longer reported (slot reported without one) is
//     missing evidence: the old window stays open, the ports on it are
//     frozen and a review is opened. Unreported components close only on a
//     complete component inventory.
//   - A port is bound to the serial of the component it was observed on.
//     The same name on a different serial is different hardware: the old
//     port is retired (absent, its name key freed, history kept) and a new
//     port identity is created. History is never carried over.

// componentState is what applyComponents established for one component of
// the observation.
type componentState struct {
	class, slot, scope, serial string
	// frozen: evidence missing or contradictory; its ports keep their
	// mapping until the evidence is restored or the review is resolved.
	frozen bool
}

type componentRow struct {
	class, slot, serial, model, role string
}

func componentScope(obs identity.Observation) string {
	if v := obs.ResolveVendor().Canonical; v != "" {
		return v
	}
	return "unscoped"
}

// memberView adds stack membership to the resolver's view: the owners of
// the observation's member keys and the members of every device referenced.
func memberView(ctx context.Context, tx *sql.Tx, ws string, obs identity.Observation, view *identity.View, ids map[string]bool) error {
	view.MemberOwners = map[identity.ComponentKey][]string{}
	view.StackMembers = map[string][]string{}
	for _, key := range obs.MemberKeys() {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT device_id FROM device_components
			WHERE workspace_id=? AND scope=? AND serial=? AND class='stack_member' AND valid_to IS NULL ORDER BY device_id`, ws, key.Scope, key.Serial)
		if err != nil {
			return err
		}
		owners, err := scanStrings(rows)
		if err != nil {
			return err
		}
		view.MemberOwners[key] = owners
		for _, id := range owners {
			ids[id] = true
		}
	}
	for id := range ids {
		rows, err := tx.QueryContext(ctx, `SELECT serial FROM device_components
			WHERE workspace_id=? AND device_id=? AND class='stack_member' AND valid_to IS NULL AND serial <> '' ORDER BY serial`, ws, id)
		if err != nil {
			return err
		}
		members, err := scanStrings(rows)
		if err != nil {
			return err
		}
		view.StackMembers[id] = members
	}
	return nil
}

// applyComponents records the observation's components for device and
// returns the state of each reported component by ID().
func applyComponents(ctx context.Context, tx *sql.Tx, ws, device string, obs identity.Observation, now string, result *IngestResult) (map[string]componentState, error) {
	states := map[string]componentState{}
	if len(obs.Components) == 0 {
		return states, nil
	}
	scope := componentScope(obs)
	problems := obs.ComponentProblems()
	current := map[string]componentRow{} // ID -> active row
	bySerial := map[string]string{}      // active serial -> ID
	rows, err := tx.QueryContext(ctx, `SELECT class, slot, serial, model, role FROM device_components
		WHERE workspace_id=? AND device_id=? AND valid_to IS NULL`, ws, device)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r componentRow
		if err := rows.Scan(&r.class, &r.slot, &r.serial, &r.model, &r.role); err != nil {
			rows.Close()
			return nil, err
		}
		id := r.class + ":" + r.slot
		current[id] = r
		if r.serial != "" {
			bySerial[r.serial] = id
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	closed := map[string]componentRow{} // serial -> closed row (for events)
	opened := map[string]componentRow{}
	closeRow := func(id string) error {
		r := current[id]
		if _, err := tx.ExecContext(ctx, `UPDATE device_components SET valid_to=? WHERE workspace_id=? AND device_id=? AND class=? AND slot=? AND valid_to IS NULL`,
			now, ws, device, r.class, r.slot); err != nil {
			return err
		}
		delete(current, id)
		if r.serial != "" {
			delete(bySerial, r.serial)
			closed[r.serial] = r
		}
		return nil
	}
	reviewComponent := func(conflictType, reason string, c identity.Component, candidates ...string) error {
		_, _, err := recordReview(ctx, tx, ws, "device", conflictType, reason, append([]string{device}, candidates...),
			[]string{"component=" + c.ID(), "serial=" + c.NormalSerial()}, map[string]any{"management_address": obs.ManagementAddress, "component": c}, now)
		result.PortReviews++
		return err
	}
	reported := map[string]bool{}
	ordered := append([]identity.Component{}, obs.Components...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ID() < ordered[j].ID() })
	for _, c := range ordered {
		id := c.ID()
		reported[id] = true
		state := componentState{class: c.Class, slot: c.Slot, scope: scope, serial: c.NormalSerial()}
		if why, bad := problems[id]; bad {
			state.frozen = true
			states[id] = state
			if err := reviewComponent(identity.ConflictComponent, "contradictory component evidence: "+why, c); err != nil {
				return nil, err
			}
			continue
		}
		cur, has := current[id]
		serial := c.NormalSerial()
		switch {
		case serial == "" && has && cur.serial != "":
			// A known serial is no longer reported: continuity of this
			// hardware cannot be proven either way.
			state.frozen, state.serial = true, cur.serial
			states[id] = state
			if err := reviewComponent(identity.ConflictComponentEvidence, "component serial no longer reported; continuity unproven", c); err != nil {
				return nil, err
			}
			continue
		case has && cur.serial == serial:
			if cur.model != "" && c.Model != "" && cur.model != c.Model && serial != "" {
				state.frozen = true
				states[id] = state
				if err := reviewComponent(identity.ConflictComponent, "same serial reported with a different model", c); err != nil {
					return nil, err
				}
				continue
			}
			if cur.role != c.Role || (c.Model != "" && cur.model != c.Model) {
				if err := closeRow(id); err != nil {
					return nil, err
				}
				delete(closed, serial) // a role change is not a departure
				if cur.role == identity.RoleActive || c.Role == identity.RoleActive {
					if err := appendEvent(ctx, tx, ws, now, "stack_role_changed", device, map[string]any{"slot": c.Slot,
						"from_role": cur.role, "to_role": c.Role}); err != nil {
						return nil, err
					}
				}
			} else {
				states[id] = state
				continue
			}
		default:
			if serial != "" {
				var owner string
				err := tx.QueryRowContext(ctx, `SELECT device_id FROM device_components WHERE workspace_id=? AND scope=? AND serial=? AND valid_to IS NULL AND device_id<>?`,
					ws, scope, serial, device).Scan(&owner)
				if err == nil && scope != "unscoped" {
					state.frozen = true
					states[id] = state
					if err := reviewComponent(identity.ConflictComponent, "component serial is active on another device", c, owner); err != nil {
						return nil, err
					}
					continue
				} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				if other, ok := bySerial[serial]; ok && other != id {
					if err := closeRow(other); err != nil {
						return nil, err
					}
				}
			}
			if has {
				if err := closeRow(id); err != nil {
					return nil, err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO device_components (workspace_id, device_id, class, slot, scope, serial, model, role, source, valid_from)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, ws, device, c.Class, c.Slot, scope, serial, c.Model, c.Role, obs.Source, now); err != nil {
			return nil, err
		}
		row := componentRow{class: c.Class, slot: c.Slot, serial: serial, model: c.Model, role: c.Role}
		current[id] = row
		if serial != "" {
			bySerial[serial] = id
			if _, wasClosed := closed[serial]; !wasClosed || closed[serial].slot != c.Slot {
				opened[serial] = row
			} else {
				delete(closed, serial) // reopened in the same slot (role/model change)
			}
		}
		states[id] = state
	}
	if obs.CompleteComponents {
		ids := make([]string, 0, len(current))
		for id := range current {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if !reported[id] {
				if err := closeRow(id); err != nil {
					return nil, err
				}
			}
		}
	}
	return states, componentEvents(ctx, tx, ws, device, now, closed, opened)
}

// componentEvents classifies the window changes by serial: a serial closed
// in one slot and opened in another was moved or renumbered; closed only
// means left or replaced; opened only means joined or installed.
func componentEvents(ctx context.Context, tx *sql.Tx, ws, device, now string, closed, opened map[string]componentRow) error {
	serials := map[string]bool{}
	for s := range closed {
		serials[s] = true
	}
	for s := range opened {
		serials[s] = true
	}
	list := make([]string, 0, len(serials))
	for s := range serials {
		list = append(list, s)
	}
	sort.Strings(list)
	for _, s := range list {
		c, wasClosed := closed[s]
		o, wasOpened := opened[s]
		var kind string
		detail := map[string]any{IdentityDetailKey: map[string]any{"serial": s}}
		switch {
		case wasClosed && wasOpened:
			kind = "component_moved"
			if c.class == identity.ComponentStackMember {
				kind = "stack_member_renumbered"
			}
			detail["class"], detail["from_slot"], detail["to_slot"] = c.class, c.slot, o.slot
		case wasClosed:
			kind = "component_left"
			detail["class"], detail["slot"] = c.class, c.slot
		default:
			kind = "component_joined"
			detail["class"], detail["slot"] = o.class, o.slot
		}
		if err := appendEvent(ctx, tx, ws, now, kind, device, detail); err != nil {
			return err
		}
	}
	return nil
}

// portHardware decides what to do with an existing port observed on
// component state st: keep it, bind it (first evidence), freeze it, or
// retire it because the hardware changed.
type portHardwareAction int

const (
	hardwareKeep portHardwareAction = iota
	hardwareBind
	hardwareFreeze
	hardwareReplaced
)

func portHardware(ctx context.Context, tx *sql.Tx, ws, port string, st componentState) (portHardwareAction, error) {
	if st.frozen {
		return hardwareFreeze, nil
	}
	var slot, serial string
	err := tx.QueryRowContext(ctx, `SELECT slot, serial FROM port_components WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, ws, port).Scan(&slot, &serial)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if st.serial == "" {
			return hardwareKeep, nil
		}
		// First component evidence for this port: absence of earlier
		// evidence is not evidence of a change.
		return hardwareBind, nil
	case err != nil:
		return 0, err
	case st.serial == "":
		// The port was on known hardware that is no longer identified.
		return hardwareFreeze, nil
	case serial == st.serial:
		if slot != st.slot {
			return hardwareBind, nil // same hardware, renumbered slot
		}
		return hardwareKeep, nil
	default:
		return hardwareReplaced, nil
	}
}

func bindPortComponent(ctx context.Context, tx *sql.Tx, ws, port string, st componentState, now string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE port_components SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port); err != nil {
		return err
	}
	if st.serial == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO port_components (workspace_id, port_id, class, slot, scope, serial, valid_from) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ws, port, st.class, st.slot, st.scope, st.serial, now)
	return err
}

// retirePort ends a port identity whose hardware was replaced: it becomes
// absent, its name key is freed for the new hardware's port, and its ifIndex
// mapping, component binding, LAG membership and active links end. Business
// bindings stay on the retired port (visible as bound to an absent port);
// moving them is a configuration decision.
func retirePort(ctx context.Context, tx *sql.Tx, ws, device, port, key, now string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE ports SET state='absent', name_key=?, updated_at=? WHERE workspace_id=? AND id=?`,
		key+"#retired:"+port, now, ws, port); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE port_index_map SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE port_components SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE lag_members SET valid_to=? WHERE workspace_id=? AND (member_port_id=? OR lag_port_id=?) AND valid_to IS NULL`,
		now, ws, port, port); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM links WHERE workspace_id=? AND state='active' AND (a_port_id=? OR b_port_id=?)`, ws, port, port)
	if err != nil {
		return err
	}
	links, err := scanStrings(rows)
	if err != nil {
		return err
	}
	for _, id := range links {
		if _, err := tx.ExecContext(ctx, `UPDATE links SET state='expired', expires_at=? WHERE workspace_id=? AND id=?`, now, ws, id); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, ws, now, "link_expired", id, map[string]any{"reason": "port hardware replaced"}); err != nil {
			return err
		}
	}
	var bindings int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM port_bindings WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, ws, port).Scan(&bindings); err != nil {
		return err
	}
	return appendEvent(ctx, tx, ws, now, "port_hardware_replaced", port, map[string]any{"device": device, "name_key": key,
		"active_bindings_kept_on_retired_port": bindings})
}

// portBoundSerial reports whether a port is bound to an identified serial.
func portBoundSerial(ctx context.Context, tx *sql.Tx, ws, port string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM port_components WHERE workspace_id=? AND port_id=? AND valid_to IS NULL AND serial <> ''`, ws, port).Scan(&n)
	return n > 0, err
}

// freezePort keeps a port's identity, hardware binding and LAG membership
// unchanged while its hardware evidence is missing (B0-R04). Its active
// ifIndex mapping ends now ("ifindex_unverified"): metrics of the frozen
// period are not attributed to it, and a later observation with the same
// hardware opens a new mapping window. reason, when not empty, opens (or
// merges into) a port review.
func freezePort(ctx context.Context, tx *sql.Tx, ws, port, now string, result *IngestResult, obs identity.Observation, key string, itf identity.Interface, reason string) error {
	res, err := tx.ExecContext(ctx, `UPDATE port_index_map SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := appendEvent(ctx, tx, ws, now, "ifindex_unverified", port, map[string]any{"if_index_reported": itf.IfIndex}); err != nil {
			return err
		}
	}
	result.PortsFrozen++
	if reason == "" {
		return nil
	}
	if _, _, err := recordReview(ctx, tx, ws, "port", identity.ConflictComponentEvidence, reason, []string{port},
		[]string{"name=" + key, "component=" + itf.Component}, map[string]any{"management_address": obs.ManagementAddress, "name": itf.Name, "component": itf.Component}, now); err != nil {
		return err
	}
	result.PortReviews++
	return nil
}

// freezeAmbiguousIndex handles a port whose interface shares its ifIndex
// with another interface of the same walk (B0-R11): the port's current
// mapping window ends and, once per ifIndex, a review records the walk.
func freezeAmbiguousIndex(ctx context.Context, tx *sql.Tx, ws, device, port, now string, result *IngestResult, obs identity.Observation, itf identity.Interface, reason string) error {
	res, err := tx.ExecContext(ctx, `UPDATE port_index_map SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if err := appendEvent(ctx, tx, ws, now, "ifindex_unverified", port, map[string]any{"if_index_reported": itf.IfIndex, "reason": "duplicate in walk"}); err != nil {
			return err
		}
	}
	result.PortsFrozen++
	if reason == "" {
		return nil
	}
	var names []string
	for _, other := range obs.Interfaces {
		if other.IfIndex == itf.IfIndex {
			names = append(names, other.Name)
		}
	}
	sort.Strings(names)
	if _, _, err := recordReview(ctx, tx, ws, "port", identity.ConflictDuplicateIfIndex, reason, []string{device},
		[]string{"if_index=" + strconv.Itoa(itf.IfIndex), "names=" + strings.Join(names, ",")},
		map[string]any{"management_address": obs.ManagementAddress, "if_index": itf.IfIndex, "names": names}, now); err != nil {
		return err
	}
	result.PortReviews++
	return nil
}
