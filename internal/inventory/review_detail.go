package inventory

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
)

// ReviewEvidence is the structured, field-limited evidence of a review
// (B0-1). It is served only to principals holding identity value rights;
// the raw stored observation is never served.
type ReviewEvidence struct {
	ObservedAt        string               `json:"observed_at,omitempty"`
	Source            string               `json:"source,omitempty"`
	ManagementAddress string               `json:"management_address,omitempty"`
	Hostname          string               `json:"hostname,omitempty"`
	SysObjectID       string               `json:"sys_object_id,omitempty"`
	VendorCanonical   string               `json:"vendor_canonical,omitempty"`
	VendorConflict    bool                 `json:"vendor_conflict,omitempty"`
	StrongKeys        []identity.Key       `json:"strong_keys,omitempty"`
	Components        []identity.Component `json:"components,omitempty"`
	InterfaceCount    int                  `json:"interface_count"`
	// Other is set for port, link and migration reviews whose evidence is
	// not a device observation: their small structured record.
	Other map[string]any `json:"other,omitempty"`
}

// CandidateView summarises a candidate device for a decision.
type CandidateView struct {
	DeviceID      string         `json:"device_id"`
	DisplayName   string         `json:"display_name"`
	IdentityState string         `json:"identity_state"`
	Lifecycle     string         `json:"lifecycle"`
	LastSeenAt    string         `json:"last_seen_at,omitempty"`
	Addresses     []string       `json:"active_addresses"`
	StrongKeys    []identity.Key `json:"strong_keys"`
	StackMembers  []string       `json:"stack_members"`
}

// DecisionView is the recorded decision of a resolved review.
type DecisionView struct {
	ID        string          `json:"id"`
	Actor     string          `json:"actor"`
	Decision  string          `json:"decision"`
	Revision  int64           `json:"review_revision"`
	AuditSeq  int64           `json:"audit_seq"`
	DecidedAt string          `json:"decided_at"`
	Result    json.RawMessage `json:"result"`
}

// ReviewDetail is a review with what a decision needs.
type ReviewDetail struct {
	ReviewView
	Evidence   ReviewEvidence  `json:"evidence"`
	Candidates []CandidateView `json:"candidate_devices"`
	Decisions  []string        `json:"available_decisions"`
	Decision   *DecisionView   `json:"decision,omitempty"`
}

// Review returns one review with structured evidence and candidates.
func (r *Repository) Review(ctx context.Context, ws, id string) (ReviewDetail, error) {
	var d ReviewDetail
	err := r.read(ctx, func(tx *sql.Tx) error {
		var candidates, observation string
		if err := tx.QueryRowContext(ctx, `SELECT id, subject, conflict_type, reason, candidates, observation, state, resolution, occurrences, revision,
			ifnull(first_seen, created_at), ifnull(last_seen, created_at), created_at FROM identity_reviews WHERE workspace_id=? AND id=?`, ws, id).
			Scan(&d.ID, &d.Subject, &d.ConflictType, &d.Reason, &candidates, &observation, &d.State, &d.Resolution, &d.Occurrences, &d.Revision,
				&d.FirstSeen, &d.LastSeen, &d.CreatedAt); err != nil {
			if err == sql.ErrNoRows {
				return apperr.New(apperr.CodeNotFound, "review not found")
			}
			return err
		}
		if err := json.Unmarshal([]byte(candidates), &d.ReviewView.Candidates); err != nil {
			return err
		}
		d.Evidence = reviewEvidence(d.Subject, observation)
		d.Decisions = []string{}
		if d.State == "pending" {
			for decision := range allowedDecisions(d.Subject, d.ConflictType) {
				d.Decisions = append(d.Decisions, decision)
			}
			sort.Strings(d.Decisions)
		}
		cands := []CandidateView{}
		if d.Subject == "device" {
			for _, cid := range d.ReviewView.Candidates {
				c, ok, err := candidateView(ctx, tx, ws, cid)
				if err != nil {
					return err
				}
				if ok {
					cands = append(cands, c)
				}
			}
		}
		d.Candidates = cands
		var dv DecisionView
		var result string
		err := tx.QueryRowContext(ctx, `SELECT id, actor, decision, review_revision, audit_seq, decided_at, result FROM identity_decisions
			WHERE workspace_id=? AND review_id=?`, ws, id).Scan(&dv.ID, &dv.Actor, &dv.Decision, &dv.Revision, &dv.AuditSeq, &dv.DecidedAt, &result)
		if err == nil {
			dv.Result = json.RawMessage(result)
			d.Decision = &dv
		} else if err != sql.ErrNoRows {
			return err
		}
		return nil
	})
	return d, err
}

func reviewEvidence(subject, raw string) ReviewEvidence {
	var e ReviewEvidence
	if subject == "device" {
		var obs identity.Observation
		if json.Unmarshal([]byte(raw), &obs) == nil && obs.Validate() == nil {
			vendor := obs.ResolveVendor()
			e = ReviewEvidence{ObservedAt: ts(obs.ObservedAt), Source: obs.Source, ManagementAddress: obs.ManagementAddress, Hostname: obs.Hostname,
				SysObjectID: obs.SysObjectID, VendorCanonical: vendor.Canonical, VendorConflict: vendor.Conflict, StrongKeys: obs.StrongKeys(),
				Components: obs.Components, InterfaceCount: len(obs.Interfaces)}
			return e
		}
	}
	var other map[string]any
	if json.Unmarshal([]byte(raw), &other) == nil {
		// Only small, known structured fields are exposed.
		e.Other = map[string]any{}
		for _, k := range []string{"management_address", "name", "kind", "serial_scope", "component"} {
			if v, ok := other[k]; ok {
				e.Other[k] = v
			}
		}
		if link, ok := other["link"].(map[string]any); ok {
			for _, k := range []string{"local_device_id", "local_port", "remote_chassis_id", "remote_port", "source", "observed_at"} {
				if v, ok := link[k]; ok {
					e.Other["link_"+k] = v
				}
			}
		}
	}
	return e
}

func candidateView(ctx context.Context, tx *sql.Tx, ws, id string) (CandidateView, bool, error) {
	c := CandidateView{DeviceID: id, Addresses: []string{}, StrongKeys: []identity.Key{}, StackMembers: []string{}}
	var lastSeen sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT display_name, identity_state, lifecycle, last_seen_at FROM devices WHERE workspace_id=? AND id=?`, ws, id).
		Scan(&c.DisplayName, &c.IdentityState, &c.Lifecycle, &lastSeen)
	if err == sql.ErrNoRows {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	c.LastSeenAt = lastSeen.String
	rows, err := tx.QueryContext(ctx, `SELECT address FROM management_addresses WHERE workspace_id=? AND device_id=? AND valid_to IS NULL ORDER BY address`, ws, id)
	if err != nil {
		return c, false, err
	}
	if c.Addresses, err = scanStrings(rows); err != nil {
		return c, false, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT kind, scope, value FROM device_evidence WHERE workspace_id=? AND device_id=? AND confidence='strong' AND valid_to IS NULL ORDER BY kind, scope`, ws, id)
	if err != nil {
		return c, false, err
	}
	for rows.Next() {
		var k identity.Key
		if err := rows.Scan(&k.Kind, &k.Scope, &k.Value); err != nil {
			rows.Close()
			return c, false, err
		}
		c.StrongKeys = append(c.StrongKeys, k)
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `SELECT slot || '=' || serial FROM device_components WHERE workspace_id=? AND device_id=? AND class='stack_member' AND valid_to IS NULL ORDER BY slot`, ws, id)
	if err != nil {
		return c, false, err
	}
	if c.StackMembers, err = scanStrings(rows); err != nil {
		return c, false, err
	}
	if c.Addresses == nil {
		c.Addresses = []string{}
	}
	if c.StackMembers == nil {
		c.StackMembers = []string{}
	}
	return c, true, nil
}
