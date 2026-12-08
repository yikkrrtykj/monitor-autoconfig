package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/logging"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// GenesisHash anchors the audit hash chain.
const GenesisHash = "genesis"

// AuditEntry is one audit record. Detail must not contain secrets; sensitive
// keys are redacted before storage.
type AuditEntry struct {
	Seq       int64          `json:"seq"`
	At        string         `json:"at"`
	Actor     string         `json:"actor"`
	Workspace string         `json:"workspace_id,omitempty"`
	Action    string         `json:"action"`
	Object    string         `json:"object"`
	Result    string         `json:"result"`
	Detail    map[string]any `json:"detail"`
	PrevHash  string         `json:"prev_hash"`
	EntryHash string         `json:"entry_hash"`
}

func sanitize(detail map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range detail {
		if logging.IsSensitiveKey(key) {
			out[key] = logging.Redacted
			continue
		}
		if nested, ok := value.(map[string]any); ok {
			out[key] = sanitize(nested)
			continue
		}
		out[key] = value
	}
	return out
}

func entryHash(prev string, e AuditEntry, detailJSON string) string {
	canonical, _ := json.Marshal([]string{prev, e.At, e.Actor, e.Workspace, e.Action, e.Object, e.Result, detailJSON})
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// appendAudit inserts an entry inside tx, chaining it to the previous one.
// The append-only triggers in the schema reject UPDATE and DELETE.
func appendAudit(ctx context.Context, tx *sql.Tx, now time.Time, actor, ws, action, object, result string, detail map[string]any) error {
	_, err := appendAuditSeq(ctx, tx, now, actor, ws, action, object, result, detail)
	return err
}

// appendAuditSeq is appendAudit returning the new entry's sequence number.
func appendAuditSeq(ctx context.Context, tx *sql.Tx, now time.Time, actor, ws, action, object, result string, detail map[string]any) (int64, error) {
	switch result {
	case "success", "denied", "failure":
	default:
		return 0, fmt.Errorf("invalid audit result %q", result)
	}
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(sanitize(detail))
	if err != nil {
		return 0, err
	}
	prev := GenesisHash
	err = tx.QueryRowContext(ctx, `SELECT entry_hash FROM audit_log ORDER BY seq DESC LIMIT 1`).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	e := AuditEntry{At: timefmt.Format(now), Actor: actor, Workspace: ws, Action: action, Object: object, Result: result}
	hash := entryHash(prev, e, string(raw))
	var wsValue any
	if ws != "" {
		wsValue = ws
	}
	var seq int64
	err = tx.QueryRowContext(ctx, `INSERT INTO audit_log (at, actor, workspace_id, action, object, result, detail, prev_hash, entry_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING seq`, e.At, actor, wsValue, action, object, result, string(raw), prev, hash).Scan(&seq)
	return seq, err
}

// Audit appends an entry in its own write transaction.
func (s *Service) Audit(ctx context.Context, actor, ws, action, object, result string, detail map[string]any) error {
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		return appendAudit(ctx, tx, s.now(), actor, ws, action, object, result, detail)
	})
}

// AuditEntries returns entries after seq (bounded); Admin only at the API.
func (s *Service) AuditEntries(ctx context.Context, after int64, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT seq, at, actor, ifnull(workspace_id, ''), action, object, result, detail, prev_hash, entry_hash
		FROM audit_log WHERE seq > ? ORDER BY seq LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var detail string
		if err := rows.Scan(&e.Seq, &e.At, &e.Actor, &e.Workspace, &e.Action, &e.Object, &e.Result, &detail, &e.PrevHash, &e.EntryHash); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(detail), &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// VerifyAuditChain recomputes every hash from the newest retention anchor
// (or genesis) and reports the first broken link. Threat model: this detects
// modification or deletion of individual rows by someone who cannot also
// rewrite the whole chain; it does not detect removal of the newest rows, nor
// a full rewrite by an attacker who controls the database or the program.
func (s *Service) VerifyAuditChain(ctx context.Context) (int, error) {
	prev, through := GenesisHash, int64(0)
	err := s.store.Reader().QueryRowContext(ctx, `SELECT through_seq, entry_hash FROM audit_anchors ORDER BY through_seq DESC LIMIT 1`).Scan(&through, &prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		prev, through = GenesisHash, 0
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT seq, at, actor, ifnull(workspace_id, ''), action, object, result, detail, prev_hash, entry_hash
		FROM audit_log WHERE seq > ? ORDER BY seq`, through)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	expected := through + 1
	for rows.Next() {
		var e AuditEntry
		var detail string
		if err := rows.Scan(&e.Seq, &e.At, &e.Actor, &e.Workspace, &e.Action, &e.Object, &e.Result, &detail, &e.PrevHash, &e.EntryHash); err != nil {
			return n, err
		}
		if e.Seq != expected || e.PrevHash != prev || entryHash(prev, e, detail) != e.EntryHash {
			return n, apperr.Wrap(apperr.CodeIntegrity, fmt.Sprintf("audit chain broken at seq %d", e.Seq), errChain)
		}
		prev = e.EntryHash
		expected++
		n++
	}
	return n, rows.Err()
}

// SystemAudit appends an audit entry for a system-initiated change (for
// example a configuration recovery revision) inside tx.
func (s *Service) SystemAudit(ctx context.Context, tx *sql.Tx, ws, action, object, result string, detail map[string]any) (int64, error) {
	return appendAuditSeq(ctx, tx, s.now(), "system", ws, action, object, result, detail)
}
