package wsconfig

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
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
)

// Stable reasons of the configuration transaction (language neutral).
const (
	ReasonRevisionConflict   = "config_revision_conflict"
	ReasonDraftVersion       = "draft_version_conflict"
	ReasonPreflightRequired  = "preflight_required"
	ReasonPreflightFailed    = "preflight_failed"
	ReasonPreflightStale     = "preflight_stale"
	ReasonPreflightExpired   = "preflight_expired"
	ReasonOperationInFlight  = "operation_in_progress"
	ReasonRequestKeyReused   = "request_key_reused"
	ReasonGenerationChanged  = "lifecycle_generation_changed"
	ReasonLifecycleChanged   = "lifecycle_changed"
	ReasonSectionManagedByAP = "section_managed_by_api"
)

// Operation states (FRONTEND-CONTRACT 5.5).
const (
	OpPending        = "pending"
	OpApplying       = "applying"
	OpApplied        = "applied"
	OpFailed         = "failed"
	OpRecovering     = "recovering"
	OpRecovered      = "recovered"
	OpRecoveryFailed = "recovery_failed"
)

// Guard is the transactional authorisation of a write (auth.TxGuard).
type Guard = workspace.Guard

// Service is the configuration transaction service.
type Service struct {
	Store  *storage.Store
	Sealer Sealer
	Env    collect.Env
	Now    func() time.Time
	// Kick wakes the operation executor (optional).
	Kick func()
	// OnRevision is told after a new active revision is committed
	// (optional): the published snapshot (big-screen projection) is
	// refreshed promptly instead of on its next periodic pass.
	OnRevision func(ws string)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func newID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// Revision is one stored configuration revision (redacted).
type Revision struct {
	Revision      int    `json:"revision"`
	SchemaVersion int    `json:"schema_version"`
	Source        string `json:"source"`
	Actor         string `json:"actor"`
	CreatedAt     string `json:"created_at"`
	Digest        string `json:"digest"`
}

// LoadRevisionTx reads revision rev of ws (any schema) as an aggregate.
func LoadRevisionTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ws string, rev int) (Aggregate, Revision, error) {
	var body string
	var r Revision
	err := q.QueryRowContext(ctx, `SELECT revision, schema_version, body, source, actor, created_at FROM workspace_config WHERE workspace_id=? AND revision=?`, ws, rev).
		Scan(&r.Revision, &r.SchemaVersion, &body, &r.Source, &r.Actor, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Aggregate{}, Revision{}, apperr.New(apperr.CodeNotFound, "configuration revision not found")
	}
	if err != nil {
		return Aggregate{}, Revision{}, err
	}
	a, err := Decode(r.SchemaVersion, []byte(body))
	if err != nil {
		return Aggregate{}, Revision{}, apperr.Wrap(apperr.CodeIntegrity, "stored configuration is invalid", err)
	}
	r.Digest, _ = Digest(a)
	return a, r, nil
}

// ActiveTx returns the active aggregate and its revision.
func ActiveTx(ctx context.Context, tx *sql.Tx, ws string) (Aggregate, Revision, error) {
	var rev int
	err := tx.QueryRowContext(ctx, `SELECT config_revision FROM workspaces WHERE id=?`, ws).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return Aggregate{}, Revision{}, apperr.New(apperr.CodeNotFound, "workspace not found")
	}
	if err != nil {
		return Aggregate{}, Revision{}, err
	}
	return LoadRevisionTx(ctx, tx, ws, rev)
}

// Active returns the active aggregate (redacted) and revision.
func (s *Service) Active(ctx context.Context, ws string) (Aggregate, Revision, error) {
	var a Aggregate
	var r Revision
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		a, r, err = ActiveTx(ctx, tx, ws)
		return err
	})
	if err != nil {
		return Aggregate{}, Revision{}, err
	}
	red, err := Redact(a)
	return red, r, err
}

// ActiveSealed returns the active aggregate with sealed secrets
// (server-side runtime use only; never serialise it to a client).
func (s *Service) ActiveSealed(ctx context.Context, ws string) (Aggregate, Revision, error) {
	var a Aggregate
	var r Revision
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		a, r, err = ActiveTx(ctx, tx, ws)
		return err
	})
	return a, r, err
}

// Revisions lists the revisions of ws, newest first (bounded).
func (s *Service) Revisions(ctx context.Context, ws string, limit int) ([]Revision, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.Store.Reader().QueryContext(ctx, `SELECT revision FROM workspace_config WHERE workspace_id=? ORDER BY revision DESC LIMIT ?`, ws, limit)
	if err != nil {
		return nil, err
	}
	var revs []int
	for rows.Next() {
		var r int
		if err := rows.Scan(&r); err != nil {
			rows.Close()
			return nil, err
		}
		revs = append(revs, r)
	}
	rows.Close()
	out := []Revision{}
	for _, rev := range revs {
		_, r, err := LoadRevisionTx(ctx, s.Store.Reader(), ws, rev)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// RevisionBody returns one revision, redacted.
func (s *Service) RevisionBody(ctx context.Context, ws string, rev int) (Aggregate, Revision, error) {
	a, r, err := LoadRevisionTx(ctx, s.Store.Reader(), ws, rev)
	if err != nil {
		return Aggregate{}, Revision{}, err
	}
	red, err := Redact(a)
	return red, r, err
}

// Draft is an editable candidate. Body is always redacted in responses.
type Draft struct {
	ID           string    `json:"id"`
	WorkspaceID  string    `json:"workspace_id"`
	Owner        string    `json:"owner"`
	BaseRevision int       `json:"base_revision"`
	Version      int       `json:"version"`
	Digest       string    `json:"digest"`
	Body         Aggregate `json:"body"`
	CreatedAt    string    `json:"created_at"`
	UpdatedAt    string    `json:"updated_at"`
}

// SaveDraftRequest creates (ID empty) or replaces a draft.
type SaveDraftRequest struct {
	ID string `json:"id,omitempty"`
	// ExpectedVersion is the draft version the client edited (0 = new).
	ExpectedVersion int `json:"expected_version"`
	// BaseRevision is the active revision the draft starts from (new
	// drafts only; defaults to the current active revision).
	BaseRevision int             `json:"base_revision,omitempty"`
	Body         json.RawMessage `json:"body"`
	// restoreFrom supplies the sealed secrets of a restored revision.
	restoreFrom *Aggregate
}

func draftOwner(g Guard) string { return g.Actor() }

// SaveDraft validates the candidate's shape, resolves its secret inputs
// against the prior body (draft or base revision; a kept secret is never
// overwritten by its placeholder) and stores it sealed. Nothing runs.
func (s *Service) SaveDraft(ctx context.Context, g Guard, ws string, req SaveDraftRequest) (Draft, error) {
	cand, err := DecodeStrict(req.Body)
	if err != nil {
		return Draft{}, apperr.Reasoned(apperr.CodeBadRequest, ReasonSchemaInvalid, "draft body is not a valid configuration document", map[string]any{"detail": sanitize(err.Error())})
	}
	now := s.now()
	var out Draft
	err = s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		var err error
		out, err = s.saveDraftTx(ctx, tx, g, ws, req, cand, now)
		return err
	})
	return out, err
}

// ImportDraft creates the importing Admin's import draft of a V1 import
// candidate (C-R04): the Schema 2 aggregate converted from the latest
// import run's stored plan on the active revision, linked to that run in
// the same transaction. Only applying this draft releases the enable gate
// (v1import.EnableGateTx). Called again it recreates the draft — after a
// failed draft creation, a deleted draft, a failed or recovered import
// Apply, or a CLI import — and the new draft replaces the earlier link.
func (s *Service) ImportDraft(ctx context.Context, g Guard, ws string) (Draft, error) {
	now := s.now()
	var out Draft
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		run, plan, err := v1import.LatestPlanTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		base, _, err := ActiveTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(FromV1(base, plan))
		if err != nil {
			return err
		}
		cand, err := DecodeStrict(raw)
		if err != nil {
			return apperr.Wrap(apperr.CodeIntegrity, "converted import is not a valid configuration document", err)
		}
		if out, err = s.saveDraftTx(ctx, tx, g, ws, SaveDraftRequest{}, cand, now); err != nil {
			return err
		}
		return v1import.LinkDraftTx(ctx, tx, ws, run, out.ID)
	})
	return out, err
}

func (s *Service) saveDraftTx(ctx context.Context, tx *sql.Tx, g Guard, ws string, req SaveDraftRequest, cand Aggregate, now time.Time) (Draft, error) {
	var out Draft
	err := func() error {
		var prior Aggregate
		var base int
		version := 1
		id := req.ID
		created := timefmt.Format(now)
		if id == "" {
			if req.ExpectedVersion != 0 {
				return apperr.Reasoned(apperr.CodeConflict, ReasonDraftVersion, "a new draft has version 0", nil)
			}
			_, act, err := ActiveTx(ctx, tx, ws)
			if err != nil {
				return err
			}
			base = act.Revision
			if req.BaseRevision != 0 && req.BaseRevision != base {
				return conflictTx(ctx, tx, ws, req.BaseRevision, act.Revision)
			}
			prior, _, err = LoadRevisionTx(ctx, tx, ws, base)
			if err != nil {
				return err
			}
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM config_drafts WHERE workspace_id=? AND owner=?`, ws, draftOwner(g)).Scan(&n); err != nil {
				return err
			}
			if n >= MaxDraftsPerOwner {
				return apperr.Reasoned(apperr.CodeConflict, "draft_limit_reached", "too many drafts; delete one first", map[string]any{"limit": MaxDraftsPerOwner})
			}
			id = newID("drf_")
		} else {
			var body string
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT owner, base_revision, body, version, created_at FROM config_drafts WHERE workspace_id=? AND id=?`, ws, id).
				Scan(&owner, &base, &body, &version, &created)
			if errors.Is(err, sql.ErrNoRows) || err == nil && owner != draftOwner(g) {
				return apperr.New(apperr.CodeNotFound, "draft not found")
			}
			if err != nil {
				return err
			}
			if version != req.ExpectedVersion {
				return apperr.Reasoned(apperr.CodeConflict, ReasonDraftVersion, "draft changed since it was loaded",
					map[string]any{"expected": req.ExpectedVersion, "current": version})
			}
			if prior, err = DecodeStrict([]byte(body)); err != nil {
				return apperr.Wrap(apperr.CodeIntegrity, "stored draft is invalid", err)
			}
			version++
		}
		if req.restoreFrom != nil {
			prior = *req.restoreFrom
		}
		resolved, err := ResolveSecrets(cand, prior, ws, s.Sealer)
		if err != nil {
			return err
		}
		raw, err := Encode(resolved)
		if err != nil {
			return err
		}
		if len(raw) > MaxBytes {
			return apperr.Reasoned(apperr.CodeBadRequest, "config_too_large", "configuration exceeds 1 MiB", nil)
		}
		digest, _ := Digest(resolved)
		nowTS := timefmt.Format(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO config_drafts (workspace_id, id, owner, base_revision, body, digest, version, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (workspace_id, id) DO UPDATE SET body=excluded.body, digest=excluded.digest, version=excluded.version, updated_at=excluded.updated_at`,
			ws, id, draftOwner(g), base, string(raw), digest, version, created, nowTS); err != nil {
			return err
		}
		red, err := Redact(resolved)
		if err != nil {
			return err
		}
		out = Draft{ID: id, WorkspaceID: ws, Owner: draftOwner(g), BaseRevision: base, Version: version, Digest: digest, Body: red, CreatedAt: created, UpdatedAt: nowTS}
		return nil
	}()
	return out, err
}

// MaxDraftsPerOwner bounds the drafts one principal keeps per Workspace.
const MaxDraftsPerOwner = 16

// RestoreDraft starts a draft from an earlier revision's content (secrets
// kept sealed, never shown). Restoring goes through the same pre-flight and
// apply and always creates a new revision: history is never rewritten.
func (s *Service) RestoreDraft(ctx context.Context, g Guard, ws string, rev int) (Draft, error) {
	var old Aggregate
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		var err error
		old, _, err = LoadRevisionTx(ctx, tx, ws, rev)
		return err
	})
	if err != nil {
		return Draft{}, err
	}
	red, err := Redact(old)
	if err != nil {
		return Draft{}, err
	}
	// The redacted form marks every secret as kept; ResolveSecrets takes
	// the kept values from the restored revision itself (restoreFrom).
	raw, err := json.Marshal(red)
	if err != nil {
		return Draft{}, err
	}
	d, err := s.SaveDraft(ctx, g, ws, SaveDraftRequest{Body: raw, restoreFrom: &old})
	return d, err
}

func loadDraftTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ws, id, owner string) (Draft, Aggregate, error) {
	var d Draft
	var body string
	err := q.QueryRowContext(ctx, `SELECT id, owner, base_revision, body, digest, version, created_at, updated_at FROM config_drafts WHERE workspace_id=? AND id=?`, ws, id).
		Scan(&d.ID, &d.Owner, &d.BaseRevision, &body, &d.Digest, &d.Version, &d.CreatedAt, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) || err == nil && d.Owner != owner {
		return Draft{}, Aggregate{}, apperr.New(apperr.CodeNotFound, "draft not found")
	}
	if err != nil {
		return Draft{}, Aggregate{}, err
	}
	a, err := DecodeStrict([]byte(body))
	if err != nil {
		return Draft{}, Aggregate{}, apperr.Wrap(apperr.CodeIntegrity, "stored draft is invalid", err)
	}
	d.WorkspaceID = ws
	d.Body, err = Redact(a)
	return d, a, err
}

// GetDraft returns the caller's draft (redacted).
func (s *Service) GetDraft(ctx context.Context, ws, id, owner string) (Draft, error) {
	d, _, err := loadDraftTx(ctx, s.Store.Reader(), ws, id, owner)
	return d, err
}

// Drafts lists the caller's drafts (metadata only).
func (s *Service) Drafts(ctx context.Context, ws, owner string) ([]Draft, error) {
	rows, err := s.Store.Reader().QueryContext(ctx, `SELECT id FROM config_drafts WHERE workspace_id=? AND owner=? ORDER BY updated_at DESC LIMIT 20`, ws, owner)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := []Draft{}
	for _, id := range ids {
		d, err := s.GetDraft(ctx, ws, id, owner)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// DeleteDraft discards the caller's draft.
func (s *Service) DeleteDraft(ctx context.Context, g Guard, ws, id string) error {
	return s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM config_drafts WHERE workspace_id=? AND id=? AND owner=?`, ws, id, draftOwner(g))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return apperr.New(apperr.CodeNotFound, "draft not found")
		}
		return nil
	})
}

// DraftDiff returns the redacted diff from the draft's base revision and
// from the current active revision.
func (s *Service) DraftDiff(ctx context.Context, ws, id, owner string) (map[string]any, error) {
	var out map[string]any
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		d, cand, err := loadDraftTx(ctx, tx, ws, id, owner)
		if err != nil {
			return err
		}
		base, _, err := LoadRevisionTx(ctx, tx, ws, d.BaseRevision)
		if err != nil {
			return err
		}
		act, ar, err := ActiveTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		fromBase, err := Compute(base, cand)
		if err != nil {
			return err
		}
		out = map[string]any{"base_revision": d.BaseRevision, "active_revision": ar.Revision, "diff": fromBase}
		if ar.Revision != d.BaseRevision {
			since, err := Compute(base, act)
			if err != nil {
				return err
			}
			out["changed_since_base"] = since
		}
		return nil
	})
	return out, err
}

// evidenceTx gathers the read-only pre-flight evidence in tx.
func (s *Service) evidenceTx(ctx context.Context, tx *sql.Tx, ws string) (Evidence, error) {
	ev := Evidence{DeviceAddresses: map[string]string{}, Env: s.Env}
	rows, err := tx.QueryContext(ctx, `SELECT w.id, w.status = 'active' FROM workspaces w JOIN workspace_lifecycle l ON l.workspace_id=w.id
		WHERE w.id <> ? AND l.state IN ('active', 'disabled') ORDER BY w.id`, ws)
	if err != nil {
		return ev, err
	}
	type o struct {
		id     string
		active bool
	}
	var others []o
	for rows.Next() {
		var x o
		if err := rows.Scan(&x.id, &x.active); err != nil {
			rows.Close()
			return ev, err
		}
		others = append(others, x)
	}
	rows.Close()
	for _, x := range others {
		a, _, err := ActiveTx(ctx, tx, x.id)
		if err != nil {
			if ctx.Err() != nil {
				return ev, ctx.Err()
			}
			// Never skip silently: an unreadable Workspace makes the
			// cross-Workspace evidence incomplete (pre-flight fails).
			ev.Others = append(ev.Others, Other{WorkspaceID: x.id, Active: x.active, Unreadable: true})
			continue
		}
		ev.Others = append(ev.Others, Other{WorkspaceID: x.id, Active: x.active, Aggregate: a})
	}
	rows, err = tx.QueryContext(ctx, `SELECT address, device_id FROM management_addresses WHERE workspace_id=? AND valid_to IS NULL`, ws)
	if err != nil {
		return ev, err
	}
	for rows.Next() {
		var a, d string
		if err := rows.Scan(&a, &d); err != nil {
			rows.Close()
			return ev, err
		}
		ev.DeviceAddresses[a] = d
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ev, err
	}
	if err := claimsTx(ctx, tx, ws, &ev); err != nil {
		return ev, err
	}
	self, err := selfDigestTx(ctx, tx, ws)
	if err != nil {
		if ctx.Err() != nil {
			return ev, ctx.Err()
		}
		ev.Unavailable = append(ev.Unavailable, "self_state")
	}
	ev.Self = self
	return ev, nil
}

// claimSources are the runtime claims of other active Workspaces, read in
// the pre-flight's own read transaction (database only, bounded).
var claimSources = []struct {
	kind, query string
}{
	{ClaimDevice, `SELECT workspace_id, address FROM management_addresses WHERE valid_to IS NULL AND workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
	{ClaimPing, `SELECT workspace_id, address FROM ping_target_windows WHERE valid_to IS NULL AND workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
	{ClaimPlayer, `SELECT workspace_id, ip FROM player_seat_bindings WHERE valid_to IS NULL AND workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
	{ClaimCustom, `SELECT workspace_id, address FROM custom_ping_targets WHERE enabled=1 AND workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
	{ClaimCustom, `SELECT workspace_id, ip FROM dns_generations WHERE ended_at IS NULL AND workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
	{ClaimISP, `SELECT i.workspace_id, coalesce(json_extract(l.value, '$.wan_ip'), '') FROM infra_wan_inventory i, json_each(i.body, '$.lines') l
		WHERE i.workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
	{ClaimISP, `SELECT i.workspace_id, coalesce(json_extract(l.value, '$.metric_target'), '') FROM infra_wan_inventory i, json_each(i.body, '$.lines') l
		WHERE i.workspace_id IN (SELECT id FROM workspaces WHERE status='active' AND id <> ?)`},
}

// claimsTx reads other active Workspaces' runtime claims. A source that
// cannot be read, or more than MaxClaims rows, marks the evidence
// incomplete instead of silently passing.
func claimsTx(ctx context.Context, tx *sql.Tx, ws string, ev *Evidence) error {
	n := 0
	for _, src := range claimSources {
		rows, err := tx.QueryContext(ctx, src.query+` LIMIT ?`, ws, MaxClaims+1-n)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			ev.Unavailable = appendUnique(ev.Unavailable, "claims:"+src.kind)
			continue
		}
		for rows.Next() {
			var w, a string
			if err := rows.Scan(&w, &a); err != nil {
				ev.Unavailable = appendUnique(ev.Unavailable, "claims:"+src.kind)
				break
			}
			n++
			ev.AddClaim(a, Holder{WorkspaceID: w, Kind: src.kind})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			ev.Unavailable = appendUnique(ev.Unavailable, "claims:"+src.kind)
		}
		if n > MaxClaims {
			ev.Unavailable = appendUnique(ev.Unavailable, "claims_truncated")
			return nil
		}
	}
	return nil
}

func appendUnique(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

// selfSources is this Workspace's dynamic state that a pre-flight result
// is bound to: a change between pre-flight and Apply (a Custom Ping CRUD,
// a DNS generation, a binding, an authorization window, a WAN inventory
// generation, a runtime load) makes the pre-flight stale.
var selfSources = []string{
	`SELECT 'custom', revision, last_generation FROM custom_ping_meta WHERE workspace_id=?`,
	`SELECT 'dns', target_id, generation, ip FROM dns_generations WHERE workspace_id=? AND ended_at IS NULL ORDER BY target_id, generation`,
	`SELECT 'port', service_id, device_id, port_id, role FROM port_bindings WHERE workspace_id=? AND valid_to IS NULL ORDER BY service_id, port_id`,
	`SELECT 'seat', team, seat, network, ip, device_id, port_id FROM player_seat_bindings WHERE workspace_id=? AND valid_to IS NULL ORDER BY team, seat, network`,
	`SELECT 'window', target_key, address FROM ping_target_windows WHERE workspace_id=? AND valid_to IS NULL ORDER BY target_key`,
	`SELECT 'wan', generation FROM infra_wan_inventory WHERE workspace_id=?`,
	`SELECT 'runtime', module, applied_revision, generation FROM config_runtime_state WHERE workspace_id=? ORDER BY module`,
}

func selfDigestTx(ctx context.Context, tx *sql.Tx, ws string) (string, error) {
	h := sha256.New()
	for _, q := range selfSources {
		rows, err := tx.QueryContext(ctx, q, ws)
		if err != nil {
			return "", err
		}
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return "", err
			}
			for _, v := range vals {
				if b, ok := v.([]byte); ok {
					v = string(b)
				}
				fmt.Fprintf(h, "%v\x1f", v)
			}
			h.Write([]byte{'\n'})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PreflightRecord is a stored pre-flight result.
type PreflightRecord struct {
	ID      string `json:"id"`
	DraftID string `json:"draft_id"`
	Result
}

// RunPreflight runs the side-effect-free pre-flight of a draft and stores
// its result (the only write: the result row itself).
func (s *Service) RunPreflight(ctx context.Context, g Guard, ws, draftID string) (PreflightRecord, error) {
	now := s.now()
	var rec PreflightRecord
	var res Result
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		_, cand, err := loadDraftTx(ctx, tx, ws, draftID, draftOwner(g))
		if err != nil {
			return err
		}
		lc, err := workspace.LoadLifecycleTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		base, br, err := ActiveTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		ev, err := s.evidenceTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		res = Preflight(ws, base, br.Revision, lc.Generation, cand, ev, now)
		if err := importReviewTx(ctx, tx, ws, draftID, cand, &res); err != nil {
			return err
		}
		red, err := redactDiff(res.Diff)
		if err != nil {
			return err
		}
		res.Diff = red
		return nil
	})
	if err != nil {
		return PreflightRecord{}, err
	}
	rec = PreflightRecord{ID: newID("pfl_"), DraftID: draftID, Result: res}
	raw, _ := json.Marshal(res)
	err = s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		ok := 0
		if res.OK {
			ok = 1
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO config_preflights (workspace_id, id, draft_id, candidate_digest, base_revision, generation, evidence_digest, ok, result, created_by, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ws, rec.ID, draftID, res.CandidateDigest, res.BaseRevision, res.Generation, res.EvidenceDigest, ok, string(raw), g.Actor(),
			timefmt.Format(now), timefmt.Format(now.Add(PreflightTTL)))
		if err != nil {
			return err
		}
		_, _ = tx.ExecContext(ctx, `DELETE FROM config_preflights WHERE workspace_id=? AND expires_at < ?`, ws, timefmt.Format(now.Add(-24*time.Hour)))
		return nil
	})
	return rec, err
}

// redactDiff is a no-op guard: Compute never carries secret values, but
// the diff of a pre-flight is re-checked before it is stored or returned.
func redactDiff(d Diff) (Diff, error) {
	for _, c := range d.Changes {
		if c.Secret && (c.Before != nil || c.After != nil) {
			return Diff{}, errors.New("secret value in diff")
		}
	}
	return d, nil
}

// ApplyRequest submits a draft for apply.
type ApplyRequest struct {
	DraftID          string `json:"draft_id"`
	PreflightID      string `json:"preflight_id"`
	ExpectedRevision int    `json:"expected_revision"`
	RequestKey       string `json:"request_key"`
}

func (r ApplyRequest) digest() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d", r.DraftID, r.PreflightID, r.ExpectedRevision)))
	return hex.EncodeToString(sum[:])
}

// Step records what one module actually reached.
type Step struct {
	Persisted     bool   `json:"persisted"`
	RuntimeLoaded string `json:"runtime_loaded"` // done, pending, failed, not_applicable
	Published     string `json:"published"`
	Sampled       string `json:"sampled"`
	Verified      bool   `json:"verified"`
	Error         string `json:"error,omitempty"`
}

// Operation is an apply / recovery task.
type Operation struct {
	ID           string          `json:"id"`
	WorkspaceID  string          `json:"workspace_id"`
	Kind         string          `json:"kind"`
	ParentID     string          `json:"parent_id,omitempty"`
	FromRevision int             `json:"from_revision"`
	ToRevision   int             `json:"to_revision"`
	Generation   int64           `json:"lifecycle_generation"`
	Modules      []string        `json:"modules"`
	State        string          `json:"state"`
	Steps        map[string]Step `json:"steps"`
	Attempts     int             `json:"attempts"`
	Rechecks     int             `json:"rechecks"`
	NextCheckAt  string          `json:"next_check_at,omitempty"`
	DeadlineAt   string          `json:"deadline_at"`
	ErrorReason  string          `json:"error_reason,omitempty"`
	Actor        string          `json:"actor"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
}

// VerifyWindow bounds how long an operation verifies before it falls back
// to Pending with bounded rechecks.
const VerifyWindow = 90 * time.Second

// Apply validates and commits a draft in one write transaction: the
// authorisation, the lifecycle state and generation, the expected revision
// (409 with a redacted diff on conflict), the candidate's consistency with
// a passed, unexpired pre-flight bound to the same base, generation and
// evidence, idempotency by request key, the single in-flight operation,
// the new revision, the operation intent and the audit. A commit is not
// Applied: the executor loads, verifies and records the runtime revision.
func (s *Service) Apply(ctx context.Context, g Guard, ws string, req ApplyRequest) (Operation, bool, error) {
	if len(req.RequestKey) < 8 || len(req.RequestKey) > 128 {
		return Operation{}, false, apperr.New(apperr.CodeBadRequest, "request_key must be 8-128 characters")
	}
	if req.DraftID == "" || req.PreflightID == "" {
		return Operation{}, false, apperr.Reasoned(apperr.CodeBadRequest, ReasonPreflightRequired, "draft_id and preflight_id are required", nil)
	}
	now := s.now()
	var op Operation
	repeated := false
	err := s.Store.Write(ctx, func(tx *sql.Tx) error {
		if err := g.Authorize(ctx, tx, ws); err != nil {
			return err
		}
		// Idempotency first: the same key and request returns the
		// recorded operation (still authorised above).
		var existingID, existingDigest string
		err := tx.QueryRowContext(ctx, `SELECT id, request_digest FROM config_operations WHERE workspace_id=? AND request_key=?`, ws, req.RequestKey).
			Scan(&existingID, &existingDigest)
		if err == nil {
			if existingDigest != req.digest() {
				return apperr.Reasoned(apperr.CodeConflict, ReasonRequestKeyReused, "request_key was used for a different request", nil)
			}
			repeated = true
			op, err = loadOpTx(ctx, tx, ws, existingID)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		lc, err := workspace.RequireState(ctx, tx, ws, workspace.StateActive, workspace.StateDisabled)
		if err != nil {
			return err
		}
		_, act, err := ActiveTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		if act.Revision != req.ExpectedRevision {
			return conflictTx(ctx, tx, ws, req.ExpectedRevision, act.Revision)
		}
		d, cand, err := loadDraftTx(ctx, tx, ws, req.DraftID, draftOwner(g))
		if err != nil {
			return err
		}
		if d.BaseRevision != act.Revision {
			return conflictTx(ctx, tx, ws, d.BaseRevision, act.Revision)
		}
		var pfDigest, pfEvidence, pfExpires string
		var pfBase, pfOK int
		var pfGen int64
		err = tx.QueryRowContext(ctx, `SELECT candidate_digest, base_revision, generation, evidence_digest, ok, expires_at FROM config_preflights WHERE workspace_id=? AND id=? AND draft_id=?`,
			ws, req.PreflightID, req.DraftID).Scan(&pfDigest, &pfBase, &pfGen, &pfEvidence, &pfOK, &pfExpires)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.Reasoned(apperr.CodeConflict, ReasonPreflightRequired, "no pre-flight for this draft", nil)
		}
		if err != nil {
			return err
		}
		switch {
		case pfOK != 1:
			return apperr.Reasoned(apperr.CodeConflict, ReasonPreflightFailed, "the pre-flight did not pass", nil)
		case pfExpires < timefmt.Format(now):
			return apperr.Reasoned(apperr.CodeConflict, ReasonPreflightExpired, "the pre-flight expired", nil)
		case pfGen != lc.Generation:
			return apperr.Reasoned(apperr.CodeConflict, ReasonGenerationChanged, "the lifecycle generation changed since the pre-flight", map[string]any{"expected": pfGen, "current": lc.Generation})
		case pfDigest != d.Digest || pfBase != act.Revision:
			return apperr.Reasoned(apperr.CodeConflict, ReasonPreflightStale, "the draft changed since the pre-flight", nil)
		}
		ev, err := s.evidenceTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		if ev.Digest() != pfEvidence {
			return apperr.Reasoned(apperr.CodeConflict, ReasonPreflightStale, "the evidence changed since the pre-flight", nil)
		}
		base, _, err := LoadRevisionTx(ctx, tx, ws, act.Revision)
		if err != nil {
			return err
		}
		diff, err := Compute(base, cand)
		if err != nil {
			return err
		}
		modules := modulesOf(diff)
		next := act.Revision + 1
		raw, err := Encode(cand)
		if err != nil {
			return err
		}
		if err := writeRevisionTx(ctx, tx, ws, act.Revision, next, raw, "operator", g.Actor(), now); err != nil {
			return err
		}
		auditSeq, err := g.Audit(ctx, tx, ws, "workspace.config.apply", fmt.Sprintf("revision:%d", next), "success", map[string]any{
			"from_revision": act.Revision, "to_revision": next, "sections": diff.Sections, "changes": diff.Total, "modules": modules})
		if err != nil {
			return err
		}
		op, err = insertOpTx(ctx, tx, ws, "apply", "", req.RequestKey, req.digest(), act.Revision, next, lc.Generation, modules, g.Actor(), auditSeq, now)
		if err != nil {
			return err
		}
		// Applying a V1 import draft is the import review (enable gate).
		if err := v1import.BindApplyTx(ctx, tx, ws, req.DraftID, op.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM config_drafts WHERE workspace_id=? AND id=?`, ws, req.DraftID); err != nil {
			return err
		}
		_, err = storage.BumpState(ctx, tx, ws, now)
		return err
	})
	if err == nil && !repeated && s.Kick != nil {
		s.Kick()
	}
	if err == nil && !repeated && s.OnRevision != nil {
		s.OnRevision(ws)
	}
	return op, repeated, err
}

// writeRevisionTx appends revision next (expected current: cur) and makes
// it active; the conditional update refuses a concurrent writer.
func writeRevisionTx(ctx context.Context, tx *sql.Tx, ws string, cur, next int, body []byte, source, actor string, now time.Time) error {
	res, err := tx.ExecContext(ctx, `UPDATE workspaces SET config_revision=? WHERE id=? AND config_revision=?`, next, ws, cur)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return apperr.Reasoned(apperr.CodeConflict, ReasonRevisionConflict, "configuration revision changed", nil)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO workspace_config (workspace_id, revision, schema_version, body, source, actor, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ws, next, SchemaVersion, string(body), source, actor, timefmt.Format(now))
	return err
}

// conflictTx builds the 409 for a stale revision with the redacted diff of
// what changed since the client's base.
func conflictTx(ctx context.Context, tx *sql.Tx, ws string, expected, current int) error {
	e := apperr.Reasoned(apperr.CodeConflict, ReasonRevisionConflict, "configuration revision changed",
		map[string]any{"expected": expected, "current": current})
	base, _, err1 := LoadRevisionTx(ctx, tx, ws, expected)
	cur, _, err2 := LoadRevisionTx(ctx, tx, ws, current)
	if err1 == nil && err2 == nil {
		if d, err := Compute(base, cur); err == nil {
			return e.WithDetail(map[string]any{"changed_since_base": d})
		}
	}
	return e
}

func modulesOf(d Diff) []string {
	set := map[string]bool{}
	for _, s := range d.Sections {
		for _, m := range ModuleOf[s] {
			set[m] = true
		}
	}
	out := make([]string, 0, len(set))
	for m := range set {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

func insertOpTx(ctx context.Context, tx *sql.Tx, ws, kind, parent, key, digest string, from, to int, gen int64, modules []string, actor string, auditSeq int64, now time.Time) (Operation, error) {
	id := newID("op_")
	steps := map[string]Step{}
	for _, m := range modules {
		steps[m] = Step{Persisted: true, RuntimeLoaded: "pending", Published: "pending", Sampled: "pending"}
	}
	mods, _ := json.Marshal(modules)
	st, _ := json.Marshal(steps)
	nowTS := timefmt.Format(now)
	var par any
	if parent != "" {
		par = parent
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO config_operations (workspace_id, id, request_key, request_digest, kind, parent_id, from_revision, to_revision, generation, modules, state, steps, next_check_at, deadline_at, actor, audit_seq, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?, ?, ?)`,
		ws, id, key, digest, kind, par, from, to, gen, string(mods), string(st), nowTS, timefmt.Format(now.Add(VerifyWindow)), actor, auditSeq, nowTS, nowTS); err != nil {
		if storage.SQLiteCode(err) == 19 { // constraint: one in-flight operation
			return Operation{}, apperr.Reasoned(apperr.CodeConflict, ReasonOperationInFlight, "another configuration operation is in progress", nil)
		}
		return Operation{}, err
	}
	return loadOpTx(ctx, tx, ws, id)
}

func loadOpTx(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, ws, id string) (Operation, error) {
	var op Operation
	var mods, steps string
	var parent, next, reason sql.NullString
	err := q.QueryRowContext(ctx, `SELECT id, kind, parent_id, from_revision, to_revision, generation, modules, state, steps, attempts, rechecks, next_check_at, deadline_at, error_reason, actor, created_at, updated_at
		FROM config_operations WHERE workspace_id=? AND id=?`, ws, id).
		Scan(&op.ID, &op.Kind, &parent, &op.FromRevision, &op.ToRevision, &op.Generation, &mods, &op.State, &steps, &op.Attempts, &op.Rechecks, &next, &op.DeadlineAt, &reason, &op.Actor, &op.CreatedAt, &op.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, apperr.New(apperr.CodeNotFound, "operation not found")
	}
	if err != nil {
		return Operation{}, err
	}
	op.WorkspaceID, op.ParentID, op.NextCheckAt, op.ErrorReason = ws, parent.String, next.String, reason.String
	if err := json.Unmarshal([]byte(mods), &op.Modules); err != nil {
		return Operation{}, err
	}
	if err := json.Unmarshal([]byte(steps), &op.Steps); err != nil {
		return Operation{}, err
	}
	return op, nil
}

// GetOperation returns one operation.
func (s *Service) GetOperation(ctx context.Context, ws, id string) (Operation, error) {
	return loadOpTx(ctx, s.Store.Reader(), ws, id)
}

// Operations lists recent operations, newest first.
func (s *Service) Operations(ctx context.Context, ws string, limit int) ([]Operation, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.Store.Reader().QueryContext(ctx, `SELECT id FROM config_operations WHERE workspace_id=? ORDER BY created_at DESC, id DESC LIMIT ?`, ws, limit)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := []Operation{}
	for _, id := range ids {
		op, err := s.GetOperation(ctx, ws, id)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, nil
}

// RuntimeRevision is a module's verified runtime revision.
type RuntimeRevision struct {
	Module          string `json:"module"`
	AppliedRevision int    `json:"applied_revision"`
	Generation      int64  `json:"lifecycle_generation"`
	VerifiedAt      string `json:"verified_at"`
	OperationID     string `json:"operation_id"`
}

// RuntimeRevisions lists the Runtime Applied Revision per module.
func (s *Service) RuntimeRevisions(ctx context.Context, ws string) ([]RuntimeRevision, error) {
	rows, err := s.Store.Reader().QueryContext(ctx, `SELECT module, applied_revision, generation, verified_at, operation_id FROM config_runtime_state WHERE workspace_id=? ORDER BY module`, ws)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RuntimeRevision{}
	for rows.Next() {
		var r RuntimeRevision
		if err := rows.Scan(&r.Module, &r.AppliedRevision, &r.Generation, &r.VerifiedAt, &r.OperationID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CancelInFlightTx fails every unfinished operation of ws inside a
// lifecycle transaction: an old task never restores revoked state.
func CancelInFlightTx(ctx context.Context, tx *sql.Tx, ws string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE config_operations SET state='failed', error_reason=?, next_check_at=NULL, updated_at=?
		WHERE workspace_id=? AND state IN ('pending', 'applying', 'recovering')`, ReasonLifecycleChanged, timefmt.Format(now), ws)
	return err
}

// Compare returns the redacted field-level diff from Workspace base's
// active configuration to Workspace cand's (V2.0-C C7: an imported
// candidate against the Workspace it would replace). Secrets compare by
// presence only.
func (s *Service) Compare(ctx context.Context, base, cand string) (map[string]any, error) {
	var out map[string]any
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		a, ar, err := ActiveTx(ctx, tx, base)
		if err != nil {
			return err
		}
		b, br, err := ActiveTx(ctx, tx, cand)
		if err != nil {
			return err
		}
		d, err := Compute(a, b)
		if err != nil {
			return err
		}
		out = map[string]any{"base": map[string]any{"workspace_id": base, "revision": ar}, "candidate": map[string]any{"workspace_id": cand, "revision": br}, "diff": d}
		return nil
	})
	return out, err
}

// StripSecrets removes every secret (sealed or redacted) from a: a
// template or a copy to another Workspace never carries credentials (they
// are sealed to their Workspace and must be entered again).
func StripSecrets(a Aggregate) (Aggregate, error) {
	t, err := tree(a)
	if err != nil {
		return Aggregate{}, err
	}
	out, err := mapSecrets(t, "", func(string, json.RawMessage) (any, error) { return nil, nil })
	if err != nil {
		return Aggregate{}, err
	}
	m, _ := out.(map[string]any)
	return fromTree(m)
}

// CopyRequest creates a Workspace from another one's active configuration.
type CopyRequest struct {
	Source      string            `json:"source"`
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// SaveAsTemplate creates template Workspace req.ID from the active
// configuration of req.Source (secrets stripped); FromTemplate creates a
// disabled Workspace from template req.Source. Both write the copied
// configuration as revision 2 (source "template") in the creation
// transaction; the copy never shares state, windows or history with its
// source. (V2.0-C C8.)
func (s *Service) SaveAsTemplate(ctx context.Context, ws *workspace.Service, g Guard, req CopyRequest) (workspace.Workspace, error) {
	return s.copyInto(ctx, ws, g, req, true)
}

// FromTemplate: see SaveAsTemplate.
func (s *Service) FromTemplate(ctx context.Context, ws *workspace.Service, g Guard, req CopyRequest) (workspace.Workspace, error) {
	return s.copyInto(ctx, ws, g, req, false)
}

func (s *Service) copyInto(ctx context.Context, ws *workspace.Service, g Guard, req CopyRequest, asTemplate bool) (workspace.Workspace, error) {
	now := s.now()
	var src Aggregate
	err := s.Store.Read(ctx, func(tx *sql.Tx) error {
		lc, err := workspace.LoadLifecycleTx(ctx, tx, req.Source)
		if err != nil {
			return err
		}
		switch {
		case lc.State == workspace.StateDeleted:
			return apperr.New(apperr.CodeNotFound, "workspace not found")
		case !asTemplate && lc.State != workspace.StateTemplate:
			return apperr.Reasoned(apperr.CodeConflict, "source_not_template", "the source is not a template", nil)
		case asTemplate && lc.State == workspace.StateTemplate:
			return apperr.Reasoned(apperr.CodeConflict, "source_is_template", "the source is already a template", nil)
		}
		src, _, err = ActiveTx(ctx, tx, req.Source)
		return err
	})
	if err != nil {
		return workspace.Workspace{}, err
	}
	if src, err = StripSecrets(src); err != nil {
		return workspace.Workspace{}, err
	}
	if !asTemplate {
		// Module switches keep the template's values (never silently
		// lost); their source records that they came from a template.
		src.RemoteOB.Source, src.BusinessVLAN.Source = "template", "template"
	}
	raw, err := Encode(src)
	if err != nil {
		return workspace.Workspace{}, err
	}
	settings := workspace.DefaultSettings()
	tmplOf := ""
	if !asTemplate {
		tmplOf = req.Source
	}
	return ws.CreateDisabled(ctx, g, workspace.CreateRequest{ID: req.ID, Name: req.Name, Description: req.Description, Metadata: req.Metadata,
		Settings: &settings, Source: "template", TemplateOf: tmplOf, AsTemplate: asTemplate,
		Within: func(ctx context.Context, tx *sql.Tx) error {
			return writeRevisionTx(ctx, tx, req.ID, 1, 2, raw, "template", g.Actor(), now)
		}}, now)
}
