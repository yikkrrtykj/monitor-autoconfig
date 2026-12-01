package auth_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

func guardedService(t *testing.T, guard auth.GuardOptions) (*auth.Service, *clock, *storage.Store) {
	t.Helper()
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	c := &clock{t: testutil.Clock(0)}
	svc, err := auth.NewService(s, auth.Options{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: 12 * time.Hour,
		KioskMaxTTL: 24 * time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 5, Lockout: 15 * time.Minute,
		PasswordIterations: 1000, Now: c.now, Guard: guard})
	if err != nil {
		t.Fatal(err)
	}
	return svc, c, s
}

func auditRows(t *testing.T, s *storage.Store) int {
	t.Helper()
	var n int
	s.Reader().QueryRow(`SELECT count(*) FROM audit_log`).Scan(&n)
	return n
}

// F-02: failures on one account (or random names) never lock other users,
// even when every request comes from 127.0.0.1.
func TestFailuresOnOneAccountNeverLockOthersOnLoopback(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 1000})
	user(t, svc, "alice", auth.RoleViewer, "ws-a")
	user(t, svc, "bobby", auth.RoleViewer, "ws-a")
	for i := 0; i < 5; i++ {
		svc.Login(ctx, "alice", "wrong password value", "127.0.0.1")
	}
	if _, err := svc.Login(ctx, "alice", "correct horse battery", "127.0.0.1"); !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("alice must be locked after 5 failures: %v", err)
	}
	for i := 0; i < 50; i++ {
		svc.Login(ctx, fmt.Sprintf("random-%03d", i), "whatever-password", "127.0.0.2")
	}
	if _, err := svc.Login(ctx, "bobby", "correct horse battery", "127.0.0.1"); err != nil {
		t.Fatalf("bobby must still log in from loopback: %v", err)
	}
	// Forged forwarding headers are not an input at all (the client address
	// is the TCP peer); a different loopback address is the same client key.
	if auth.ClientKey("127.0.0.1") != auth.ClientKey("127.9.9.9") || auth.ClientKey("::1") != "loopback" {
		t.Fatal("loopback must be one client key")
	}
}

func TestUnknownAndKnownNamesLockAlikeAndExpire(t *testing.T) {
	svc, c, _ := guardedService(t, auth.GuardOptions{ClientBurst: 1000})
	user(t, svc, "carol", auth.RoleViewer, "ws-a")
	for _, name := range []string{"carol", "nobody"} {
		for i := 0; i < 5; i++ {
			if _, err := svc.Login(ctx, name, "wrong password value", "10.0.0.1"); !apperr.Is(err, apperr.CodeUnauthenticated) {
				t.Fatalf("%s attempt %d: %v", name, i, err)
			}
		}
		if _, err := svc.Login(ctx, name, "wrong password value", "10.0.0.1"); !apperr.Is(err, apperr.CodeRateLimited) {
			t.Fatalf("%s must lock after 5 failures (no existence oracle): %v", name, err)
		}
	}
	c.advance(16 * time.Minute)
	if _, err := svc.Login(ctx, "carol", "correct horse battery", "10.0.0.1"); err != nil {
		t.Fatalf("lock must expire: %v", err)
	}
}

func TestSuccessResetsOnlyTheOwnAccount(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 1000})
	user(t, svc, "attacker", auth.RoleViewer, "ws-a")
	user(t, svc, "victim", auth.RoleViewer, "ws-a")
	for round := 0; round < 3; round++ {
		for i := 0; i < 2; i++ {
			svc.Login(ctx, "victim", "wrong password value", "10.0.0.5")
		}
		if _, err := svc.Login(ctx, "attacker", "correct horse battery", "10.0.0.5"); err != nil {
			t.Fatal(err)
		}
	}
	// 6 victim failures interleaved with attacker successes: victim is locked.
	if _, err := svc.Login(ctx, "victim", "correct horse battery", "10.0.0.5"); !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("an own successful login must not reset another account: %v", err)
	}
}

func TestClientRateLimitThrottlesWithoutLongLockout(t *testing.T) {
	svc, c, _ := guardedService(t, auth.GuardOptions{ClientBurst: 10, ClientRefill: time.Second})
	user(t, svc, "dave", auth.RoleViewer, "ws-a")
	limited := 0
	for i := 0; i < 40; i++ {
		if _, err := svc.Login(ctx, fmt.Sprintf("spray-%03d", i), "wrong password value", "198.51.100.7"); apperr.Is(err, apperr.CodeRateLimited) {
			limited++
		}
	}
	if limited < 25 {
		t.Fatalf("client burst of 10 should throttle most of 40 rapid attempts, throttled %d", limited)
	}
	// Another client is unaffected.
	if _, err := svc.Login(ctx, "dave", "correct horse battery", "198.51.100.8"); err != nil {
		t.Fatalf("a different client must not be throttled: %v", err)
	}
	// The throttled client recovers within seconds, not 15 minutes.
	c.advance(3 * time.Second)
	if _, err := svc.Login(ctx, "dave", "correct horse battery", "198.51.100.7"); err != nil {
		t.Fatalf("rate limit must recover quickly: %v", err)
	}
}

func TestGuardStateIsBoundedUnderRandomNames(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 100000, MaxUnknownNames: 128, MaxClients: 64})
	user(t, svc, "erin", auth.RoleViewer, "ws-a")
	for i := 0; i < 2000; i++ {
		svc.Login(ctx, fmt.Sprintf("rnd-%05d", i), "x-password-value", fmt.Sprintf("203.0.%d.%d", i/250, i%250))
	}
	accounts, unknown, clients := svc.GuardSizes()
	if unknown > 128 || clients > 64 || accounts > 1 {
		t.Fatalf("unbounded guard state: accounts=%d unknown=%d clients=%d", accounts, unknown, clients)
	}
	// Table pressure from random names cannot unlock or bypass a real account.
	for i := 0; i < 5; i++ {
		svc.Login(ctx, "erin", "wrong password value", "203.0.9.9")
	}
	for i := 0; i < 2000; i++ {
		svc.Login(ctx, fmt.Sprintf("flood-%05d", i), "x-password-value", "203.0.9.9")
	}
	if _, err := svc.Login(ctx, "erin", "correct horse battery", "203.0.9.10"); !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("known-account lock must survive unknown-name table pressure: %v", err)
	}
}

func TestConcurrentFailuresCountConsistently(t *testing.T) {
	// One hash slot makes the race deterministic: every guess queues behind
	// the semaphore, so without the re-check (or with the failure recorded
	// after the slot is freed) queued guesses would be evaluated after the
	// account locked.
	for round := 0; round < 20; round++ {
		svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 100000, HashConcurrency: 1, HashWait: 30 * time.Second})
		user(t, svc, "frank", auth.RoleViewer, "ws-a")
		var wg sync.WaitGroup
		results := make(chan error, 20)
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
				results <- err
			}()
		}
		wg.Wait()
		close(results)
		evaluated := 0
		for err := range results {
			if apperr.Is(err, apperr.CodeUnauthenticated) {
				evaluated++
			}
		}
		if evaluated != 5 {
			t.Fatalf("round %d: %d concurrent guesses evaluated, want exactly MaxFailures=5", round, evaluated)
		}
		if _, err := svc.Login(ctx, "frank", "correct horse battery", "10.1.1.2"); !apperr.Is(err, apperr.CodeRateLimited) {
			t.Fatalf("account must be locked: %v", err)
		}
	}
}

// F-03: untrusted repetition is summarised; critical events stay individual.
func TestUnauthenticatedFloodIsSummarisedNotStoredPerRequest(t *testing.T) {
	svc, _, s := guardedService(t, auth.GuardOptions{ClientBurst: 100000})
	before := auditRows(t, s)
	long := strings.Repeat("x", 60000)
	for i := 0; i < 3000; i++ {
		svc.Login(ctx, fmt.Sprintf("bogus-%d", i%50), "wrong password value", "127.0.0.1")
		svc.Login(ctx, long, "secret-pa55word!", "127.0.0.1") // invalid name, e.g. a password typed into the name field
		svc.ExchangeKiosk(ctx, "not-a-token", "127.0.0.1")
	}
	if got := auditRows(t, s) - before; got != 0 {
		t.Fatalf("9000 untrusted attempts wrote %d individual audit rows before the flush", got)
	}
	if err := svc.FlushAudit(ctx); err != nil {
		t.Fatal(err)
	}
	rows := auditRows(t, s) - before
	if rows == 0 || rows > auth.MaxSummaryKeys+1 {
		t.Fatalf("flush wrote %d summary rows", rows)
	}
	entries, _ := svc.AuditEntries(ctx, 0, 500)
	total := int64(0)
	for _, e := range entries {
		raw := fmt.Sprint(e.Detail) + e.Actor + e.Object
		if strings.Contains(raw, "secret-pa55word") || strings.Contains(raw, long[:100]) || strings.Contains(raw, "bogus-1") {
			t.Fatalf("attacker-supplied value stored in audit: %s", raw[:min(len(raw), 200)])
		}
		if e.Action == "audit.summary" {
			total += int64(e.Detail["count"].(float64))
		}
	}
	if total != 9000 {
		t.Fatalf("summaries account for %d of 9000 attempts", total)
	}
	if _, err := svc.VerifyAuditChain(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCriticalEventsAndDenialsStayIndividual(t *testing.T) {
	svc, _, s := guardedService(t, auth.GuardOptions{ClientBurst: 100000})
	id := user(t, svc, "gina", auth.RoleViewer, "ws-a")
	for i := 0; i < 5; i++ {
		svc.Login(ctx, "gina", "wrong password value", "10.2.2.2")
	}
	var failures, lockouts int
	s.Reader().QueryRow(`SELECT count(*) FROM audit_log WHERE action='session.login' AND result='failure' AND actor=?`, id).Scan(&failures)
	s.Reader().QueryRow(`SELECT count(*) FROM audit_log WHERE action='session.lockout' AND actor=?`, id).Scan(&lockouts)
	if failures != 5 || lockouts != 1 {
		t.Fatalf("known-account failures=%d lockouts=%d must be individual", failures, lockouts)
	}
	before := auditRows(t, s)
	for i := 0; i < 100; i++ {
		svc.AuditDenied(ctx, id, "ws-b", "inventory.read", "GET /x", "no binding")
	}
	if got := auditRows(t, s) - before; got != auth.DeniedPerPrincipal {
		t.Fatalf("denials: %d individual rows, want %d before summarising", got, auth.DeniedPerPrincipal)
	}
	svc.FlushAudit(ctx)
	var summarised int64
	s.Reader().QueryRow(`SELECT json_extract(detail, '$.count') FROM audit_log WHERE action='audit.summary' AND object='inventory.read'`).Scan(&summarised)
	if summarised != 100-auth.DeniedPerPrincipal {
		t.Fatalf("summarised denials %d", summarised)
	}
}

func TestSummaryKeysAreBoundedAndFlushFailureKeepsCounts(t *testing.T) {
	svc, _, s := guardedService(t, auth.GuardOptions{ClientBurst: 100000, MaxClients: 100000})
	for i := 0; i < 500; i++ {
		svc.Login(ctx, "bogus-name", "wrong password value", fmt.Sprintf("198.18.%d.%d", i/200, i%200))
	}
	if st := svc.BudgetStats(); st.PendingKeys != auth.MaxSummaryKeys || st.Overflow == 0 {
		t.Fatalf("summary keys must be bounded with overflow counted: %+v", st)
	}
	// Disk refuses writes: counts survive for the next flush.
	s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER block_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		return err
	})
	if err := svc.FlushAudit(ctx); err == nil {
		t.Fatal("flush failure must be reported")
	}
	if st := svc.BudgetStats(); st.FlushFailures != 1 || st.PendingKeys == 0 {
		t.Fatalf("counts lost after flush failure: %+v", st)
	}
	s.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(`DROP TRIGGER block_audit`); return err })
	if err := svc.FlushAudit(ctx); err != nil {
		t.Fatal(err)
	}
	var total int64
	s.Reader().QueryRow(`SELECT sum(json_extract(detail, '$.count')) FROM audit_log WHERE action='audit.summary'`).Scan(&total)
	if total != 500 {
		t.Fatalf("summaries account for %d of 500 attempts after recovery", total)
	}
}

func TestAuditRetentionPrunesBelowAnAnchorAndChainStillVerifies(t *testing.T) {
	svc, c, s := guardedService(t, auth.GuardOptions{})
	for i := 0; i < 50; i++ {
		svc.Audit(ctx, "actor", "", "test.event", fmt.Sprint(i), "success", nil)
		c.advance(time.Hour)
	}
	pruned, err := svc.PruneAudit(ctx, 20, 0)
	if err != nil || pruned != 30 {
		t.Fatalf("pruned %d (%v)", pruned, err)
	}
	if n, err := svc.VerifyAuditChain(ctx); err != nil || n != 21 { // 20 kept + the prune event
		t.Fatalf("chain after prune: %d %v", n, err)
	}
	// Age-based retention.
	c.advance(400 * 24 * time.Hour)
	svc.Audit(ctx, "actor", "", "test.event", "new", "success", nil)
	if _, err := svc.PruneAudit(ctx, 0, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.VerifyAuditChain(ctx); err != nil || n != 2 { // newest event + prune event
		t.Fatalf("chain after age prune: %d %v", n, err)
	}
	// Deleting above the anchor is still refused.
	raw, err := sql.Open("sqlite", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`DELETE FROM audit_log`); err == nil || !strings.Contains(err.Error(), "anchor") {
		t.Fatalf("unanchored delete accepted: %v", err)
	}
}

// R-08: audit rows written before schema 5 keep the trimmed time form (the
// log is hash-chained and never rewritten). Age-based pruning must compare
// instants, not text: "10:00:00Z" is older than a cutoff of 10:00:00.5.
func TestAuditAgePruningAcrossTimeFormats(t *testing.T) {
	svc, c, s := guardedService(t, auth.GuardOptions{})
	raw, err := sql.Open("sqlite", s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Two legacy-format rows in one second: whole second, then a fraction.
	for i, at := range []string{"2026-12-01T10:00:00Z", "2026-12-01T10:00:00.9Z"} {
		if _, err := raw.Exec(`INSERT INTO audit_log (at, actor, action, object, result, detail, prev_hash, entry_hash) VALUES (?, 'legacy', 'x', 'o', 'success', '{}', 'p', ?)`, at, fmt.Sprint("legacy-", i)); err != nil {
			t.Fatal(err)
		}
	}
	// Cutoff = now - maxAge = 10:00:00.5: only the whole-second row is older.
	c.t = time.Date(2026, 12, 1, 11, 0, 0, 500000000, time.UTC)
	svc.Audit(ctx, "actor", "", "test.event", "new", "success", nil)
	if _, err := svc.PruneAudit(ctx, 0, time.Hour); err != nil {
		t.Fatal(err)
	}
	var whole, fraction int
	raw.QueryRow(`SELECT count(*) FROM audit_log WHERE at='2026-12-01T10:00:00Z'`).Scan(&whole)
	raw.QueryRow(`SELECT count(*) FROM audit_log WHERE at='2026-12-01T10:00:00.9Z'`).Scan(&fraction)
	if whole != 0 || fraction != 1 {
		t.Fatalf("age pruning compared text, not time: whole-second row kept=%d, newer fractional row kept=%d", whole, fraction)
	}
}
