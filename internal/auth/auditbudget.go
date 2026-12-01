package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Audit budget (F-03). Critical events are always individual rows written in
// the same transaction as the change they describe. Repeated untrusted
// events (unauthenticated login failures, rate-limited or locked attempts,
// kiosk exchange failures, and authorisation denials beyond a per-principal
// budget) are counted in memory and written as one summary row per key per
// flush window. Memory is bounded by MaxSummaryKeys; anything beyond is
// counted as overflow, never dropped silently.
const (
	MaxSummaryKeys      = 64
	DeniedPerPrincipal  = 30 // individual denial rows per principal per window
	maxSamplesPerKey    = 3
	maxTrackedPrincipal = 1024
)

type summaryKey struct {
	action, result, reason, client string
}

type summary struct {
	count       int64
	first, last time.Time
	samples     []string
}

type auditBudget struct {
	mu            sync.Mutex
	windowStart   time.Time
	summaries     map[summaryKey]*summary
	overflow      int64
	flushFailures int64
	denied        map[string]int
}

func newAuditBudget(now time.Time) *auditBudget {
	return &auditBudget{windowStart: now, summaries: map[summaryKey]*summary{}, denied: map[string]int{}}
}

// fingerprint is a non-reversible sample of an attacker-supplied value.
func fingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:6])
}

func (b *auditBudget) add(key summaryKey, sample string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.summaries[key]
	if s == nil {
		if len(b.summaries) >= MaxSummaryKeys {
			b.overflow++
			return
		}
		s = &summary{first: now}
		b.summaries[key] = s
	}
	s.count++
	s.last = now
	if sample != "" && len(s.samples) < maxSamplesPerKey {
		for _, existing := range s.samples {
			if existing == sample {
				return
			}
		}
		s.samples = append(s.samples, sample)
	}
}

// allowDenied reports whether a denial by principal may still be an
// individual row in this window.
func (b *auditBudget) allowDenied(principal string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, ok := b.denied[principal]
	if !ok && len(b.denied) >= maxTrackedPrincipal {
		return false
	}
	b.denied[principal] = n + 1
	return n < DeniedPerPrincipal
}

// summarize records a repeated untrusted event.
func (s *Service) summarize(action, result, reason, client, sample string) {
	s.budget.add(summaryKey{action: action, result: result, reason: reason, client: ClientKey(client)}, sample, s.now())
}

// AuditDenied records an authorisation denial: individually up to the
// per-principal budget, then summarised.
func (s *Service) AuditDenied(ctx context.Context, principal, ws, action, object, reason string) error {
	if s.budget.allowDenied(principal) {
		return s.Audit(ctx, principal, ws, action, object, "denied", map[string]any{"reason": reason})
	}
	s.budget.add(summaryKey{action: action, result: "denied", reason: reason, client: "principal:" + principal}, "", s.now())
	return nil
}

// FlushAudit writes one summary row per key for the current window. On
// failure the counts are kept (bounded) and retried at the next flush.
func (s *Service) FlushAudit(ctx context.Context) error {
	b := s.budget
	b.mu.Lock()
	summaries, overflow, start := b.summaries, b.overflow, b.windowStart
	now := s.now()
	b.summaries, b.overflow, b.windowStart, b.denied = map[summaryKey]*summary{}, 0, now, map[string]int{}
	b.mu.Unlock()
	if len(summaries) == 0 && overflow == 0 {
		return nil
	}
	keys := make([]summaryKey, 0, len(summaries))
	for k := range summaries {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		for _, k := range keys {
			sm := summaries[k]
			if err := appendAudit(ctx, tx, now, "system", "", "audit.summary", k.action, k.result, map[string]any{
				"reason": k.reason, "client": k.client, "count": sm.count, "first": stamp(sm.first), "last": stamp(sm.last),
				"samples": sm.samples, "window_start": stamp(start)}); err != nil {
				return err
			}
		}
		if overflow > 0 {
			return appendAudit(ctx, tx, now, "system", "", "audit.summary", "overflow", "failure", map[string]any{
				"reason": "more distinct summary keys than the budget", "count": overflow, "window_start": stamp(start)})
		}
		return nil
	})
	if err != nil {
		b.mu.Lock()
		b.flushFailures++
		for k, sm := range summaries {
			if cur := b.summaries[k]; cur != nil {
				cur.count += sm.count
			} else if len(b.summaries) < MaxSummaryKeys {
				b.summaries[k] = sm
			} else {
				b.overflow += sm.count
			}
		}
		b.overflow += overflow
		b.mu.Unlock()
	}
	return err
}

// AuditBudgetStats reports pending summary state (System Health).
type AuditBudgetStats struct {
	PendingKeys   int   `json:"pending_keys"`
	Overflow      int64 `json:"overflow"`
	FlushFailures int64 `json:"flush_failures"`
}

// BudgetStats returns the current audit budget counters.
func (s *Service) BudgetStats() AuditBudgetStats {
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	return AuditBudgetStats{PendingKeys: len(b.summaries), Overflow: b.overflow, FlushFailures: b.flushFailures}
}

// PruneAudit enforces retention: rows older than maxAge, or beyond maxRows,
// are removed below a new anchor that records the last pruned row's hash so
// the remaining chain still verifies. The prune itself is audited.
func (s *Service) PruneAudit(ctx context.Context, maxRows int64, maxAge time.Duration) (int64, error) {
	var pruned int64
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		var maxSeq, total int64
		if err := tx.QueryRowContext(ctx, `SELECT ifnull(max(seq), 0), count(*) FROM audit_log`).Scan(&maxSeq, &total); err != nil {
			return err
		}
		through := int64(0)
		if maxRows > 0 && total > maxRows {
			if err := tx.QueryRowContext(ctx, `SELECT seq FROM audit_log ORDER BY seq LIMIT 1 OFFSET ?`, total-maxRows-1).Scan(&through); err != nil {
				return err
			}
		}
		if maxAge > 0 {
			var byAge sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT max(seq) FROM audit_log WHERE julianday(at) < julianday(?)`, stamp(s.now().Add(-maxAge))).Scan(&byAge); err != nil {
				return err
			}
			if byAge.Valid && byAge.Int64 > through {
				through = byAge.Int64
			}
		}
		if through >= maxSeq {
			through = maxSeq - 1 // always keep the newest row as the chain head
		}
		if through <= 0 {
			return nil
		}
		var hash string
		if err := tx.QueryRowContext(ctx, `SELECT entry_hash FROM audit_log WHERE seq=?`, through).Scan(&hash); err != nil {
			return err
		}
		var anchor int64
		err := tx.QueryRowContext(ctx, `SELECT ifnull(max(through_seq), 0) FROM audit_anchors`).Scan(&anchor)
		if err != nil {
			return err
		}
		if through <= anchor {
			return nil
		}
		res := tx.QueryRowContext(ctx, `SELECT count(*) FROM audit_log WHERE seq <= ?`, through)
		if err := res.Scan(&pruned); err != nil {
			return err
		}
		if pruned == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_anchors (through_seq, entry_hash, pruned_rows, reason, created_at) VALUES (?, ?, ?, ?, ?)`,
			through, hash, pruned, "retention", stamp(s.now())); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM audit_log WHERE seq <= ?`, through); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), "system", "", "audit.prune", "audit_log", "success", map[string]any{
			"through_seq": through, "pruned_rows": pruned})
	})
	return pruned, err
}

var errChain = errors.New("audit chain broken")
