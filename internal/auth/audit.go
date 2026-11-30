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
	switch result {
	case "success", "denied", "failure":
	default:
		return fmt.Errorf("invalid audit result %q", result)
	}
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(sanitize(detail))
	if err != nil {
		return err
	}
	prev := GenesisHash
	err = tx.QueryRowContext(ctx, `SELECT entry_hash FROM audit_log ORDER BY seq DESC LIMIT 1`).Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	e := AuditEntry{At: now.UTC().Format(time.RFC3339Nano), Actor: actor, Workspace: ws, Action: action, Object: object, Result: result}
	hash := entryHash(prev, e, string(raw))
	var wsValue any
	if ws != "" {
		wsValue = ws
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_log (at, actor, workspace_id, action, object, result, detail, prev_hash, entry_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, e.At, actor, wsValue, action, object, result, string(raw), prev, hash)
	return err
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

// VerifyAuditChain recomputes every hash and reports the first broken link.
func (s *Service) VerifyAuditChain(ctx context.Context) (int, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT seq, at, actor, ifnull(workspace_id, ''), action, object, result, detail, prev_hash, entry_hash
		FROM audit_log ORDER BY seq`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	prev := GenesisHash
	n := 0
	for rows.Next() {
		var e AuditEntry
		var detail string
		if err := rows.Scan(&e.Seq, &e.At, &e.Actor, &e.Workspace, &e.Action, &e.Object, &e.Result, &detail, &e.PrevHash, &e.EntryHash); err != nil {
			return n, err
		}
		if e.PrevHash != prev || entryHash(prev, e, detail) != e.EntryHash {
			return n, apperr.New(apperr.CodeIntegrity, fmt.Sprintf("audit chain broken at seq %d", e.Seq))
		}
		prev = e.EntryHash
		n++
	}
	return n, rows.Err()
}
