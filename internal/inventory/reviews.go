package inventory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

// B0-1: minimal identity review workflow (F-08 B prerequisite).
//
// A decision on a pending review is applied in one write transaction that
// also re-authorises the actor against the current rights, checks the
// review's revision (every new occurrence of the conflict changes it),
// writes the audit entry, freezes the review and records the decision with
// its idempotency key. A repeated request with the same key returns the
// recorded result; the same key with different parameters is refused.
//
// Decisions never merge the histories of two devices:
//   - confirmed_same attaches the review's observation to one candidate
//     device, and is refused while any of its strong or stack member
//     evidence is actively held by another device;
//   - confirmed_replacement creates a new device for the observation and
//     ends the replaced candidate's hold on the address and on the
//     observation's own evidence; the replaced device keeps its history;
//   - kept_separate and evidence_rejected apply nothing.
// Confirmations are refused when the review's evidence is older than state
// already recorded (late evidence never rolls state back).

// Decisions.
const (
	DecisionSame        = "confirmed_same"
	DecisionReplacement = "confirmed_replacement"
	DecisionSeparate    = "kept_separate"
	DecisionRejected    = "evidence_rejected"
)

// ReviewGuard authorises and audits a decision inside its transaction.
type ReviewGuard interface {
	Actor() string
	Authorize(ctx context.Context, tx *sql.Tx, ws string) error
	Audit(ctx context.Context, tx *sql.Tx, ws, action, object, result string, detail map[string]any) (int64, error)
}

// ResolveRequest is one decision on a review.
type ResolveRequest struct {
	Decision         string `json:"decision"`
	ExpectedRevision int64  `json:"expected_revision"`
	TargetDeviceID   string `json:"target_device_id,omitempty"`
	TargetPortID     string `json:"target_port_id,omitempty"`
	RequestKey       string `json:"request_key"`
}

// ResolveResult is the outcome of a decision (also returned for a repeated
// request).
type ResolveResult struct {
	DecisionID       string   `json:"decision_id"`
	ReviewID         string   `json:"review_id"`
	Decision         string   `json:"decision"`
	DeviceID         string   `json:"device_id,omitempty"`
	ReplacedDeviceID string   `json:"replaced_device_id,omitempty"`
	ClearedConflicts []string `json:"cleared_conflicts,omitempty"`
	AuditSeq         int64    `json:"audit_seq"`
	DecidedAt        string   `json:"decided_at"`
	Repeated         bool     `json:"repeated"`
}

type reviewRow struct {
	subject, conflictType, state string
	candidates                   []string
	observation                  json.RawMessage
	revision                     int64
	resolution                   sql.NullString
}

// allowedDecisions lists the decisions each kind of review accepts.
func allowedDecisions(subject, conflictType string) map[string]bool {
	ack := map[string]bool{DecisionSeparate: true, DecisionRejected: true}
	switch subject {
	case "device":
		switch conflictType {
		case identity.ConflictComponent, identity.ConflictComponentEvidence, "migration_collision", "legacy":
			return ack
		}
		return map[string]bool{DecisionSame: true, DecisionReplacement: true, DecisionSeparate: true, DecisionRejected: true}
	case "port":
		if conflictType == identity.ConflictPortKind {
			return map[string]bool{DecisionSame: true, DecisionSeparate: true, DecisionRejected: true}
		}
	}
	return ack
}

func requestHash(reviewID string, req ResolveRequest) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{reviewID, req.Decision, fmt.Sprint(req.ExpectedRevision), req.TargetDeviceID, req.TargetPortID}, "\x1f")))
	return hex.EncodeToString(sum[:])
}

func conflict(msg string) error { return apperr.New(apperr.CodeConflict, msg) }

// ResolveReview applies one decision. guard is consulted inside the
// transaction; its refusal is returned unchanged (the caller audits it).
func (r *Repository) ResolveReview(ctx context.Context, ws, reviewID string, req ResolveRequest, guard ReviewGuard) (ResolveResult, error) {
	if len(req.RequestKey) < 8 || len(req.RequestKey) > 128 {
		return ResolveResult{}, apperr.New(apperr.CodeBadRequest, "request_key must be 8-128 characters")
	}
	switch req.Decision {
	case DecisionSame, DecisionReplacement, DecisionSeparate, DecisionRejected:
	default:
		return ResolveResult{}, apperr.New(apperr.CodeBadRequest, "unknown decision")
	}
	if req.ExpectedRevision < 1 {
		return ResolveResult{}, apperr.New(apperr.CodeBadRequest, "expected_revision is required")
	}
	hash := requestHash(reviewID, req)
	received := r.now()
	var result ResolveResult
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		result = ResolveResult{}
		if err := requireWorkspace(ctx, tx, ws); err != nil {
			return err
		}
		// Idempotency first: a repeat returns what was recorded.
		var storedHash, storedResult string
		err := tx.QueryRowContext(ctx, `SELECT request_hash, result FROM identity_decisions WHERE workspace_id=? AND request_key=?`, ws, req.RequestKey).Scan(&storedHash, &storedResult)
		if err == nil {
			if storedHash != hash {
				return conflict("request_key was already used for a different decision")
			}
			if err := guard.Authorize(ctx, tx, ws); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(storedResult), &result); err != nil {
				return err
			}
			result.Repeated = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := guard.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		rv, err := loadReview(ctx, tx, ws, reviewID)
		if err != nil {
			return err
		}
		if rv.state != "pending" {
			return conflict("review is already resolved (" + rv.resolution.String + ")")
		}
		if rv.revision != req.ExpectedRevision {
			return conflict(fmt.Sprintf("review changed (revision %d, expected %d); reload its evidence", rv.revision, req.ExpectedRevision))
		}
		if !allowedDecisions(rv.subject, rv.conflictType)[req.Decision] {
			return apperr.New(apperr.CodeBadRequest, "decision "+req.Decision+" is not available for a "+rv.subject+" "+rv.conflictType+" review")
		}
		now := ts(received)
		result = ResolveResult{DecisionID: NewID("dec"), ReviewID: reviewID, Decision: req.Decision, DecidedAt: now}
		switch {
		case rv.subject == "device" && req.Decision == DecisionSame:
			err = r.confirmSame(ctx, tx, ws, reviewID, rv, req.TargetDeviceID, received, &result)
		case rv.subject == "device" && req.Decision == DecisionReplacement:
			err = r.confirmReplacement(ctx, tx, ws, reviewID, rv, req.TargetDeviceID, received, &result)
		case rv.subject == "port":
			err = resolvePortReview(ctx, tx, ws, reviewID, rv, req, now)
		}
		if err != nil {
			return err
		}
		if rv.subject == "device" {
			if result.ClearedConflicts, err = clearConflicts(ctx, tx, ws, reviewID, rv.candidates, now); err != nil {
				return err
			}
		}
		detail := map[string]any{"review": reviewID, "decision": req.Decision, "revision": rv.revision, "conflict_type": rv.conflictType,
			"device": result.DeviceID, "replaced_device": result.ReplacedDeviceID, "request_key": req.RequestKey}
		seq, err := guard.Audit(ctx, tx, ws, "identity.review.resolve", reviewID, "success", detail)
		if err != nil {
			return err
		}
		result.AuditSeq = seq
		if _, err := tx.ExecContext(ctx, `UPDATE identity_reviews SET state='resolved', resolution=?, resolved_by=?, resolved_at=?, resolution_audit_seq=?
			WHERE workspace_id=? AND id=? AND state='pending' AND revision=?`, req.Decision, guard.Actor(), now, seq, ws, reviewID, rv.revision); err != nil {
			return err
		}
		raw, _ := json.Marshal(result)
		var target any
		if result.DeviceID != "" {
			target = result.DeviceID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO identity_decisions (workspace_id, id, review_id, request_key, request_hash, actor, decision,
			target_device_id, review_revision, result, audit_seq, decided_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ws, result.DecisionID, reviewID, req.RequestKey, hash, guard.Actor(), req.Decision, target, rv.revision, string(raw), seq, now); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, ws, now, "identity_review_resolved", reviewID, map[string]any{"decision": req.Decision,
			"device": result.DeviceID, "replaced_device": result.ReplacedDeviceID}); err != nil {
			return err
		}
		_, err = storage.BumpState(ctx, tx, ws, received)
		return err
	})
	return result, err
}

func loadReview(ctx context.Context, tx *sql.Tx, ws, id string) (reviewRow, error) {
	var rv reviewRow
	var candidates, observation string
	err := tx.QueryRowContext(ctx, `SELECT subject, conflict_type, state, candidates, observation, revision, resolution
		FROM identity_reviews WHERE workspace_id=? AND id=?`, ws, id).Scan(&rv.subject, &rv.conflictType, &rv.state, &candidates, &observation, &rv.revision, &rv.resolution)
	if errors.Is(err, sql.ErrNoRows) {
		return rv, apperr.New(apperr.CodeNotFound, "review not found")
	}
	if err != nil {
		return rv, err
	}
	rv.observation = json.RawMessage(observation)
	return rv, json.Unmarshal([]byte(candidates), &rv.candidates)
}

func (rv reviewRow) hasCandidate(id string) bool {
	for _, c := range rv.candidates {
		if c == id {
			return true
		}
	}
	return false
}

// reviewObservation decodes the stored device observation of a review.
func reviewObservation(rv reviewRow) (identity.Observation, error) {
	var obs identity.Observation
	if err := json.Unmarshal(rv.observation, &obs); err != nil || obs.Validate() != nil {
		return obs, apperr.New(apperr.CodeBadRequest, "this review holds no applicable device observation")
	}
	return obs, nil
}

// evidenceHolders returns the devices other than except that actively hold
// any strong or stack member evidence of obs.
func evidenceHolders(ctx context.Context, tx *sql.Tx, ws string, obs identity.Observation, except string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(rows *sql.Rows, err error) error {
		if err != nil {
			return err
		}
		ids, err := scanStrings(rows)
		for _, id := range ids {
			if id != except && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		return err
	}
	for _, key := range obs.StrongKeys() {
		if err := add(tx.QueryContext(ctx, `SELECT device_id FROM device_evidence WHERE workspace_id=? AND kind=? AND scope=? AND value=?
			AND confidence='strong' AND valid_to IS NULL`, ws, key.Kind, key.Scope, key.Value)); err != nil {
			return nil, err
		}
	}
	for _, key := range obs.MemberKeys() {
		if err := add(tx.QueryContext(ctx, `SELECT device_id FROM device_components WHERE workspace_id=? AND scope=? AND serial=?
			AND class='stack_member' AND valid_to IS NULL`, ws, key.Scope, key.Serial)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// requireNotLate refuses a confirmation whose evidence is not newer than
// the state already recorded for device, or for the observed address.
func requireNotLate(ctx context.Context, tx *sql.Tx, ws, device string, obs identity.Observation) error {
	if device != "" {
		seen, err := deviceLastSeen(ctx, tx, ws, device)
		if err != nil {
			return err
		}
		if !seen.IsZero() && obs.ObservedAt.Before(seen) {
			return conflict("the review's evidence is older than the device's latest accepted observation; wait for a newer occurrence")
		}
	}
	_, watermark, err := addressWatermark(ctx, tx, ws, obs.ManagementAddress, device)
	if err != nil {
		return err
	}
	if !watermark.IsZero() && !obs.ObservedAt.After(watermark) {
		return conflict("another device was seen at this address after the review's evidence")
	}
	return nil
}

func deviceExists(ctx context.Context, tx *sql.Tx, ws, id string) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.New(apperr.CodeNotFound, "device not found in workspace")
	}
	return err
}

// observationSeq returns the observation log entry the review was opened
// from (the latest one).
func observationSeq(ctx context.Context, tx *sql.Tx, ws, reviewID string) (int64, error) {
	var seq sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT max(seq) FROM device_observations WHERE workspace_id=? AND review_id=?`, ws, reviewID).Scan(&seq)
	return seq.Int64, err
}

// applyObservation writes an observation to device exactly like an
// accepted strong attach: evidence, address (moved from releaseFrom),
// components, ports and the live view.
func applyObservation(ctx context.Context, tx *sql.Tx, ws, device, releaseFrom string, obs identity.Observation, received time.Time, seq int64) error {
	now := ts(obs.ObservedAt)
	var result IngestResult
	if releaseFrom != "" && releaseFrom != device {
		if _, err := closeAddress(ctx, tx, ws, releaseFrom, obs.ManagementAddress, now); err != nil {
			return err
		}
		if err := appendEvent(ctx, tx, ws, now, "address_reassigned", device, map[string]any{"address": obs.ManagementAddress, "from_device": releaseFrom}); err != nil {
			return err
		}
	}
	if err := recordEvidence(ctx, tx, ws, device, obs, now); err != nil {
		return err
	}
	if err := recordAddress(ctx, tx, ws, device, obs, now); err != nil {
		return err
	}
	comps, err := applyComponents(ctx, tx, ws, device, obs, now, &result)
	if err != nil {
		return err
	}
	if err := applyPorts(ctx, tx, ws, device, obs, comps, now, &result); err != nil {
		return err
	}
	if seq > 0 {
		if err := updateLiveView(ctx, tx, ws, device, obs, received, seq, continuityStrong, "", true); err != nil {
			return err
		}
	}
	state := "provisional"
	if len(obs.StrongKeys()) > 0 {
		state = "verified"
	} else {
		var strong int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM device_evidence WHERE workspace_id=? AND device_id=? AND confidence='strong' AND valid_to IS NULL`,
			ws, device).Scan(&strong); err != nil {
			return err
		}
		if strong > 0 {
			state = "verified"
		}
	}
	// A conflict mark is never lifted here: clearConflicts lifts it once no
	// pending review names the device any more.
	_, err = tx.ExecContext(ctx, `UPDATE devices SET identity_state=CASE WHEN identity_state='conflict' THEN 'conflict' ELSE ? END,
		lifecycle='active', updated_at=?, last_seen_at=max(ifnull(last_seen_at, ''), ?) WHERE workspace_id=? AND id=?`, state, now, now, ws, device)
	return err
}

func addressHolder(ctx context.Context, tx *sql.Tx, ws, address string) (string, error) {
	var holder string
	err := tx.QueryRowContext(ctx, `SELECT device_id FROM management_addresses WHERE workspace_id=? AND address=? AND valid_to IS NULL`, ws, address).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return holder, err
}

func (r *Repository) confirmSame(ctx context.Context, tx *sql.Tx, ws, reviewID string, rv reviewRow, target string, received time.Time, result *ResolveResult) error {
	if target == "" || !rv.hasCandidate(target) {
		return apperr.New(apperr.CodeBadRequest, "target_device_id must be one of the review's candidates")
	}
	if err := deviceExists(ctx, tx, ws, target); err != nil {
		return err
	}
	obs, err := reviewObservation(rv)
	if err != nil {
		return err
	}
	holders, err := evidenceHolders(ctx, tx, ws, obs, target)
	if err != nil {
		return err
	}
	if len(holders) > 0 {
		// Attaching would move another device's identity evidence to the
		// target: an unauthorised merge of two devices' histories.
		return conflict("the observation's identity evidence is held by another device (" + strings.Join(holders, ", ") +
			"); confirm a replacement or reject the evidence instead")
	}
	if err := requireNotLate(ctx, tx, ws, target, obs); err != nil {
		return err
	}
	holder, err := addressHolder(ctx, tx, ws, obs.ManagementAddress)
	if err != nil {
		return err
	}
	seq, err := observationSeq(ctx, tx, ws, reviewID)
	if err != nil {
		return err
	}
	if err := applyObservation(ctx, tx, ws, target, holder, obs, received, seq); err != nil {
		return err
	}
	result.DeviceID = target
	return appendEvent(ctx, tx, ws, ts(obs.ObservedAt), "identity_confirmed", target, map[string]any{"review": reviewID})
}

func (r *Repository) confirmReplacement(ctx context.Context, tx *sql.Tx, ws, reviewID string, rv reviewRow, replaced string, received time.Time, result *ResolveResult) error {
	if replaced == "" || !rv.hasCandidate(replaced) {
		return apperr.New(apperr.CodeBadRequest, "target_device_id must name the replaced device, one of the review's candidates")
	}
	if err := deviceExists(ctx, tx, ws, replaced); err != nil {
		return err
	}
	obs, err := reviewObservation(rv)
	if err != nil {
		return err
	}
	holders, err := evidenceHolders(ctx, tx, ws, obs, replaced)
	if err != nil {
		return err
	}
	if len(holders) > 0 {
		return conflict("the observation's identity evidence is held by a device that is not being replaced (" + strings.Join(holders, ", ") + ")")
	}
	holder, err := addressHolder(ctx, tx, ws, obs.ManagementAddress)
	if err != nil {
		return err
	}
	if holder != "" && holder != replaced {
		return conflict("the address is held by a device that is not being replaced")
	}
	if err := requireNotLate(ctx, tx, ws, replaced, obs); err != nil {
		return err
	}
	now := ts(obs.ObservedAt)
	// The replaced device gives up only the evidence the new device proves;
	// its windows close, its history stays.
	for _, key := range obs.StrongKeys() {
		res, err := tx.ExecContext(ctx, `UPDATE device_evidence SET valid_to=? WHERE workspace_id=? AND device_id=? AND kind=? AND scope=? AND value=? AND valid_to IS NULL`,
			now, ws, replaced, key.Kind, key.Scope, key.Value)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if err := appendEvent(ctx, tx, ws, now, "identity_evidence_released", replaced, map[string]any{"kind": key.Kind}); err != nil {
				return err
			}
		}
	}
	for _, key := range obs.MemberKeys() {
		if _, err := tx.ExecContext(ctx, `UPDATE device_components SET valid_to=? WHERE workspace_id=? AND device_id=? AND scope=? AND serial=? AND valid_to IS NULL`,
			now, ws, replaced, key.Scope, key.Serial); err != nil {
			return err
		}
	}
	state := "provisional"
	if len(obs.StrongKeys()) > 0 {
		state = "verified"
	}
	device := NewID("dev")
	display := obs.Hostname
	if display == "" {
		display = obs.ManagementAddress
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices (workspace_id, id, kind, role, identity_state, lifecycle, display_name, created_at, updated_at, last_seen_at)
		VALUES (?, ?, ?, ?, ?, 'active', ?, ?, ?, ?)`, ws, device, obs.Kind, obs.Role, state, display, now, now, now); err != nil {
		return err
	}
	if err := appendEvent(ctx, tx, ws, now, "device_created", device, map[string]any{"identity_state": state, "reason": "confirmed replacement", "review": reviewID}); err != nil {
		return err
	}
	seq, err := observationSeq(ctx, tx, ws, reviewID)
	if err != nil {
		return err
	}
	if err := applyObservation(ctx, tx, ws, device, holder, obs, received, seq); err != nil {
		return err
	}
	result.DeviceID, result.ReplacedDeviceID = device, replaced
	return appendEvent(ctx, tx, ws, now, "device_replaced", replaced, map[string]any{"replaced_by": device, "review": reviewID})
}

func resolvePortReview(ctx context.Context, tx *sql.Tx, ws, reviewID string, rv reviewRow, req ResolveRequest, now string) error {
	if rv.conflictType != identity.ConflictPortKind {
		return nil // acknowledgement only
	}
	if len(rv.candidates) != 1 {
		return conflict("port review without a single candidate port")
	}
	port := rv.candidates[0]
	if req.TargetPortID != "" && req.TargetPortID != port {
		return apperr.New(apperr.CodeBadRequest, "target_port_id must be the review's port")
	}
	var observed struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(rv.observation, &observed)
	// B0-R08: the port stays frozen while another pending review names it.
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM identity_reviews r, json_each(r.candidates) c
		WHERE r.workspace_id=? AND r.state='pending' AND r.id<>? AND r.subject='port' AND c.value=?`, ws, reviewID, port).Scan(&others); err != nil {
		return err
	}
	state := "present"
	if others > 0 {
		state = "conflict"
	}
	if req.Decision == DecisionSame {
		switch observed.Kind {
		case identity.PortPhysical, identity.PortLAG, identity.PortLogical:
		default:
			return conflict("the review holds no usable port kind")
		}
		_, err := tx.ExecContext(ctx, `UPDATE ports SET kind=?, state=?, updated_at=? WHERE workspace_id=? AND id=? AND state='conflict'`, observed.Kind, state, now, ws, port)
		return err
	}
	// Rejected or kept: the recorded kind stays, the port is unfrozen
	// unless another pending review still names it.
	_, err := tx.ExecContext(ctx, `UPDATE ports SET state=?, updated_at=? WHERE workspace_id=? AND id=? AND state='conflict'`, state, now, ws, port)
	return err
}

// clearConflicts restores devices marked conflict by this review once no
// other pending review names them.
func clearConflicts(ctx context.Context, tx *sql.Tx, ws, reviewID string, candidates []string, now string) ([]string, error) {
	var cleared []string
	for _, id := range candidates {
		var state string
		err := tx.QueryRowContext(ctx, `SELECT identity_state FROM devices WHERE workspace_id=? AND id=?`, ws, id).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) || err == nil && state != "conflict" {
			continue
		}
		if err != nil {
			return nil, err
		}
		var others int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM identity_reviews r, json_each(r.candidates) c
			WHERE r.workspace_id=? AND r.state='pending' AND r.id<>? AND c.value=?`, ws, reviewID, id).Scan(&others); err != nil {
			return nil, err
		}
		if others > 0 {
			continue
		}
		var strong int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM device_evidence WHERE workspace_id=? AND device_id=? AND confidence='strong' AND valid_to IS NULL`,
			ws, id).Scan(&strong); err != nil {
			return nil, err
		}
		restored := "provisional"
		if strong > 0 {
			restored = "verified"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE devices SET identity_state=?, updated_at=? WHERE workspace_id=? AND id=?`, restored, now, ws, id); err != nil {
			return nil, err
		}
		if err := appendEvent(ctx, tx, ws, now, "identity_conflict_cleared", id, map[string]any{"review": reviewID, "identity_state": restored}); err != nil {
			return nil, err
		}
		cleared = append(cleared, id)
	}
	return cleared, nil
}
