// Package inventory persists stable device, port and link identity and their
// history. It applies identity.Resolve decisions inside one write
// transaction and never deletes history.
package inventory

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

// Repository is the inventory store.
type Repository struct {
	store *storage.Store
}

// New returns a repository on store.
func New(store *storage.Store) *Repository { return &Repository{store: store} }

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// NewID returns a random identifier with prefix.
func NewID(prefix string) string {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		panic(err) // crypto/rand failure is unrecoverable
	}
	return prefix + "_" + hex.EncodeToString(raw)
}

// IngestResult summarises an applied observation.
type IngestResult struct {
	Decision      identity.Decision `json:"decision"`
	ReviewID      string            `json:"review_id,omitempty"`
	PortsCreated  int               `json:"ports_created"`
	IndexChanges  int               `json:"index_changes"`
	PortsAbsent   int               `json:"ports_absent"`
	PortReviews   int               `json:"port_reviews"`
	Unmapped      int               `json:"unmapped_interfaces"`
	AddressClosed bool              `json:"address_closed"`
}

// Ingest resolves and applies one observation for workspace ws.
func (r *Repository) Ingest(ctx context.Context, ws string, obs identity.Observation) (IngestResult, error) {
	if err := obs.Validate(); err != nil {
		return IngestResult{}, apperr.Wrap(apperr.CodeBadRequest, "invalid observation", err)
	}
	var result IngestResult
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		if err := requireWorkspace(ctx, tx, ws); err != nil {
			return err
		}
		view, err := buildView(ctx, tx, ws, obs)
		if err != nil {
			return err
		}
		decision := identity.Resolve(obs, view)
		result.Decision = decision
		now := ts(obs.ObservedAt)
		switch decision.Action {
		case identity.ActionReview:
			id, err := recordReview(ctx, tx, ws, "device", decision.Reason, decision.Candidates, obs, now)
			result.ReviewID = id
			if err != nil {
				return err
			}
			return appendEvent(ctx, tx, ws, now, "identity_review", id, map[string]any{"reason": decision.Reason, "candidates": decision.Candidates})
		case identity.ActionCreate:
			id := NewID("dev")
			result.Decision.DeviceID = id
			display := obs.Hostname
			if display == "" {
				display = obs.ManagementAddress
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, 'active', ?, ?, ?)`, ws, id, obs.Kind, obs.Role, decision.IdentityState, display, now, now); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "device_created", id, map[string]any{"identity_state": decision.IdentityState, "reason": decision.Reason}); err != nil {
				return err
			}
		case identity.ActionAttach:
			if _, err := tx.ExecContext(ctx, `UPDATE devices SET identity_state='verified', lifecycle='active', updated_at=? WHERE workspace_id=? AND id=?`,
				now, ws, decision.DeviceID); err != nil {
				return err
			}
		}
		deviceID := result.Decision.DeviceID
		if decision.ReleaseFrom != "" {
			closed, err := closeAddress(ctx, tx, ws, decision.ReleaseFrom, obs.ManagementAddress, now)
			if err != nil {
				return err
			}
			result.AddressClosed = closed
			if err := appendEvent(ctx, tx, ws, now, "address_reassigned", deviceID, map[string]any{
				"address": obs.ManagementAddress, "from_device": decision.ReleaseFrom}); err != nil {
				return err
			}
		}
		if err := recordEvidence(ctx, tx, ws, deviceID, obs, now); err != nil {
			return err
		}
		if err := recordAddress(ctx, tx, ws, deviceID, obs, now); err != nil {
			return err
		}
		return applyPorts(ctx, tx, ws, deviceID, obs, now, &result)
	})
	return result, err
}

func requireWorkspace(ctx context.Context, tx *sql.Tx, ws string) error {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspaces WHERE id=?`, ws).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	return err
}

func buildView(ctx context.Context, tx *sql.Tx, ws string, obs identity.Observation) (identity.View, error) {
	view := identity.View{ByStrongKey: map[identity.Key][]string{}, Devices: map[string]identity.Candidate{}}
	ids := map[string]bool{}
	for _, key := range obs.StrongKeys() {
		rows, err := tx.QueryContext(ctx, `SELECT device_id FROM device_evidence
			WHERE workspace_id=? AND kind=? AND scope=? AND value=? AND confidence='strong' AND valid_to IS NULL`,
			ws, key.Kind, key.Scope, key.Value)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return view, err
			}
			view.ByStrongKey[key] = append(view.ByStrongKey[key], id)
			ids[id] = true
		}
		rows.Close()
	}
	err := tx.QueryRowContext(ctx, `SELECT device_id FROM management_addresses WHERE workspace_id=? AND address=? AND valid_to IS NULL`,
		ws, obs.ManagementAddress).Scan(&view.AddressHolder)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return view, err
	}
	if view.AddressHolder != "" {
		ids[view.AddressHolder] = true
	}
	if obs.Hostname != "" {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT device_id FROM device_evidence
			WHERE workspace_id=? AND kind='hostname' AND value=? AND valid_to IS NULL`, ws, obs.Hostname)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return view, err
			}
			view.HostnameMatch = append(view.HostnameMatch, id)
			ids[id] = true
		}
		rows.Close()
	}
	for id := range ids {
		candidate := identity.Candidate{DeviceID: id}
		if err := tx.QueryRowContext(ctx, `SELECT identity_state FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&candidate.IdentityState); err != nil {
			return view, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT kind, scope, value, confidence FROM device_evidence
			WHERE workspace_id=? AND device_id=? AND valid_to IS NULL AND kind IN ('serial', 'chassis_id', 'sys_object_id')`, ws, id)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			var kind, scope, value, confidence string
			if err := rows.Scan(&kind, &scope, &value, &confidence); err != nil {
				rows.Close()
				return view, err
			}
			if kind == identity.KindSysObjectID {
				candidate.SysObjectID = value
			} else if confidence == "strong" {
				candidate.StrongKeys = append(candidate.StrongKeys, identity.Key{Kind: kind, Scope: scope, Value: value})
			}
		}
		rows.Close()
		view.Devices[id] = candidate
	}
	return view, nil
}

func recordReview(ctx context.Context, tx *sql.Tx, ws, subject, reason string, candidates []string, observation any, now string) (string, error) {
	if candidates == nil {
		candidates = []string{}
	}
	candidateJSON, _ := json.Marshal(candidates)
	observationJSON, err := json.Marshal(observation)
	if err != nil {
		return "", err
	}
	// Deduplicate identical pending reviews so repeated polls do not flood.
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM identity_reviews WHERE workspace_id=? AND subject=? AND reason=? AND candidates=? AND state='pending'
		AND json_extract(observation, '$.management_address') IS json_extract(?, '$.management_address')`,
		ws, subject, reason, string(candidateJSON), string(observationJSON)).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	id := NewID("rev")
	_, err = tx.ExecContext(ctx, `INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`, ws, id, subject, reason, string(candidateJSON), string(observationJSON), now)
	return id, err
}

func appendEvent(ctx context.Context, tx *sql.Tx, ws, at, kind, subject string, detail map[string]any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO inventory_events (workspace_id, seq, at, kind, subject_id, detail)
		VALUES (?, (SELECT ifnull(max(seq), 0) + 1 FROM inventory_events WHERE workspace_id=?), ?, ?, ?, ?)`,
		ws, ws, at, kind, subject, string(raw))
	return err
}

func closeAddress(ctx context.Context, tx *sql.Tx, ws, device, address, now string) (bool, error) {
	res, err := tx.ExecContext(ctx, `UPDATE management_addresses SET valid_to=? WHERE workspace_id=? AND device_id=? AND address=? AND valid_to IS NULL`,
		now, ws, device, address)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// recordEvidence keeps one active row per (kind, scope); a changed value
// closes the previous window and opens a new one.
func recordEvidence(ctx context.Context, tx *sql.Tx, ws, device string, obs identity.Observation, now string) error {
	type item struct{ kind, scope, value, confidence string }
	var items []item
	for _, key := range obs.StrongKeys() {
		items = append(items, item{key.Kind, key.Scope, key.Value, "strong"})
	}
	if obs.SysObjectID != "" {
		items = append(items, item{identity.KindSysObjectID, "", obs.SysObjectID, "weak"})
	}
	if obs.Hostname != "" {
		items = append(items, item{identity.KindHostname, "", obs.Hostname, "weak"})
	}
	if !obs.ChassisVerified && identity.UsableChassisMAC(obs.ChassisID) {
		// An unverified chassis MAC is history only, never identity.
		items = append(items, item{identity.KindChassisID, "unverified", identity.NormalizeMAC(obs.ChassisID), "weak"})
	}
	for _, it := range items {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT value FROM device_evidence WHERE workspace_id=? AND device_id=? AND kind=? AND scope=? AND valid_to IS NULL`,
			ws, device, it.kind, it.scope).Scan(&current)
		if err == nil && current == it.value {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE device_evidence SET valid_to=? WHERE workspace_id=? AND device_id=? AND kind=? AND scope=? AND valid_to IS NULL`,
				now, ws, device, it.kind, it.scope); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, it.kind+"_changed", device, map[string]any{"from": current, "to": it.value}); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO device_evidence (workspace_id, device_id, kind, scope, value, confidence, source, valid_from)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, ws, device, it.kind, it.scope, it.value, it.confidence, obs.Source, now); err != nil {
			return fmt.Errorf("record %s evidence: %w", it.kind, err)
		}
		if it.kind == identity.KindHostname {
			if _, err := tx.ExecContext(ctx, `UPDATE devices SET display_name=? WHERE workspace_id=? AND id=?`, it.value, ws, device); err != nil {
				return err
			}
		}
	}
	return nil
}

func recordAddress(ctx context.Context, tx *sql.Tx, ws, device string, obs identity.Observation, now string) error {
	var current string
	err := tx.QueryRowContext(ctx, `SELECT address FROM management_addresses WHERE workspace_id=? AND device_id=? AND valid_to IS NULL`,
		ws, device).Scan(&current)
	if err == nil && current == obs.ManagementAddress {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if _, err := closeAddress(ctx, tx, ws, device, current, now); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, ws, now, "address_changed", device, map[string]any{"from": current, "to": obs.ManagementAddress}); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO management_addresses (workspace_id, device_id, address, source, valid_from) VALUES (?, ?, ?, ?, ?)`,
		ws, device, obs.ManagementAddress, obs.Source, now)
	return err
}

type existingPort struct {
	id, kind, state string
}

func applyPorts(ctx context.Context, tx *sql.Tx, ws, device string, obs identity.Observation, now string, result *IngestResult) error {
	ports := map[string]existingPort{}
	rows, err := tx.QueryContext(ctx, `SELECT id, name_key, kind, state FROM ports WHERE workspace_id=? AND device_id=?`, ws, device)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p existingPort
		var key string
		if err := rows.Scan(&p.id, &key, &p.kind, &p.state); err != nil {
			rows.Close()
			return err
		}
		ports[key] = p
	}
	rows.Close()

	keyCount := map[string]int{}
	for _, itf := range obs.Interfaces {
		keyCount[identity.NormalizePortName(itf.Name)]++
	}
	seen := map[string]bool{}
	byName := map[string]string{} // name key -> port id, for LAG membership
	for _, itf := range obs.Interfaces {
		key := identity.NormalizePortName(itf.Name)
		if key == "" {
			result.Unmapped++
			continue
		}
		if keyCount[key] > 1 {
			// Two interfaces claim one name: ambiguous, map neither.
			result.Unmapped++
			if keyCount[key] > 0 {
				keyCount[key] = -1
				if _, err := recordReview(ctx, tx, ws, "port", "duplicate interface name in one walk", []string{device},
					map[string]any{"management_address": obs.ManagementAddress, "name": itf.Name}, now); err != nil {
					return err
				}
				result.PortReviews++
			}
			continue
		}
		if keyCount[key] < 0 {
			result.Unmapped++
			continue
		}
		kind := identity.ClassifyPort(itf.Type, itf.Name)
		seen[key] = true
		existing, ok := ports[key]
		if ok && existing.kind != identity.PortUnknown && kind != identity.PortUnknown && existing.kind != kind {
			if _, err := tx.ExecContext(ctx, `UPDATE ports SET state='conflict', updated_at=? WHERE workspace_id=? AND id=?`, now, ws, existing.id); err != nil {
				return err
			}
			if _, err := recordReview(ctx, tx, ws, "port", "port name reused with a different interface kind", []string{existing.id},
				map[string]any{"management_address": obs.ManagementAddress, "name": itf.Name, "kind": kind}, now); err != nil {
				return err
			}
			result.PortReviews++
			continue
		}
		portID := existing.id
		if !ok {
			portID = NewID("port")
			if _, err := tx.ExecContext(ctx, `INSERT INTO ports (workspace_id, device_id, id, name_key, display_name, kind, state, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 'present', ?, ?)`, ws, device, portID, key, itf.Name, kind, now, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO port_names (workspace_id, port_id, name, valid_from) VALUES (?, ?, ?, ?)`, ws, portID, itf.Name, now); err != nil {
				return err
			}
			result.PortsCreated++
		} else if existing.state != "present" && existing.state != "conflict" {
			if _, err := tx.ExecContext(ctx, `UPDATE ports SET state='present', updated_at=? WHERE workspace_id=? AND id=?`, now, ws, portID); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "port_returned", portID, map[string]any{"name": itf.Name}); err != nil {
				return err
			}
		}
		if ok && existing.state == "conflict" {
			continue // conflicted ports keep their mapping frozen until reviewed
		}
		byName[key] = portID
		if err := recordDisplayName(ctx, tx, ws, portID, itf.Name, now); err != nil {
			return err
		}
		changed, err := mapIndex(ctx, tx, ws, device, portID, itf.IfIndex, obs.BootEpoch, now)
		if err != nil {
			return err
		}
		if changed {
			result.IndexChanges++
		}
	}
	for _, itf := range obs.Interfaces {
		if itf.LagParent == "" {
			continue
		}
		lag, member := byName[identity.NormalizePortName(itf.LagParent)], byName[identity.NormalizePortName(itf.Name)]
		if lag == "" || member == "" {
			continue
		}
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM lag_members WHERE workspace_id=? AND lag_port_id=? AND member_port_id=? AND valid_to IS NULL`,
			ws, lag, member).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := tx.ExecContext(ctx, `UPDATE lag_members SET valid_to=? WHERE workspace_id=? AND member_port_id=? AND valid_to IS NULL`, now, ws, member); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO lag_members (workspace_id, device_id, lag_port_id, member_port_id, valid_from) VALUES (?, ?, ?, ?, ?)`,
				ws, device, lag, member, now); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	if obs.CompleteInterfaces {
		keys := make([]string, 0, len(ports))
		for key := range ports {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			p := ports[key]
			if seen[key] || p.state != "present" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ports SET state='absent', updated_at=? WHERE workspace_id=? AND id=?`, now, ws, p.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE port_index_map SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, p.id); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "port_absent", p.id, map[string]any{"name_key": key}); err != nil {
				return err
			}
			result.PortsAbsent++
		}
	}
	return nil
}

func recordDisplayName(ctx context.Context, tx *sql.Tx, ws, port, name, now string) error {
	var current string
	err := tx.QueryRowContext(ctx, `SELECT name FROM port_names WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, ws, port).Scan(&current)
	if err == nil && current == name {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE port_names SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO port_names (workspace_id, port_id, name, valid_from) VALUES (?, ?, ?, ?)`, ws, port, name, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ports SET display_name=?, updated_at=? WHERE workspace_id=? AND id=?`, name, now, ws, port)
	return err
}

// mapIndex binds ifIndex to port for the current boot epoch. An ifIndex held
// by another port is released first: ifIndex is never identity.
func mapIndex(ctx context.Context, tx *sql.Tx, ws, device, port string, ifIndex int, epoch, now string) (bool, error) {
	var currentIndex int
	var currentEpoch string
	err := tx.QueryRowContext(ctx, `SELECT if_index, boot_epoch FROM port_index_map WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`,
		ws, port).Scan(&currentIndex, &currentEpoch)
	if err == nil && currentIndex == ifIndex && currentEpoch == epoch {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	had := err == nil
	if _, err := tx.ExecContext(ctx, `UPDATE port_index_map SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, port); err != nil {
		return false, err
	}
	var holder string
	err = tx.QueryRowContext(ctx, `SELECT port_id FROM port_index_map WHERE workspace_id=? AND device_id=? AND if_index=? AND valid_to IS NULL`,
		ws, device, ifIndex).Scan(&holder)
	if err == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE port_index_map SET valid_to=? WHERE workspace_id=? AND port_id=? AND valid_to IS NULL`, now, ws, holder); err != nil {
			return false, err
		}
		if err := appendEvent(ctx, tx, ws, now, "ifindex_released", holder, map[string]any{"if_index": ifIndex, "to_port": port}); err != nil {
			return false, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO port_index_map (workspace_id, device_id, port_id, if_index, boot_epoch, valid_from) VALUES (?, ?, ?, ?, ?, ?)`,
		ws, device, port, ifIndex, epoch, now); err != nil {
		return false, err
	}
	if had {
		if err := appendEvent(ctx, tx, ws, now, "ifindex_changed", port, map[string]any{
			"from": currentIndex, "to": ifIndex, "from_epoch": currentEpoch, "to_epoch": epoch}); err != nil {
			return false, err
		}
	}
	return had, nil
}

// LinkObservation is one LLDP/CDP neighbour report.
type LinkObservation struct {
	ObservedAt      time.Time     `json:"observed_at"`
	Source          string        `json:"source"`
	LocalDeviceID   string        `json:"local_device_id"`
	LocalPort       string        `json:"local_port"`
	RemoteChassisID string        `json:"remote_chassis_id"`
	RemotePort      string        `json:"remote_port"`
	HoldTime        time.Duration `json:"hold_time"`
}

// LinkResult reports the applied neighbour observation.
type LinkResult struct {
	LinkID   string   `json:"link_id,omitempty"`
	Replaced []string `json:"replaced,omitempty"`
	ReviewID string   `json:"review_id,omitempty"`
	Reason   string   `json:"reason"`
}

// IngestLink resolves both ends to stable ports. The remote side must be
// identified by verified chassis evidence held by exactly one device;
// otherwise the observation goes to review. A port's previous active link to
// a different peer is expired (rewire) — never extended.
func (r *Repository) IngestLink(ctx context.Context, ws string, obs LinkObservation) (LinkResult, error) {
	if obs.Source != "lldp" && obs.Source != "cdp" {
		return LinkResult{}, apperr.New(apperr.CodeBadRequest, "link source must be lldp or cdp")
	}
	if obs.HoldTime <= 0 || obs.HoldTime > 24*time.Hour || obs.ObservedAt.IsZero() {
		return LinkResult{}, apperr.New(apperr.CodeBadRequest, "link hold time and observed_at are required")
	}
	var result LinkResult
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		now := ts(obs.ObservedAt)
		review := func(reason string, candidates ...string) error {
			id, err := recordReview(ctx, tx, ws, "link", reason, candidates, map[string]any{"management_address": obs.LocalDeviceID + "/" + obs.LocalPort, "link": obs}, now)
			result.ReviewID, result.Reason = id, reason
			return err
		}
		localPort, err := presentPort(ctx, tx, ws, obs.LocalDeviceID, obs.LocalPort)
		if err != nil {
			return err
		}
		if localPort == "" {
			return review("local port is not a known present port", obs.LocalDeviceID)
		}
		chassis := identity.NormalizeMAC(obs.RemoteChassisID)
		rows, err := tx.QueryContext(ctx, `SELECT device_id FROM device_evidence WHERE workspace_id=? AND kind='chassis_id' AND scope='' AND value=? AND confidence='strong' AND valid_to IS NULL`, ws, chassis)
		if err != nil {
			return err
		}
		var remotes []string
		for rows.Next() {
			var id string
			rows.Scan(&id)
			remotes = append(remotes, id)
		}
		rows.Close()
		if len(remotes) != 1 {
			return review("remote chassis is not verified for exactly one device", remotes...)
		}
		remotePort, err := presentPort(ctx, tx, ws, remotes[0], obs.RemotePort)
		if err != nil {
			return err
		}
		if remotePort == "" {
			return review("remote port is not a known present port", remotes[0])
		}
		if remotePort == localPort {
			return review("link endpoints resolve to the same port", obs.LocalDeviceID)
		}
		a, b := localPort, remotePort
		aDev, bDev := obs.LocalDeviceID, remotes[0]
		if b < a {
			a, b, aDev, bDev = b, a, bDev, aDev
		}
		expires := ts(obs.ObservedAt.Add(obs.HoldTime))
		// Rewire: active links on either port to another peer expire now.
		rows, err = tx.QueryContext(ctx, `SELECT id FROM links WHERE workspace_id=? AND state='active'
			AND (a_port_id IN (?, ?) OR b_port_id IN (?, ?)) AND NOT (a_port_id=? AND b_port_id=?)`, ws, a, b, a, b, a, b)
		if err != nil {
			return err
		}
		var stale []string
		for rows.Next() {
			var id string
			rows.Scan(&id)
			stale = append(stale, id)
		}
		rows.Close()
		for _, id := range stale {
			if _, err := tx.ExecContext(ctx, `UPDATE links SET state='expired', expires_at=? WHERE workspace_id=? AND id=?`, now, ws, id); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "link_rewired", id, map[string]any{"replaced_by_ports": []string{a, b}}); err != nil {
				return err
			}
		}
		result.Replaced = stale
		var linkID string
		err = tx.QueryRowContext(ctx, `SELECT id FROM links WHERE workspace_id=? AND a_port_id=? AND b_port_id=? AND state='active'`, ws, a, b).Scan(&linkID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			linkID = NewID("link")
			if _, err := tx.ExecContext(ctx, `INSERT INTO links (workspace_id, id, a_device_id, a_port_id, b_device_id, b_port_id, state, first_seen, last_seen, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)`, ws, linkID, aDev, a, bDev, b, now, now, expires); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "link_created", linkID, map[string]any{"ports": []string{a, b}, "source": obs.Source}); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE links SET last_seen=max(last_seen, ?), expires_at=max(expires_at, ?) WHERE workspace_id=? AND id=?`,
				now, expires, ws, linkID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO link_evidence (workspace_id, link_id, source, observed_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
			ws, linkID, obs.Source, now, expires); err != nil {
			return err
		}
		result.LinkID, result.Reason = linkID, "resolved to stable ports"
		return nil
	})
	return result, err
}

func presentPort(ctx context.Context, tx *sql.Tx, ws, device, name string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM ports WHERE workspace_id=? AND device_id=? AND name_key=? AND state='present'`,
		ws, device, identity.NormalizePortName(name)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ExpireLinks marks links whose evidence ran out as expired. Missing evidence
// never extends an edge, and nothing is deleted.
func (r *Repository) ExpireLinks(ctx context.Context, ws string, now time.Time) (int, error) {
	var n int64
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM links WHERE workspace_id=? AND state='active' AND expires_at < ?`, ws, ts(now))
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			rows.Scan(&id)
			ids = append(ids, id)
		}
		rows.Close()
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE links SET state='expired' WHERE workspace_id=? AND id=?`, ws, id); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, ts(now), "link_expired", id, map[string]any{}); err != nil {
				return err
			}
		}
		n = int64(len(ids))
		return nil
	})
	return int(n), err
}

// BindPort records a business binding; earlier bindings stay as history.
func (r *Repository) BindPort(ctx context.Context, ws, serviceID, portID, role, source string, at time.Time) error {
	switch role {
	case "primary", "standby", "member":
	default:
		return apperr.New(apperr.CodeBadRequest, "invalid binding role")
	}
	return r.store.Write(ctx, func(tx *sql.Tx) error {
		var device string
		err := tx.QueryRowContext(ctx, `SELECT device_id FROM ports WHERE workspace_id=? AND id=?`, ws, portID).Scan(&device)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.New(apperr.CodeNotFound, "port not found in workspace")
		}
		if err != nil {
			return err
		}
		now := ts(at)
		if _, err := tx.ExecContext(ctx, `UPDATE port_bindings SET valid_to=? WHERE workspace_id=? AND service_id=? AND role=? AND valid_to IS NULL AND role <> 'member'`,
			now, ws, serviceID, role); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO port_bindings (workspace_id, service_id, device_id, port_id, role, source, valid_from) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			ws, serviceID, device, portID, role, source, now); err != nil {
			if strings.Contains(err.Error(), "FOREIGN KEY") {
				return apperr.New(apperr.CodeNotFound, "service not found in workspace")
			}
			return err
		}
		return appendEvent(ctx, tx, ws, now, "port_bound", portID, map[string]any{"service": serviceID, "role": role})
	})
}

// CreateService adds a business service.
func (r *Repository) CreateService(ctx context.Context, ws, name, kind, redundancy string, at time.Time) (string, error) {
	id := NewID("svc")
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO business_services (workspace_id, id, name, kind, redundancy, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			ws, id, name, kind, redundancy, ts(at))
		return err
	})
	return id, err
}
