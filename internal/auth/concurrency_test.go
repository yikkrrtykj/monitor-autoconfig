package auth_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
)

// pausedLogins drives logins through controllable points: every attempt
// that reaches "checked" blocks until gate is closed.
type pausedLogins struct {
	reserved, checked atomic.Int64
	gate              chan struct{}
}

func pause(svc *auth.Service) *pausedLogins {
	p := &pausedLogins{gate: make(chan struct{})}
	auth.SetLoginHook(svc, func(stage string) {
		switch stage {
		case "reserved":
			p.reserved.Add(1)
		case "checked":
			p.checked.Add(1)
			<-p.gate
		}
	})
	return p
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// R-06, default configuration (HashConcurrency=4, MaxFailures=5): attempts
// in flight count against the account budget before any hashing. With four
// wrong guesses paused after their password check (holding all four hash
// slots) and a fifth reserved and waiting for a slot, a sixth guess is
// refused at once, without hashing. This is deterministic: the paused
// guesses are held on a channel, not by timing. It catches both orderings
// the review asked about: a budget that ignores attempts in flight, and a
// reservation returned before its failure is recorded.
func TestAttemptBudgetHoldsAtDefaultHashConcurrency(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 100000, HashWait: 30 * time.Second})
	user(t, svc, "frank", auth.RoleViewer, "ws-a")
	p := pause(svc)
	results := make(chan error, 6)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
			results <- err
		}()
	}
	waitUntil(t, "four paused checks and five reservations", func() bool { return p.checked.Load() == 4 && p.reserved.Load() == 5 })
	if got := auth.AccountInflight(svc, "frank"); got != 5 {
		t.Fatalf("attempts in flight: %d, want 5", got)
	}
	// Sixth guess: must not reserve, must not wait for a hash slot.
	start := time.Now()
	_, err := svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
	if !apperr.Is(err, apperr.CodeRateLimited) || p.reserved.Load() != 5 || time.Since(start) > time.Second {
		t.Fatalf("sixth guess must be refused at once by the budget: err=%v reserved=%d after %v", err, p.reserved.Load(), time.Since(start))
	}
	// Even the right password is held to the budget while five are pending.
	if _, err := svc.Login(context.Background(), "frank", "correct horse battery", "10.1.1.2"); !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("budget exhausted: %v", err)
	}
	close(p.gate)
	wg.Wait()
	close(results)
	evaluated := 0
	for err := range results {
		if apperr.Is(err, apperr.CodeUnauthenticated) {
			evaluated++
		}
	}
	if evaluated != 5 || p.checked.Load() != 5 {
		t.Fatalf("exactly MaxFailures guesses may be evaluated: %d (checked %d)", evaluated, p.checked.Load())
	}
	if _, err := svc.Login(context.Background(), "frank", "correct horse battery", "10.1.1.2"); !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("account must be locked after five failures: %v", err)
	}
	if got := auth.AccountInflight(svc, "frank"); got != 0 {
		t.Fatalf("reservations leaked: %d", got)
	}
}

// Other accounts are unaffected by one account's exhausted budget, at the
// default concurrency, all from loopback.
func TestOtherAccountsLogInWhileOneIsAttacked(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 100000})
	user(t, svc, "frank", auth.RoleViewer, "ws-a")
	for _, name := range []string{"grace", "heidi", "ivan"} {
		user(t, svc, name, auth.RoleViewer, "ws-a")
	}
	var wg sync.WaitGroup
	var okLogins atomic.Int64
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Login(context.Background(), "frank", "wrong password value", "127.0.0.1")
		}()
	}
	for _, name := range []string{"grace", "heidi", "ivan"} {
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				if _, err := svc.Login(context.Background(), name, "correct horse battery", "127.0.0.1"); err == nil {
					okLogins.Add(1)
				}
			}(name)
		}
	}
	wg.Wait()
	if okLogins.Load() != 9 {
		t.Fatalf("legitimate logins of other accounts: %d of 9", okLogins.Load())
	}
}

// Success and failure interleave on one account: a success clears recorded
// failures but in-flight attempts keep their reservation and are recorded
// afterwards; nothing leaks.
func TestSuccessAndFailureInterleave(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 100000, HashWait: 30 * time.Second})
	user(t, svc, "frank", auth.RoleViewer, "ws-a")
	p := pause(svc)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
		}()
	}
	waitUntil(t, "two paused failures", func() bool { return p.checked.Load() == 2 })
	done := make(chan error, 1)
	go func() {
		_, err := svc.Login(context.Background(), "frank", "correct horse battery", "10.1.1.2")
		done <- err
	}()
	waitUntil(t, "the success to be checked", func() bool { return p.checked.Load() == 3 })
	close(p.gate)
	wg.Wait()
	if err := <-done; err != nil {
		t.Fatalf("legitimate login: %v", err)
	}
	if got := auth.AccountInflight(svc, "frank"); got != 0 {
		t.Fatalf("reservations leaked: %d", got)
	}
	// The success cleared earlier failures; the two failures that finished
	// after it are on record, so exactly three more lock the account.
	auth.SetLoginHook(svc, nil)
	for i := 0; i < 2; i++ {
		svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
	}
	if _, err := svc.Login(context.Background(), "frank", "correct horse battery", "10.1.1.2"); err != nil {
		t.Fatalf("four failures on record must not lock: %v", err)
	}
	// That success cleared them again: five fresh failures are needed.
	for i := 0; i < 4; i++ {
		svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
	}
	if _, err := svc.Login(context.Background(), "frank", "correct horse battery", "10.1.1.2"); err != nil {
		t.Fatalf("four failures must not lock: %v", err)
	}
}

// A cancelled request waiting for a hash slot returns its reservation and
// never leaks a slot.
func TestCancelledLoginReturnsReservationAndSlot(t *testing.T) {
	svc, _, _ := guardedService(t, auth.GuardOptions{ClientBurst: 100000, HashWait: 30 * time.Second})
	user(t, svc, "frank", auth.RoleViewer, "ws-a")
	user(t, svc, "grace", auth.RoleViewer, "ws-a")
	p := pause(svc)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ { // occupy all four hash slots
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Login(context.Background(), "frank", "wrong password value", "10.1.1.1")
		}()
	}
	waitUntil(t, "all slots held", func() bool { return p.checked.Load() == 4 })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := svc.Login(ctx, "grace", "correct horse battery", "10.1.1.3")
		done <- err
	}()
	waitUntil(t, "grace reserved", func() bool { return auth.AccountInflight(svc, "grace") == 1 })
	cancel()
	if err := <-done; !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("cancelled login: %v", err)
	}
	if got := auth.AccountInflight(svc, "grace"); got != 0 {
		t.Fatalf("cancelled reservation leaked: %d", got)
	}
	close(p.gate)
	wg.Wait()
	auth.SetLoginHook(svc, nil)
	// All four slots are free again: four concurrent logins succeed.
	var ok atomic.Int64
	var wg2 sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			if _, err := svc.Login(context.Background(), "grace", "correct horse battery", "10.1.1.3"); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg2.Wait()
	if ok.Load() != 4 {
		t.Fatalf("hash slots leaked: %d of 4 logins succeeded", ok.Load())
	}
}
