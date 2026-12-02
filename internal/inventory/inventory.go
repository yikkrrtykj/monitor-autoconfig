// Package inventory persists stable device, port and link identity, the
// observation log and their history. It applies identity.Resolve decisions
// inside one write transaction and never deletes identity history.
package inventory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Limits (DATA-MODEL "待确认身份", "观测记录").
const (
	// ObservationRetention bounds the observation log per Workspace.
	ObservationRetention = 50_000
	// ObservationMaxAge bounds observation age.
	ObservationMaxAge = 7 * 24 * time.Hour
)

// ObservationMaxBytes bounds the stored size of the observation log per
// Workspace (enforced by PruneObservations, newest rows kept). A variable
// only so tests can exercise the bound.
var ObservationMaxBytes int64 = 256 << 20

// MaxPendingReviews bounds pending reviews per Workspace; beyond it new
// conflicts are counted in workspace_state.review_overflow (a variable only
// so tests can exercise the bound).
var MaxPendingReviews = 10_000

// Repository is the inventory store.
type Repository struct {
	store *storage.Store
	now   func() time.Time
}

// New returns a repository on store.
func New(store *storage.Store) *Repository { return &Repository{store: store, now: time.Now} }

// WithClock returns a repository using now as the receive clock (tests).
func (r *Repository) WithClock(now func() time.Time) *Repository {
	return &Repository{store: r.store, now: now}
}

func ts(t time.Time) string { return timefmt.Format(t) }

func parseTS(v string) time.Time {
	t, _ := timefmt.Parse(v)
	return t
}

// NewID returns a random identifier with prefix.
func NewID(prefix string) string {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		panic(err) // crypto/rand failure is unrecoverable
	}
	return prefix + "_" + hex.EncodeToString(raw)
}

// Dispositions of an observation.
const (
	DispositionCreated     = "created"
	DispositionAttached    = "attached"
	DispositionRefreshed   = "provisional_refresh"
	DispositionIsolated    = "isolated"
	DispositionLate        = "late"
	continuityNone         = "none"
	continuityStrong       = "strong"
	continuityWeakConstant = "weak_consistent"
	continuityStack        = "stack"
)

// IngestResult summarises an applied observation.
type IngestResult struct {
	Decision       identity.Decision `json:"decision"`
	Disposition    string            `json:"disposition"`
	ObservationSeq int64             `json:"observation_seq"`
	ReviewID       string            `json:"review_id,omitempty"`
	ReviewOverflow bool              `json:"review_overflow,omitempty"`
	PortsCreated   int               `json:"ports_created"`
	IndexChanges   int               `json:"index_changes"`
	PortsAbsent    int               `json:"ports_absent"`
	PortReviews    int               `json:"port_reviews"`
	PortsReplaced  int               `json:"ports_replaced,omitempty"`
	PortsFrozen    int               `json:"ports_frozen,omitempty"`
	Unmapped       int               `json:"unmapped_interfaces"`
	AddressClosed  bool              `json:"address_closed"`
	// IsolationState is the IsolationState token of an isolated
	// observation, read in the ingest transaction (not part of the API).
	IsolationState string `json:"-"`
}

// Ingest resolves and applies one observation for workspace ws. Every
// observation is logged. Only strong evidence, or the weak continuity rule on
// a provisional device, may update an existing device; anything else is
// isolated with a review and never touches another device's history.
func (r *Repository) Ingest(ctx context.Context, ws string, obs identity.Observation) (IngestResult, error) {
	return r.IngestWith(ctx, ws, obs, IngestMeta{})
}

// IngestMeta is intake metadata (B0-6). A non-empty Fingerprint makes the
// observation idempotent: a delivery whose fingerprint is already logged in
// the Workspace changes nothing and reports the earlier entry.
type IngestMeta struct {
	Fingerprint string
	Collector   string
	Quality     string
	// ContentFingerprint identifies the content without the observation
	// time (B1-R03): the live view keeps when the content last changed.
	ContentFingerprint string
	// RequireActive refuses the write unless the Workspace is active,
	// checked inside the write transaction (B1-R04: a deactivated
	// Workspace takes no collected observation once its status commits).
	RequireActive bool
}

// DispositionDuplicate reports a repeated delivery (nothing applied).
const DispositionDuplicate = "duplicate"

// IngestWith is Ingest with intake metadata.
func (r *Repository) IngestWith(ctx context.Context, ws string, obs identity.Observation, meta IngestMeta) (IngestResult, error) {
	if meta.Quality == "" {
		meta.Quality = "unspecified"
	}
	if err := obs.Validate(); err != nil {
		return IngestResult{}, apperr.Wrap(apperr.CodeBadRequest, "invalid observation", err)
	}
	var result IngestResult
	received := r.now()
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		result = IngestResult{}
		if err := requireWorkspace(ctx, tx, ws); err != nil {
			return err
		}
		if meta.RequireActive {
			if err := requireCollectable(ctx, tx, ws); err != nil {
				return err
			}
		}
		if meta.Fingerprint != "" {
			var seq int64
			err := tx.QueryRowContext(ctx, `SELECT seq FROM device_observations WHERE workspace_id=? AND fingerprint=? ORDER BY seq LIMIT 1`, ws, meta.Fingerprint).Scan(&seq)
			if err == nil {
				result.Disposition, result.ObservationSeq = DispositionDuplicate, seq
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		ctx := withMeta(ctx, meta)
		view, err := buildView(ctx, tx, ws, obs)
		if err != nil {
			return err
		}
		decision := identity.Resolve(obs, view)
		result.Decision = decision
		now := ts(obs.ObservedAt)
		deviceID := decision.DeviceID
		// R-09: watermark of the observed address from its history. If any
		// other device was seen holding it, or released it, at or after
		// this observation, the observation is too old to move the address
		// (equal times: the state already recorded wins).
		holder, watermark, err := addressWatermark(ctx, tx, ws, obs.ManagementAddress, deviceID)
		if err != nil {
			return err
		}
		staleAddress := !watermark.IsZero() && !obs.ObservedAt.After(watermark)
		skipAddress := false
		switch decision.Action {
		case identity.ActionReview:
			id, overflow, err := recordReview(ctx, tx, ws, "device", decision.ConflictType, decision.Reason, decision.Candidates,
				reviewEvidenceKey(obs), obs, ts(received))
			if err != nil {
				return err
			}
			result.ReviewID, result.ReviewOverflow, result.Disposition = id, overflow, DispositionIsolated
			// The review always keeps the evidence; a device is marked
			// conflict only if this observation is not older than its
			// latest accepted observation (R-09).
			var marked, lateMarks []string
			for _, conflicted := range decision.MarkConflict {
				seen, err := deviceLastSeen(ctx, tx, ws, conflicted)
				if err != nil {
					return err
				}
				if obs.ObservedAt.Before(seen) {
					lateMarks = append(lateMarks, conflicted)
					continue
				}
				if _, err := tx.ExecContext(ctx, `UPDATE devices SET identity_state='conflict', updated_at=? WHERE workspace_id=? AND id=? AND identity_state <> 'conflict'`,
					ts(received), ws, conflicted); err != nil {
					return err
				}
				marked = append(marked, conflicted)
			}
			detail := map[string]any{"reason": decision.Reason, "conflict_type": decision.ConflictType, "candidates": decision.Candidates,
				"mark_conflict": marked}
			if len(lateMarks) > 0 {
				detail["late_not_marked"] = lateMarks
			}
			if err := appendEvent(ctx, tx, ws, ts(received), "identity_review", id, detail); err != nil {
				return err
			}
			seq, err := logObservation(ctx, tx, ws, obs, received, "", id, DispositionIsolated, continuityNone)
			result.ObservationSeq = seq
			if err != nil {
				return err
			}
			if result.IsolationState, err = isolationState(ctx, tx, ws, id, obs.ManagementAddress); err != nil {
				return err
			}
			_, err = storage.BumpState(ctx, tx, ws, received)
			return err
		case identity.ActionCreate:
			deviceID = NewID("dev")
			result.Decision.DeviceID = deviceID
			display := obs.Hostname
			if display == "" {
				display = obs.ManagementAddress
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at, last_seen_at)
				VALUES (?, ?, ?, ?, ?, 'active', ?, ?, ?, ?)`, ws, deviceID, obs.Kind, obs.Role, decision.IdentityState, display, now, now, now); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "device_created", deviceID, map[string]any{
				"identity_state": decision.IdentityState, "reason": decision.Reason}); err != nil {
				return err
			}
			result.Disposition = DispositionCreated
			if staleAddress {
				// A genuinely new identity, but the address was confirmed
				// by another device after this observation: the device is
				// created without taking the address (R-09).
				skipAddress = true
				if err := appendEvent(ctx, tx, ws, now, "late_address_not_applied", deviceID, map[string]any{
					"address": obs.ManagementAddress, "holder": holder}); err != nil {
					return err
				}
			}
		case identity.ActionAttach, identity.ActionRefresh:
			var lastSeen sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT last_seen_at FROM devices WHERE workspace_id=? AND id=?`, ws, deviceID).Scan(&lastSeen); err != nil {
				return err
			}
			if (lastSeen.Valid && obs.ObservedAt.Before(parseTS(lastSeen.String))) || staleAddress {
				// A late observation is kept but never rolls state back:
				// neither the device's own state nor an address another
				// device confirmed after it (R-09).
				seq, err := logObservation(ctx, tx, ws, obs, received, deviceID, "", DispositionLate, storedContinuity(decision.Continuity))
				result.ObservationSeq, result.Disposition = seq, DispositionLate
				return err
			}
			if decision.Action == identity.ActionAttach {
				if _, err := tx.ExecContext(ctx, `UPDATE devices SET identity_state='verified', lifecycle='active', updated_at=?, last_seen_at=? WHERE workspace_id=? AND id=?`,
					now, now, ws, deviceID); err != nil {
					return err
				}
				if decision.Continuity == continuityStack {
					if err := appendEvent(ctx, tx, ws, now, "stack_switchover", deviceID, map[string]any{"reason": decision.Reason}); err != nil {
						return err
					}
				}
				result.Disposition = DispositionAttached
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE devices SET lifecycle='active', updated_at=?, last_seen_at=? WHERE workspace_id=? AND id=? AND identity_state='provisional'`,
					now, now, ws, deviceID); err != nil {
					return err
				}
				result.Disposition = DispositionRefreshed
			}
		default:
			return fmt.Errorf("unknown identity action %q", decision.Action)
		}
		if decision.ReleaseFrom != "" && !skipAddress {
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
		if decision.Action != identity.ActionRefresh {
			// Under the weak continuity rule evidence and address are by
			// definition unchanged; nothing identity-bearing is written.
			if err := recordEvidence(ctx, tx, ws, deviceID, obs, now); err != nil {
				return err
			}
			if !skipAddress {
				if err := recordAddress(ctx, tx, ws, deviceID, obs, now); err != nil {
					return err
				}
			}
		}
		// Stable ports are written only from a strong identity (attach) or
		// for a device's own first observation (create). A weak-continuity
		// refresh never changes stable ports, ifIndex mappings or their
		// history (R-03): its interface detail goes to the observation log
		// and the device's live view only.
		if decision.Action != identity.ActionRefresh {
			comps, err := applyComponents(ctx, tx, ws, deviceID, obs, now, &result)
			if err != nil {
				return err
			}
			if err := applyPorts(ctx, tx, ws, deviceID, obs, comps, now, &result); err != nil {
				return err
			}
		}
		continuity := storedContinuity(decision.Continuity)
		seq, err := logObservation(ctx, tx, ws, obs, received, deviceID, "", result.Disposition, continuity)
		result.ObservationSeq = seq
		if err != nil {
			return err
		}
		confirmed := decision.Action == identity.ActionAttach || decision.Action == identity.ActionCreate
		if err := updateLiveView(ctx, tx, ws, deviceID, obs, received, seq, continuity, meta.ContentFingerprint, confirmed); err != nil {
			return err
		}
		_, err = storage.BumpState(ctx, tx, ws, received)
		return err
	})
	return result, err
}

// storedContinuity maps a decision's continuity to the stored vocabulary.
// Stack continuity is proven by member serials (strong evidence) and is
// stored as strong; the switchover itself is in the event log.
func storedContinuity(c string) string {
	switch c {
	case "":
		return continuityNone
	case continuityStack:
		return continuityStrong
	}
	return c
}

// observationEvidence is what the observation log keeps about identity. It is
// stored, never served by the API (field-level authorisation).
func observationEvidence(obs identity.Observation) string {
	vendor := obs.ResolveVendor()
	raw, _ := json.Marshal(map[string]any{
		"vendor_raw": obs.Vendor, "vendor_canonical": vendor.Canonical, "vendor_conflict": vendor.Conflict,
		"vendor_registry": identity.VendorRegistryVersion,
		"hostname":        obs.Hostname, "sys_object_id": obs.SysObjectID, "serial": obs.Serial,
		"chassis_id": obs.ChassisID, "chassis_id_subtype": obs.ChassisIDSubtype, "chassis_verified": obs.ChassisVerified,
		"boot_epoch": obs.BootEpoch, "kind": obs.Kind, "role": obs.Role, "complete_interfaces": obs.CompleteInterfaces,
		"components": obs.Components, "complete_components": obs.CompleteComponents,
	})
	return string(raw)
}

func logObservation(ctx context.Context, tx *sql.Tx, ws string, obs identity.Observation, received time.Time,
	deviceID, reviewID, disposition, continuity string) (int64, error) {
	var device, review any
	if deviceID != "" {
		device = deviceID
	}
	if reviewID != "" {
		review = reviewID
	}
	var seq int64
	meta := metaFrom(ctx)
	err := tx.QueryRowContext(ctx, `INSERT INTO device_observations (workspace_id, seq, observed_at, received_at, source, management_address,
		device_id, review_id, disposition, continuity, evidence, interface_count, boot_epoch, complete_interfaces, interfaces, fingerprint, collector, quality)
		VALUES (?, (SELECT ifnull(max(seq), 0) + 1 FROM device_observations WHERE workspace_id=?), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`,
		ws, ws, ts(obs.ObservedAt), ts(received), obs.Source, obs.ManagementAddress, device, review, disposition, continuity,
		observationEvidence(obs), len(obs.Interfaces), obs.BootEpoch, boolInt(obs.CompleteInterfaces), interfacesJSON(obs.Interfaces),
		meta.Fingerprint, meta.Collector, meta.Quality).Scan(&seq)
	return seq, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// interfacesJSON is the observed interface detail (bounded by Validate:
// at most 4096 interfaces, names at most 255 bytes).
func interfacesJSON(itfs []identity.Interface) string {
	if itfs == nil {
		itfs = []identity.Interface{}
	}
	raw, _ := json.Marshal(itfs)
	return string(raw)
}

// updateLiveView records the latest accepted observation of a device. Late
// observations never reach this point (they are logged as late). The
// content change time moves only when the content fingerprint changes (or
// is unknown); the identity confirmation time only on a strong attach or a
// creation (B1-R03).
func updateLiveView(ctx context.Context, tx *sql.Tx, ws, deviceID string, obs identity.Observation, received time.Time, seq int64,
	continuity, content string, confirmed bool) error {
	var confirmedAt any
	if confirmed {
		confirmedAt = ts(obs.ObservedAt)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO device_live_view (workspace_id, device_id, observation_seq, observed_at, received_at, source,
		boot_epoch, continuity, complete_interfaces, interfaces, last_success_at, content_fingerprint, content_changed_at, identity_confirmed_at, refresh_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT (workspace_id, device_id) DO UPDATE SET observation_seq=excluded.observation_seq, observed_at=excluded.observed_at,
		received_at=excluded.received_at, source=excluded.source, boot_epoch=excluded.boot_epoch, continuity=excluded.continuity,
		complete_interfaces=excluded.complete_interfaces, interfaces=excluded.interfaces,
		last_success_at=max(ifnull(device_live_view.last_success_at, ''), excluded.last_success_at),
		content_changed_at=CASE WHEN excluded.content_fingerprint<>'' AND excluded.content_fingerprint=device_live_view.content_fingerprint
			THEN device_live_view.content_changed_at ELSE excluded.content_changed_at END,
		content_fingerprint=excluded.content_fingerprint,
		identity_confirmed_at=ifnull(excluded.identity_confirmed_at, device_live_view.identity_confirmed_at),
		refresh_count=0
		WHERE excluded.observed_at >= device_live_view.observed_at`,
		ws, deviceID, seq, ts(obs.ObservedAt), ts(received), obs.Source, obs.BootEpoch, continuity,
		boolInt(obs.CompleteInterfaces), interfacesJSON(obs.Interfaces), ts(obs.ObservedAt), content, ts(obs.ObservedAt), confirmedAt)
	return err
}

// addressWatermark returns the latest time another device (not except) was
// seen holding address or released it: the last_seen_at of a current
// holder and the end of every closed window. It also returns the current
// holder, if any. History, not only current state, is used, so a released
// address cannot be taken back by an observation older than the release.
func addressWatermark(ctx context.Context, tx *sql.Tx, ws, address, except string) (string, time.Time, error) {
	var holder string
	err := tx.QueryRowContext(ctx, `SELECT device_id FROM management_addresses WHERE workspace_id=? AND address=? AND valid_to IS NULL`,
		ws, address).Scan(&holder)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, err
	}
	var latest sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT max(t) FROM (
		SELECT valid_to AS t FROM management_addresses WHERE workspace_id=? AND address=? AND device_id<>? AND valid_to IS NOT NULL
		UNION ALL
		SELECT d.last_seen_at FROM management_addresses a JOIN devices d ON d.workspace_id=a.workspace_id AND d.id=a.device_id
		WHERE a.workspace_id=? AND a.address=? AND a.device_id<>? AND a.valid_to IS NULL)`,
		ws, address, except, ws, address, except).Scan(&latest)
	if err != nil || !latest.Valid {
		return holder, time.Time{}, err
	}
	return holder, parseTS(latest.String), nil
}

// deviceLastSeen returns a device's latest accepted observation time.
func deviceLastSeen(ctx context.Context, tx *sql.Tx, ws, id string) (time.Time, error) {
	var seen sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT last_seen_at FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&seen)
	if err != nil || !seen.Valid {
		return time.Time{}, err
	}
	return parseTS(seen.String), nil
}

// requireCollectable refuses collected writes for a Workspace that is not
// active (B1-R04), inside the caller's write transaction.
func requireCollectable(ctx context.Context, tx *sql.Tx, ws string) error {
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	if err != nil {
		return err
	}
	if status != "active" {
		return apperr.New(apperr.CodeConflict, "workspace is not active; collected data is not accepted")
	}
	return nil
}

func requireWorkspace(ctx context.Context, tx *sql.Tx, ws string) error {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM workspaces WHERE id=?`, ws).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	return err
}

func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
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
		found, err := scanStrings(rows)
		if err != nil {
			return view, err
		}
		view.ByStrongKey[key] = found
		for _, id := range found {
			ids[id] = true
		}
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
			WHERE workspace_id=? AND kind='hostname' AND value=? AND valid_to IS NULL ORDER BY device_id`, ws, obs.Hostname)
		if err != nil {
			return view, err
		}
		if view.HostnameMatch, err = scanStrings(rows); err != nil {
			return view, err
		}
		for _, id := range view.HostnameMatch {
			ids[id] = true
		}
	}
	if err := memberView(ctx, tx, ws, obs, &view, ids); err != nil {
		return view, err
	}
	for id := range ids {
		candidate := identity.Candidate{DeviceID: id}
		if err := tx.QueryRowContext(ctx, `SELECT identity_state FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&candidate.IdentityState); err != nil {
			return view, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT kind, scope, value, confidence FROM device_evidence
			WHERE workspace_id=? AND device_id=? AND valid_to IS NULL AND kind IN ('serial', 'chassis_id', 'sys_object_id', 'hostname')`, ws, id)
		if err != nil {
			return view, err
		}
		for rows.Next() {
			var kind, scope, value, confidence string
			if err := rows.Scan(&kind, &scope, &value, &confidence); err != nil {
				rows.Close()
				return view, err
			}
			switch {
			case kind == identity.KindSysObjectID:
				candidate.SysObjectID = value
			case kind == identity.KindHostname:
				candidate.Hostname = value
			case confidence == "strong":
				candidate.StrongKeys = append(candidate.StrongKeys, identity.Key{Kind: kind, Scope: scope, Value: value})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return view, err
		}
		view.Devices[id] = candidate
	}
	return view, nil
}

// reviewEvidenceKey identifies "the same conflict" for deduplication: the
// observed address and every strong key (so two different serials at one
// address are two reviews, not one).
func reviewEvidenceKey(obs identity.Observation) []string {
	parts := []string{"address=" + obs.ManagementAddress, "vendor=" + obs.ResolveVendor().Canonical}
	for _, key := range obs.StrongKeys() {
		parts = append(parts, key.Kind+":"+key.Scope+":"+key.Value)
	}
	for _, key := range obs.MemberKeys() {
		parts = append(parts, "member:"+key.Scope+":"+key.Serial)
	}
	if !obs.ChassisVerified || obs.ChassisIDSubtype != identity.ChassisSubtypeMAC {
		if mac := identity.NormalizeMAC(obs.ChassisID); mac != "" {
			parts = append(parts, "weak_chassis:"+mac)
		}
	}
	return parts
}

// recordReview inserts a pending review, or merges into the identical pending
// one (occurrences, last_seen, latest observation). It returns "" with
// overflow=true when the Workspace already holds MaxPendingReviews.
func recordReview(ctx context.Context, tx *sql.Tx, ws, subject, conflictType, reason string, candidates, evidence []string,
	observation any, now string) (string, bool, error) {
	if candidates == nil {
		candidates = []string{}
	}
	sorted := append([]string{}, candidates...)
	sort.Strings(sorted)
	keyParts := append([]string{subject, conflictType, strings.Join(sorted, ",")}, evidence...)
	sum := sha256.Sum256([]byte(strings.Join(keyParts, "\x1f")))
	evidenceKey := hex.EncodeToString(sum[:])
	candidateJSON, _ := json.Marshal(sorted)
	observationJSON, err := json.Marshal(observation)
	if err != nil {
		return "", false, err
	}
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM identity_reviews WHERE workspace_id=? AND subject=? AND evidence_key=? AND state='pending'`,
		ws, subject, evidenceKey).Scan(&existing)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE identity_reviews SET occurrences = occurrences + 1, revision = revision + 1, last_seen=?, observation=? WHERE workspace_id=? AND id=?`,
			now, string(observationJSON), ws, existing)
		return existing, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM identity_reviews WHERE workspace_id=? AND state='pending'`, ws).Scan(&pending); err != nil {
		return "", false, err
	}
	if pending >= MaxPendingReviews {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_state SET review_overflow = review_overflow + 1 WHERE workspace_id=?`, ws)
		return "", true, err
	}
	id := NewID("rev")
	_, err = tx.ExecContext(ctx, `INSERT INTO identity_reviews (workspace_id, id, subject, reason, candidates, observation, state, created_at,
		conflict_type, evidence_key, first_seen, last_seen, occurrences)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?, 1)`, ws, id, subject, reason, string(candidateJSON), string(observationJSON), now,
		conflictType, evidenceKey, now, now)
	return id, false, err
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

// IdentityDetailKey holds identity values inside an event detail. Projections
// remove it for callers without inventory.identity_values.
const IdentityDetailKey = "identity"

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
	strongChassis := obs.ChassisVerified && obs.ChassisIDSubtype == identity.ChassisSubtypeMAC
	if !strongChassis && identity.UsableChassisMAC(obs.ChassisID) {
		// An unverified (or non-MAC subtype) chassis ID is history only.
		items = append(items, item{identity.KindChassisID, "unverified", identity.NormalizeMAC(obs.ChassisID), "weak"})
	}
	if obs.ResolveVendor().Canonical == "" && identity.UsableSerial(obs.Serial) {
		// A serial without a canonical vendor scope is kept as weak history.
		items = append(items, item{identity.KindSerial, "unscoped", strings.ToUpper(strings.TrimSpace(obs.Serial)), "weak"})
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
			detail := map[string]any{"kind": it.kind, "scope": it.scope}
			if it.kind == identity.KindHostname {
				detail["from"], detail["to"] = current, it.value
			} else {
				detail[IdentityDetailKey] = map[string]any{"from": current, "to": it.value}
			}
			if err := appendEvent(ctx, tx, ws, now, it.kind+"_changed", device, detail); err != nil {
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

func applyPorts(ctx context.Context, tx *sql.Tx, ws, device string, obs identity.Observation, comps map[string]componentState, now string, result *IngestResult) error {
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
	if err := rows.Err(); err != nil {
		return err
	}

	keyCount := map[string]int{}
	indexCount := map[int]int{}
	for _, itf := range obs.Interfaces {
		keyCount[identity.NormalizePortName(itf.Name)]++
		indexCount[itf.IfIndex]++
	}
	// B0-R11: interfaces are processed in a fixed order (by name key), so
	// the walk order of the source never decides an outcome.
	ordered := append([]identity.Interface{}, obs.Interfaces...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return identity.NormalizePortName(ordered[i].Name) < identity.NormalizePortName(ordered[j].Name)
	})
	seen := map[string]bool{}
	byName := map[string]string{} // name key -> port id, for LAG membership
	reviewedDuplicate := map[string]bool{}
	reviewedIndex := map[int]bool{}
	frozen := map[string]bool{} // ports whose hardware evidence is missing (B0-R04)
	for _, itf := range ordered {
		key := identity.NormalizePortName(itf.Name)
		if key == "" {
			result.Unmapped++
			continue
		}
		if keyCount[key] > 1 {
			// Two interfaces claim one name: ambiguous, map neither.
			result.Unmapped++
			if !reviewedDuplicate[key] {
				reviewedDuplicate[key] = true
				if _, _, err := recordReview(ctx, tx, ws, "port", identity.ConflictDuplicateInterface, "duplicate interface name in one walk",
					[]string{device}, []string{"name=" + key}, map[string]any{"management_address": obs.ManagementAddress, "name": itf.Name}, now); err != nil {
					return err
				}
				result.PortReviews++
			}
			continue
		}
		kind := identity.ClassifyPort(itf.Type, itf.Name)
		seen[key] = true
		existing, ok := ports[key]
		if ok && existing.kind != identity.PortUnknown && kind != identity.PortUnknown && existing.kind != kind {
			if _, err := tx.ExecContext(ctx, `UPDATE ports SET state='conflict', updated_at=? WHERE workspace_id=? AND id=?`, now, ws, existing.id); err != nil {
				return err
			}
			if _, _, err := recordReview(ctx, tx, ws, "port", identity.ConflictPortKind, "port name reused with a different interface kind",
				[]string{existing.id}, []string{"name=" + key, "kind=" + kind}, map[string]any{"management_address": obs.ManagementAddress, "name": itf.Name, "kind": kind}, now); err != nil {
				return err
			}
			result.PortReviews++
			// Entering conflict ends the mapping window and keeps the LAG
			// membership (B0-R11).
			if err := freezePort(ctx, tx, ws, existing.id, now, result, obs, key, itf, ""); err != nil {
				return err
			}
			frozen[existing.id] = true
			continue
		}
		var st componentState
		hasComp := false
		if itf.Component != "" {
			st, hasComp = comps[itf.Component]
		}
		if ok && !hasComp && existing.state != "conflict" {
			// B0-R04: no hardware evidence for a port that is bound to an
			// identified serial (the component is missing from the
			// observation, or the source sent the interface table only).
			bound, err := portBoundSerial(ctx, tx, ws, existing.id)
			if err != nil {
				return err
			}
			if bound {
				if err := freezePort(ctx, tx, ws, existing.id, now, result, obs, key, itf, "port hardware evidence missing from the observation; continuity unproven"); err != nil {
					return err
				}
				frozen[existing.id] = true
				continue
			}
		}
		action := hardwareKeep
		if ok && hasComp && existing.state != "conflict" {
			if action, err = portHardware(ctx, tx, ws, existing.id, st); err != nil {
				return err
			}
			switch action {
			case hardwareFreeze:
				reason := "port hardware no longer identified; continuity unproven"
				if st.frozen {
					reason = "" // the component already has its own review
				}
				if err := freezePort(ctx, tx, ws, existing.id, now, result, obs, key, itf, reason); err != nil {
					return err
				}
				frozen[existing.id] = true
				continue // mapping frozen until the hardware evidence is resolved
			case hardwareReplaced:
				if err := retirePort(ctx, tx, ws, device, existing.id, key, now); err != nil {
					return err
				}
				delete(ports, key)
				ok = false
				result.PortsReplaced++
			}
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
			if hasComp && !st.frozen && st.serial != "" {
				if err := bindPortComponent(ctx, tx, ws, portID, st, now); err != nil {
					return err
				}
			}
		} else if existing.state != "present" && existing.state != "conflict" {
			if _, err := tx.ExecContext(ctx, `UPDATE ports SET state='present', updated_at=? WHERE workspace_id=? AND id=?`, now, ws, portID); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "port_returned", portID, map[string]any{"name": itf.Name}); err != nil {
				return err
			}
		}
		if ok && existing.state == "conflict" {
			// A port in conflict gives no trustworthy mapping (B0-R11): its
			// mapping window ends, its LAG membership is kept.
			if err := freezePort(ctx, tx, ws, portID, now, result, obs, key, itf, ""); err != nil {
				return err
			}
			frozen[portID] = true
			continue
		}
		if indexCount[itf.IfIndex] > 1 {
			// One ifIndex reported by several interfaces of this walk:
			// which one holds it is unknown. None is mapped, current
			// windows end, the evidence is kept with a review.
			reason := ""
			if !reviewedIndex[itf.IfIndex] {
				reviewedIndex[itf.IfIndex] = true
				reason = "one ifIndex reported by several interfaces in one walk"
			}
			if err := freezeAmbiguousIndex(ctx, tx, ws, device, portID, now, result, obs, itf, reason); err != nil {
				return err
			}
			frozen[portID] = true
			continue
		}
		if ok && action == hardwareBind {
			if err := bindPortComponent(ctx, tx, ws, portID, st, now); err != nil {
				return err
			}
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
	memberOf := map[string]string{} // member port id -> lag port id reported now
	for _, itf := range obs.Interfaces {
		if itf.LagParent == "" {
			continue
		}
		lag, member := byName[identity.NormalizePortName(itf.LagParent)], byName[identity.NormalizePortName(itf.Name)]
		if lag == "" || member == "" {
			continue
		}
		memberOf[member] = lag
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
		// A full walk is authoritative for LAG membership: members reported
		// without a parent (or absent) have left their LAG.
		rows, err := tx.QueryContext(ctx, `SELECT member_port_id || ' ' || lag_port_id FROM lag_members WHERE workspace_id=? AND device_id=? AND valid_to IS NULL`, ws, device)
		if err != nil {
			return err
		}
		active, err := scanStrings(rows)
		if err != nil {
			return err
		}
		for _, pair := range active {
			member, lag, _ := strings.Cut(pair, " ")
			if _, still := memberOf[member]; still {
				continue
			}
			// A frozen member (or LAG) cannot be resolved in this walk:
			// its membership is kept, not inferred to have ended (B0-R04).
			if frozen[member] || frozen[lag] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE lag_members SET valid_to=? WHERE workspace_id=? AND member_port_id=? AND valid_to IS NULL`, now, ws, member); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, now, "lag_member_left", member, map[string]any{}); err != nil {
				return err
			}
		}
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
		kind := "ifindex_changed"
		if currentIndex == ifIndex {
			kind = "boot_epoch_changed"
		}
		if err := appendEvent(ctx, tx, ws, now, kind, port, map[string]any{
			"from": currentIndex, "to": ifIndex, "from_epoch": currentEpoch, "to_epoch": epoch}); err != nil {
			return false, err
		}
	}
	return had && currentIndex != ifIndex, nil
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
	// RequireActive refuses the write unless the Workspace is active
	// (collected links, B1-R04).
	RequireActive bool `json:"-"`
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
		result = LinkResult{}
		if obs.RequireActive {
			if err := requireCollectable(ctx, tx, ws); err != nil {
				return err
			}
		}
		now := ts(obs.ObservedAt)
		review := func(conflictType, reason string, candidates ...string) error {
			id, _, err := recordReview(ctx, tx, ws, "link", conflictType, reason, candidates,
				[]string{"local=" + obs.LocalDeviceID + "/" + identity.NormalizePortName(obs.LocalPort), "remote=" + identity.NormalizeMAC(obs.RemoteChassisID) + "/" + identity.NormalizePortName(obs.RemotePort)},
				map[string]any{"link": obs}, now)
			result.ReviewID, result.Reason = id, reason
			return err
		}
		localPort, err := presentPort(ctx, tx, ws, obs.LocalDeviceID, obs.LocalPort)
		if err != nil {
			return err
		}
		if localPort == "" {
			return review(identity.ConflictLinkLocal, "local port is not a known present port", obs.LocalDeviceID)
		}
		chassis := identity.NormalizeMAC(obs.RemoteChassisID)
		rows, err := tx.QueryContext(ctx, `SELECT device_id FROM device_evidence WHERE workspace_id=? AND kind='chassis_id' AND scope='' AND value=? AND confidence='strong' AND valid_to IS NULL`, ws, chassis)
		if err != nil {
			return err
		}
		remotes, err := scanStrings(rows)
		if err != nil {
			return err
		}
		if len(remotes) != 1 {
			return review(identity.ConflictLinkRemote, "remote chassis is not verified for exactly one device", remotes...)
		}
		remotePort, err := presentPort(ctx, tx, ws, remotes[0], obs.RemotePort)
		if err != nil {
			return err
		}
		if remotePort == "" {
			return review(identity.ConflictLinkRemote, "remote port is not a known present port", remotes[0])
		}
		if remotePort == localPort {
			return review(identity.ConflictLinkSamePort, "link endpoints resolve to the same port", obs.LocalDeviceID)
		}
		a, b := localPort, remotePort
		aDev, bDev := obs.LocalDeviceID, remotes[0]
		if b < a {
			a, b, aDev, bDev = b, a, bDev, aDev
		}
		expires := ts(obs.ObservedAt.Add(obs.HoldTime))
		rows, err = tx.QueryContext(ctx, `SELECT id FROM links WHERE workspace_id=? AND state='active'
			AND (a_port_id IN (?, ?) OR b_port_id IN (?, ?)) AND NOT (a_port_id=? AND b_port_id=?)`, ws, a, b, a, b, a, b)
		if err != nil {
			return err
		}
		stale, err := scanStrings(rows)
		if err != nil {
			return err
		}
		// R-09: link history watermark. A neighbour observation is late if
		// any other link on either port (active, expired or replaced) was
		// seen at or after it, or if this very pair exists only as an
		// expired link seen at or after it: newer cabling is never undone
		// and an expired link is not revived by older evidence.
		var otherNewest, pairNewest sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT max(last_seen) FROM (
			SELECT last_seen FROM links WHERE workspace_id=? AND a_port_id IN (?, ?) AND NOT (a_port_id=? AND b_port_id=?)
			UNION ALL
			SELECT last_seen FROM links WHERE workspace_id=? AND b_port_id IN (?, ?) AND NOT (a_port_id=? AND b_port_id=?))`,
			ws, a, b, a, b, ws, a, b, a, b).Scan(&otherNewest); err != nil {
			return err
		}
		var activePair int
		if err := tx.QueryRowContext(ctx, `SELECT count(*), (SELECT max(last_seen) FROM links WHERE workspace_id=? AND a_port_id=? AND b_port_id=? AND state<>'active')
			FROM links WHERE workspace_id=? AND a_port_id=? AND b_port_id=? AND state='active'`, ws, a, b, ws, a, b).Scan(&activePair, &pairNewest); err != nil {
			return err
		}
		lateOther := otherNewest.Valid && otherNewest.String >= now
		latePair := activePair == 0 && pairNewest.Valid && pairNewest.String >= now
		if lateOther || latePair {
			result.Reason = "late observation: newer link state on these ports is kept"
			return appendEvent(ctx, tx, ws, now, "link_observation_late", obs.LocalDeviceID, map[string]any{
				"ports": []string{a, b}, "source": obs.Source})
		}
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
		_, err = storage.BumpState(ctx, tx, ws, r.now())
		return err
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
	var n int
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM links WHERE workspace_id=? AND state='active' AND expires_at < ?`, ws, ts(now))
		if err != nil {
			return err
		}
		ids, err := scanStrings(rows)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE links SET state='expired' WHERE workspace_id=? AND id=?`, ws, id); err != nil {
				return err
			}
			if err := appendEvent(ctx, tx, ws, ts(now), "link_expired", id, map[string]any{}); err != nil {
				return err
			}
		}
		n = len(ids)
		if n > 0 {
			_, err = storage.BumpState(ctx, tx, ws, now)
		}
		return err
	})
	return n, err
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
		if err := appendEvent(ctx, tx, ws, now, "port_bound", portID, map[string]any{"service": serviceID, "role": role}); err != nil {
			return err
		}
		_, err = storage.BumpState(ctx, tx, ws, at)
		return err
	})
}

// CreateService adds a business service.
func (r *Repository) CreateService(ctx context.Context, ws, name, kind, redundancy string, at time.Time) (string, error) {
	id := NewID("svc")
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO business_services (workspace_id, id, name, kind, redundancy, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			ws, id, name, kind, redundancy, ts(at)); err != nil {
			return err
		}
		_, err := storage.BumpState(ctx, tx, ws, at)
		return err
	})
	return id, err
}

// PruneObservations enforces the observation retention bounds for ws.
func (r *Repository) PruneObservations(ctx context.Context, ws string) (int64, error) {
	var removed int64
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		cutoff := ts(r.now().Add(-ObservationMaxAge))
		res, err := tx.ExecContext(ctx, `DELETE FROM device_observations WHERE workspace_id=? AND (received_at < ? OR seq <= (
			SELECT ifnull(max(seq), 0) - ? FROM device_observations WHERE workspace_id=?))`, ws, cutoff, ObservationRetention, ws)
		if err != nil {
			return err
		}
		removed, _ = res.RowsAffected()
		// Byte budget: interface detail makes rows variable in size, so the
		// newest rows are kept up to ObservationMaxBytes per Workspace.
		var over sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT max(seq) FROM (SELECT seq, sum(length(interfaces) + length(evidence) + 128)
			OVER (ORDER BY seq DESC) AS acc FROM device_observations WHERE workspace_id=?) WHERE acc > ?`, ws, ObservationMaxBytes).Scan(&over); err != nil {
			return err
		}
		if over.Valid {
			res, err := tx.ExecContext(ctx, `DELETE FROM device_observations WHERE workspace_id=? AND seq <= ?`, ws, over.Int64)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			removed += n
		}
		return nil
	})
	return removed, err
}

type metaKey struct{}

func withMeta(ctx context.Context, m IngestMeta) context.Context {
	return context.WithValue(ctx, metaKey{}, m)
}

func metaFrom(ctx context.Context) IngestMeta {
	m, _ := ctx.Value(metaKey{}).(IngestMeta)
	if m.Quality == "" {
		m.Quality = "unspecified"
	}
	return m
}
