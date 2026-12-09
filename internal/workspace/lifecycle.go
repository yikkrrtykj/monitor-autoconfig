package workspace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Lifecycle states (V2.0-C C1). Only active Workspaces run: the runtime gate
// workspaces.status is 'active' exactly while the state is active.
const (
	StateActive   = "active"
	StateDisabled = "disabled"
	StateArchived = "archived"
	StateTemplate = "template"
	StateDeleted  = "deleted"
)

// Stable lifecycle error codes (language neutral; FRONTEND-CONTRACT 4.4).
const (
	ReasonGenerationChanged  = "lifecycle_generation_changed"
	ReasonTransitionRejected = "lifecycle_transition_rejected"
	ReasonNotWritable        = "workspace_not_writable"
	ReasonConfirmMismatch    = "delete_confirmation_mismatch"
)

// transitions lists the allowed lifecycle moves. Deleted is terminal; a
// template never runs.
var transitions = map[string]map[string]bool{
	StateActive:   {StateDisabled: true},
	StateDisabled: {StateActive: true, StateArchived: true, StateDeleted: true},
	StateArchived: {StateDisabled: true, StateDeleted: true},
	StateTemplate: {StateDeleted: true},
}

// Lifecycle is the lifecycle record of one Workspace.
type Lifecycle struct {
	WorkspaceID string            `json:"workspace_id"`
	State       string            `json:"state"`
	Generation  int64             `json:"generation"`
	Description string            `json:"description"`
	Metadata    map[string]string `json:"metadata"`
	TemplateOf  string            `json:"template_of,omitempty"`
	UpdatedAt   string            `json:"updated_at"`
	UpdatedBy   string            `json:"updated_by"`
}

// LifecycleEvent is one recorded state transition.
type LifecycleEvent struct {
	Seq        int64  `json:"seq"`
	From       string `json:"from_state"`
	To         string `json:"to_state"`
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
	Actor      string `json:"actor"`
	AuditSeq   *int64 `json:"audit_seq,omitempty"`
	At         string `json:"at"`
}

// Guard authorises a write inside its transaction and audits it
// (auth.TxGuard satisfies it).
type Guard interface {
	Authorize(ctx context.Context, tx *sql.Tx, ws string) error
	Audit(ctx context.Context, tx *sql.Tx, ws, action, object, result string, detail map[string]any) (int64, error)
	Actor() string
}

// LifecycleHook runs after a committed lifecycle change, before the next
// change of any Workspace can commit. It must withdraw everything the old
// generation published (runtime plans, caches, SSE, windows) without
// waiting for a periodic reload.
type LifecycleHook func(ctx context.Context, lc Lifecycle)

// TxHook runs inside the lifecycle write transaction (e.g. cancelling the
// Workspace's in-flight configuration operations).
type TxHook func(ctx context.Context, tx *sql.Tx, ws string, from, to string, gen int64, now time.Time) error

type lifecycleHooks struct {
	mu    sync.Mutex // serialises transition + hook
	after []LifecycleHook
	inTx  []TxHook
}

// OnLifecycle registers a post-commit hook.
func (s *Service) OnLifecycle(h LifecycleHook) {
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	s.hooks.after = append(s.hooks.after, h)
}

// OnLifecycleTx registers an in-transaction hook.
func (s *Service) OnLifecycleTx(h TxHook) {
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	s.hooks.inTx = append(s.hooks.inTx, h)
}

// GetLifecycle returns the lifecycle record of ws.
func (s *Service) GetLifecycle(ctx context.Context, ws string) (Lifecycle, error) {
	var lc Lifecycle
	err := s.store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		lc, err = LoadLifecycleTx(ctx, tx, ws)
		return err
	})
	return lc, err
}

// LoadLifecycleTx reads the lifecycle record inside tx.
func LoadLifecycleTx(ctx context.Context, tx *sql.Tx, ws string) (Lifecycle, error) {
	lc := Lifecycle{WorkspaceID: ws}
	var meta string
	var tmpl sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT state, generation, description, metadata, template_of, updated_at, updated_by
		FROM workspace_lifecycle WHERE workspace_id=?`, ws).
		Scan(&lc.State, &lc.Generation, &lc.Description, &meta, &tmpl, &lc.UpdatedAt, &lc.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return Lifecycle{}, apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	if err != nil {
		return Lifecycle{}, err
	}
	lc.TemplateOf = tmpl.String
	lc.Metadata = map[string]string{}
	if err := json.Unmarshal([]byte(meta), &lc.Metadata); err != nil {
		return Lifecycle{}, apperr.Wrap(apperr.CodeIntegrity, "stored workspace metadata is invalid", err)
	}
	return lc, nil
}

// RequireState fails with workspace_not_writable unless ws's lifecycle
// state is one of states (checked inside the caller's write transaction).
func RequireState(ctx context.Context, tx *sql.Tx, ws string, states ...string) (Lifecycle, error) {
	lc, err := LoadLifecycleTx(ctx, tx, ws)
	if err != nil {
		return lc, err
	}
	for _, st := range states {
		if lc.State == st {
			return lc, nil
		}
	}
	return lc, apperr.Reasoned(apperr.CodeConflict, ReasonNotWritable, "workspace is "+lc.State+"; writes are not allowed", map[string]any{"state": lc.State})
}

// Events returns up to limit lifecycle events, newest first.
func (s *Service) Events(ctx context.Context, ws string, limit int) ([]LifecycleEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT seq, from_state, to_state, generation, reason, actor, audit_seq, at
		FROM workspace_lifecycle_events WHERE workspace_id=? ORDER BY seq DESC LIMIT ?`, ws, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LifecycleEvent{}
	for rows.Next() {
		var e LifecycleEvent
		var audit sql.NullInt64
		if err := rows.Scan(&e.Seq, &e.From, &e.To, &e.Generation, &e.Reason, &e.Actor, &audit, &e.At); err != nil {
			return nil, err
		}
		if audit.Valid {
			v := audit.Int64
			e.AuditSeq = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// TransitionRequest asks for a lifecycle move.
type TransitionRequest struct {
	To                 string `json:"to"`
	ExpectedGeneration int64  `json:"expected_generation"`
	Reason             string `json:"reason"`
	// ConfirmName must equal the Workspace name for a delete.
	ConfirmName string `json:"confirm_name,omitempty"`
}

// Transition moves ws to req.To in one write transaction: authorisation,
// the expected generation, the allowed-move table, the runtime gate, the
// closing (or re-opening at now) of every probe authorization window, the
// in-transaction hooks, the event and the audit. Leaving active closes all
// open windows, so a re-enable never inherits trusted samples: new windows
// start at the re-enable time. The post-commit hooks then withdraw the old
// generation from every runtime before any other transition commits.
func (s *Service) Transition(ctx context.Context, g Guard, ws string, req TransitionRequest, now time.Time) (Lifecycle, error) {
	if len(req.Reason) > 512 {
		return Lifecycle{}, apperr.New(apperr.CodeBadRequest, "reason must be at most 512 bytes")
	}
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	var out Lifecycle
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		cur, err := LoadLifecycleTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		if req.ExpectedGeneration != cur.Generation {
			return apperr.Reasoned(apperr.CodeConflict, ReasonGenerationChanged, fmt.Sprintf("lifecycle generation changed: expected %d, current %d", req.ExpectedGeneration, cur.Generation),
				map[string]any{"expected": req.ExpectedGeneration, "current": cur.Generation})
		}
		if !transitions[cur.State][req.To] {
			return apperr.Reasoned(apperr.CodeConflict, ReasonTransitionRejected, fmt.Sprintf("transition %s -> %s is not allowed", cur.State, req.To),
				map[string]any{"from": cur.State, "to": req.To})
		}
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM workspaces WHERE id=?`, ws).Scan(&name); err != nil {
			return err
		}
		if req.To == StateDeleted && req.ConfirmName != name {
			return apperr.Reasoned(apperr.CodeBadRequest, ReasonConfirmMismatch, "confirm_name must equal the workspace name", nil)
		}
		gen := cur.Generation + 1
		nowTS := timefmt.Format(now)
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_lifecycle SET state=?, generation=?, updated_at=?, updated_by=? WHERE workspace_id=?`,
			req.To, gen, nowTS, g.Actor(), ws); err != nil {
			return err
		}
		status, mode := "inactive", "live"
		switch req.To {
		case StateActive:
			status = "active"
		case StateArchived, StateDeleted:
			mode = "archived"
		case StateTemplate:
			mode = "template"
		}
		if cur.State == StateTemplate {
			mode = "template"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET status=?, mode=? WHERE id=?`, status, mode, ws); err != nil {
			return err
		}
		if cur.State == StateActive {
			if err := closeWindowsTx(ctx, tx, ws, now); err != nil {
				return err
			}
		}
		if req.To == StateActive {
			if err := reopenCustomWindowsTx(ctx, tx, ws, now); err != nil {
				return err
			}
		}
		for _, h := range s.hooks.inTx {
			if err := h(ctx, tx, ws, cur.State, req.To, gen, now); err != nil {
				return err
			}
		}
		auditSeq, err := g.Audit(ctx, tx, ws, "workspace.lifecycle", ws, "success", map[string]any{
			"from": cur.State, "to": req.To, "generation": gen, "reason": req.Reason})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_lifecycle_events (workspace_id, seq, from_state, to_state, generation, reason, actor, audit_seq, at)
			VALUES (?, (SELECT ifnull(max(seq), 0) + 1 FROM workspace_lifecycle_events WHERE workspace_id=?), ?, ?, ?, ?, ?, ?, ?)`,
			ws, ws, cur.State, req.To, gen, req.Reason, g.Actor(), auditSeq, nowTS); err != nil {
			return err
		}
		if _, err := storage.BumpState(ctx, tx, ws, now); err != nil {
			return err
		}
		out, err = LoadLifecycleTx(ctx, tx, ws)
		return err
	})
	if err != nil {
		return Lifecycle{}, err
	}
	for _, h := range s.hooks.after {
		h(ctx, out)
	}
	return out, nil
}

// closeWindowsTx ends every open probe authorization window of ws at now:
// configured and player Ping windows, custom endpoint windows and DNS
// generations. Nothing is deleted.
func closeWindowsTx(ctx context.Context, tx *sql.Tx, ws string, now time.Time) error {
	nowTS := timefmt.Format(now)
	ep := float64(now.UnixNano()) / 1e9
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE ping_target_windows SET valid_to = CASE WHEN valid_from > ? THEN valid_from ELSE ? END WHERE workspace_id=? AND valid_to IS NULL`, []any{nowTS, nowTS, ws}},
		{`UPDATE custom_ping_endpoint_windows SET ended_at = max(started_at, ?) WHERE workspace_id=? AND ended_at IS NULL`, []any{ep, ws}},
		{`UPDATE dns_generations SET ended_at = max(started_at, ?) WHERE workspace_id=? AND ended_at IS NULL`, []any{ep, ws}},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}

// reopenCustomWindowsTx opens a new endpoint window at now for every
// enabled custom target of ws (samples before now are never trusted).
func reopenCustomWindowsTx(ctx context.Context, tx *sql.Tx, ws string, now time.Time) error {
	ep := float64(now.UnixNano()) / 1e9
	_, err := tx.ExecContext(ctx, `INSERT INTO custom_ping_endpoint_windows (workspace_id, target_id, endpoint_revision, window_seq, kind, name, grp, address, started_at, ended_at, sample_not_before)
		SELECT t.workspace_id, t.id, t.endpoint_revision,
			(SELECT ifnull(max(w.window_seq), 0) + 1 FROM custom_ping_endpoint_windows w
			 WHERE w.workspace_id=t.workspace_id AND w.target_id=t.id AND w.endpoint_revision=t.endpoint_revision),
			t.kind, t.name, t.grp, t.address, ?, NULL, ?
		FROM custom_ping_targets t
		WHERE t.workspace_id=? AND t.enabled=1 AND NOT EXISTS (
			SELECT 1 FROM custom_ping_endpoint_windows o WHERE o.workspace_id=t.workspace_id AND o.target_id=t.id AND o.ended_at IS NULL)`,
		ep, ep, ws)
	return err
}

// MetaUpdate edits the name, description and metadata of a Workspace. The
// ID never changes; neither the config revision nor the generation move.
type MetaUpdate struct {
	ExpectedGeneration int64             `json:"expected_generation"`
	Name               *string           `json:"name,omitempty"`
	Description        *string           `json:"description,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

// UpdateMeta applies a MetaUpdate in one write transaction. Deleted
// Workspaces cannot be edited.
func (s *Service) UpdateMeta(ctx context.Context, g Guard, ws string, req MetaUpdate, now time.Time) (Lifecycle, error) {
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" || len(n) > 128 {
			return Lifecycle{}, apperr.New(apperr.CodeBadRequest, "workspace name must be 1-128 characters")
		}
		req.Name = &n
	}
	if req.Description != nil && len(*req.Description) > 1024 {
		return Lifecycle{}, apperr.New(apperr.CodeBadRequest, "description must be at most 1024 bytes")
	}
	var meta []byte
	if req.Metadata != nil {
		if len(req.Metadata) > 32 {
			return Lifecycle{}, apperr.New(apperr.CodeBadRequest, "at most 32 metadata keys")
		}
		for k, v := range req.Metadata {
			if k == "" || len(k) > 64 || len(v) > 256 {
				return Lifecycle{}, apperr.New(apperr.CodeBadRequest, "metadata keys are 1-64 bytes and values at most 256 bytes")
			}
		}
		meta, _ = json.Marshal(req.Metadata)
	}
	var out Lifecycle
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		cur, err := LoadLifecycleTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		if cur.State == StateDeleted {
			return apperr.Reasoned(apperr.CodeConflict, ReasonNotWritable, "workspace is deleted; writes are not allowed", map[string]any{"state": StateDeleted})
		}
		if req.ExpectedGeneration != cur.Generation {
			return apperr.Reasoned(apperr.CodeConflict, ReasonGenerationChanged, fmt.Sprintf("lifecycle generation changed: expected %d, current %d", req.ExpectedGeneration, cur.Generation),
				map[string]any{"expected": req.ExpectedGeneration, "current": cur.Generation})
		}
		nowTS := timefmt.Format(now)
		changed := map[string]any{}
		if req.Name != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET name=? WHERE id=?`, *req.Name, ws); err != nil {
				return err
			}
			changed["name"] = true
		}
		if req.Description != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workspace_lifecycle SET description=? WHERE workspace_id=?`, *req.Description, ws); err != nil {
				return err
			}
			changed["description"] = true
		}
		if meta != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE workspace_lifecycle SET metadata=? WHERE workspace_id=?`, string(meta), ws); err != nil {
				return err
			}
			changed["metadata_keys"] = len(req.Metadata)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspace_lifecycle SET updated_at=?, updated_by=? WHERE workspace_id=?`, nowTS, g.Actor(), ws); err != nil {
			return err
		}
		if _, err := g.Audit(ctx, tx, ws, "workspace.meta", ws, "success", changed); err != nil {
			return err
		}
		if _, err := storage.BumpState(ctx, tx, ws, now); err != nil {
			return err
		}
		out, err = LoadLifecycleTx(ctx, tx, ws)
		return err
	})
	return out, err
}

// DeleteEligibility reports whether a Workspace's data could be cleaned
// up. V2 never cleans automatically: a delete only tombstones the
// Workspace (its ID is never reused) and keeps every history row; physical
// cleanup needs a fresh, verified, restore-drilled COMPLETE archive of the
// current generation.
type DeleteEligibility struct {
	State               string   `json:"state"`
	Eligible            bool     `json:"cleanup_eligible"`
	Blockers            []string `json:"blockers"`
	OpenWindows         int      `json:"open_windows"`
	HistoryRows         int      `json:"history_rows"`
	VerifiedBackup      bool     `json:"verified_backup"`
	Archive             string   `json:"archive,omitempty"`
	ArchiveCompleteness string   `json:"archive_completeness,omitempty"`
	MetricsArchived     bool     `json:"metrics_archived"`
	PartialArchive      string   `json:"partial_archive,omitempty"`
}

// Eligibility computes the delete/cleanup eligibility of ws.
func (s *Service) Eligibility(ctx context.Context, ws string) (DeleteEligibility, error) {
	var e DeleteEligibility
	now := s.nowTime()
	maxAge := s.verifyMaxAge()
	err := s.store.Read(ctx, func(tx *sql.Tx) error {
		lc, err := LoadLifecycleTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		e.State = lc.State
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM ping_target_windows WHERE workspace_id=? AND valid_to IS NULL) +
			(SELECT count(*) FROM custom_ping_endpoint_windows WHERE workspace_id=? AND ended_at IS NULL)`, ws, ws).Scan(&e.OpenWindows); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM devices WHERE workspace_id=?) +
			(SELECT count(*) FROM inventory_events WHERE workspace_id=?) +
			(SELECT count(*) FROM workspace_config WHERE workspace_id=?)`, ws, ws, ws).Scan(&e.HistoryRows); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM backups WHERE verified_at IS NOT NULL`).Scan(&n); err == nil {
			e.VerifiedBackup = n > 0
		}
		e.Blockers = []string{}
		if lc.State == StateActive {
			e.Blockers = append(e.Blockers, "workspace_active")
		}
		if e.OpenWindows > 0 {
			e.Blockers = append(e.Blockers, "open_authorization_windows")
		}
		if e.HistoryRows > 0 {
			var id, path, manifestSHA256, verifiedAt, completeness string
			var metricsIncluded int
			err := tx.QueryRowContext(ctx, `SELECT id, path, manifest_sha256, verified_at, completeness, metrics_included
				FROM workspace_archives
				WHERE workspace_id=? AND lifecycle_generation=?
					AND lifecycle_state<>'active' AND verified_at IS NOT NULL
					AND drill_outcome='passed' AND created_at>=?
				ORDER BY (completeness='complete' AND metrics_included=1) DESC, created_at DESC
				LIMIT 1`, ws, lc.Generation, lc.UpdatedAt).Scan(&id, &path, &manifestSHA256, &verifiedAt, &completeness, &metricsIncluded)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				e.Blockers = append(e.Blockers, "archive_missing")
			case err != nil:
				return err
			default:
				isComplete := completeness == "complete" && metricsIncluded == 1
				if isComplete {
					e.ArchiveCompleteness = "complete"
				} else {
					e.ArchiveCompleteness = "partial"
					e.PartialArchive = id
				}
				vt, perr := timefmt.Parse(verifiedAt)
				if perr != nil || now.Sub(vt) > maxAge {
					e.Blockers = append(e.Blockers, "archive_verification_expired")
					if !isComplete {
						e.Blockers = append(e.Blockers, "archive_metrics_missing")
					}
					break
				}
				if blocker := inspectArchiveDisk(path, manifestSHA256, completeness == "complete", metricsIncluded == 1); blocker != "" {
					e.Blockers = append(e.Blockers, blocker)
					break
				}
				e.Archive = id
				e.MetricsArchived = true
			}
		}
		e.Eligible = len(e.Blockers) == 0
		return nil
	})
	return e, err
}

// CreateRequest creates a Workspace through the API.
type CreateRequest struct {
	ID          string
	Name        string
	Description string
	Metadata    map[string]string
	// Settings defaults to DefaultSettings (Remote OB off, AP publication
	// off).
	Settings *Settings
	Source   string
	// Within runs in the creation transaction after the Workspace exists
	// (an importer's DNS history and report); its failure creates nothing.
	Within func(ctx context.Context, tx *sql.Tx) error
	// TemplateOf records the template the Workspace was created from.
	TemplateOf string
	// AsTemplate creates a template: it never runs and can only be used to
	// create Workspaces or be deleted.
	AsTemplate bool
}

// CreateDisabled creates a Workspace in the disabled state with revision 1
// of its configuration, in one write transaction with the audit. It runs
// only once an Admin enables it.
func (s *Service) CreateDisabled(ctx context.Context, g Guard, req CreateRequest, now time.Time) (Workspace, error) {
	settings := DefaultSettings()
	if req.Settings != nil {
		settings = *req.Settings
	}
	if req.Source == "" {
		req.Source = "api"
	}
	if len(req.Description) > 1024 {
		return Workspace{}, apperr.New(apperr.CodeBadRequest, "description must be at most 1024 bytes")
	}
	meta := []byte("{}")
	if req.Metadata != nil {
		if len(req.Metadata) > 32 {
			return Workspace{}, apperr.New(apperr.CodeBadRequest, "at most 32 metadata keys")
		}
		for k, v := range req.Metadata {
			if k == "" || len(k) > 64 || len(v) > 256 {
				return Workspace{}, apperr.New(apperr.CodeBadRequest, "metadata keys are 1-64 bytes and values at most 256 bytes")
			}
		}
		meta, _ = json.Marshal(req.Metadata)
	}
	s.hooks.mu.Lock()
	defer s.hooks.mu.Unlock()
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ""); err != nil {
			return err
		}
		if err := CreateTx(ctx, tx, req.ID, req.Name, settings, req.Source, g.Actor(), now); err != nil {
			return err
		}
		if req.Within != nil {
			if err := req.Within(ctx, tx); err != nil {
				return err
			}
		}
		state := StateDisabled
		if req.AsTemplate {
			state = StateTemplate
		}
		return initNewTx(ctx, tx, g, req.ID, state, req.Description, string(meta), req.TemplateOf, now)
	})
	if err != nil {
		return Workspace{}, err
	}
	return s.Get(ctx, req.ID)
}

// initNewTx sets a just-created Workspace's initial state (disabled, or
// template) at generation 1 and records the creation event.
func initNewTx(ctx context.Context, tx *sql.Tx, g Guard, ws, state, description, meta, templateOf string, now time.Time) error {
	nowTS := timefmt.Format(now)
	var tmpl any
	if templateOf != "" {
		tmpl = templateOf
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_lifecycle SET state=?, description=?, metadata=?, template_of=?, updated_at=?, updated_by=? WHERE workspace_id=?`,
		state, description, meta, tmpl, nowTS, g.Actor(), ws); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET status='inactive' WHERE id=?`, ws); err != nil {
		return err
	}
	auditSeq, err := g.Audit(ctx, tx, ws, "workspace.create", ws, "success", map[string]any{"state": state, "template_of": templateOf})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workspace_lifecycle_events (workspace_id, seq, from_state, to_state, generation, reason, actor, audit_seq, at)
		VALUES (?, 1, 'created', ?, 1, '', ?, ?, ?)`, ws, state, g.Actor(), auditSeq, nowTS)
	return err
}
