package notify

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentDispatchAndTestClaimSafely(t *testing.T) {
	h := newHarness(t, false)
	h.svc.MaxConcurrent = 3

	var active atomic.Int32
	var maxSeen atomic.Int32
	var mu sync.Mutex
	sentCards := map[string]int{}
	release := make(chan struct{})
	firstEntered := make(chan struct{})
	var once sync.Once

	tr := rtTransport(func(ctx context.Context, _ Endpoint, _ string, card map[string]any) error {
		cur := active.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		once.Do(func() { close(firstEntered) })
		<-release
		active.Add(-1)
		header := card["card"].(map[string]any)["header"].(map[string]any)["title"].(map[string]any)["content"].(string)
		body := card["card"].(map[string]any)["elements"].([]any)[0].(map[string]any)["content"].(string)
		mu.Lock()
		sentCards[header+"|"+body]++
		mu.Unlock()
		return nil
	})
	h.svc.Transport = tr

	// Queue 6 firing alerts first (at sustain threshold).
	for i := 0; i < 6; i++ {
		h.sigs = append(h.sigs, sig("core-"+string(rune('a'+i)), CategoryInfra, StatusProblem))
	}
	at := t0
	for i := 0; i < 61; i++ {
		if err := h.svc.Evaluate(context.Background(), Scope{ID: "ws1", Active: true}, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}

	// Second service sharing same DB simulates a racing worker.
	svc2 := &Service{
		Store:         h.svc.Store,
		Transport:     tr,
		Scopes:        h.svc.Scopes,
		Channel:       h.svc.Channel,
		Signals:       h.svc.Signals,
		MaxConcurrent: 3,
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if err := h.svc.Dispatch(context.Background(), at); err != nil {
			t.Errorf("dispatch 1: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := svc2.Dispatch(context.Background(), at); err != nil {
			t.Errorf("dispatch 2: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		<-firstEntered
		if _, err := h.svc.Test(context.Background(), "ws1", "admin", at); err != nil {
			t.Errorf("concurrent test: %v", err)
		}
	}()

	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='sent'`); n != 7 {
		t.Fatalf("want 7 total sent deliveries (6 firing + 1 test), got %d", n)
	}
	if maxSeen.Load() == 0 {
		t.Fatal("no concurrent transport executions recorded")
	}
	// Each distinct firing/test card must only be delivered once (test + 6 alerts = 7).
	totalPosts := 0
	for _, c := range sentCards {
		totalPosts += c
		if c != 1 {
			t.Fatalf("duplicate send detected: %v", sentCards)
		}
	}
	if totalPosts != 7 {
		t.Fatalf("total posts %d != 7", totalPosts)
	}
}

type rtTransport func(ctx context.Context, ep Endpoint, signSecret string, card map[string]any) error

func (f rtTransport) Post(ctx context.Context, ep Endpoint, signSecret string, card map[string]any) error {
	return f(ctx, ep, signSecret, card)
}

func TestLifecycleFenceSuppressesBeforeSend(t *testing.T) {
	h := newHarness(t, false)
	lc := LifecycleInfo{State: "active", Generation: 1}
	var lcMu sync.Mutex
	h.svc.Lifecycle = func(context.Context, string) (LifecycleInfo, error) {
		lcMu.Lock()
		defer lcMu.Unlock()
		return lc, nil
	}
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := t0
	for i := 0; i < 61; i++ {
		if err := h.svc.Evaluate(context.Background(), Scope{ID: "ws1", Active: true}, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	// Disable & re-enable Workspace before Dispatch runs (generation bumps 1 -> 3).
	lcMu.Lock()
	lc = LifecycleInfo{State: "active", Generation: 3}
	lcMu.Unlock()

	if err := h.svc.Dispatch(context.Background(), at); err != nil {
		t.Fatal(err)
	}
	if len(h.rec.posts) != 0 {
		t.Fatalf("stale generation delivery was sent: %d posts", len(h.rec.posts))
	}
	if h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='suppressed_lifecycle'`) != 1 {
		t.Fatal("expected suppressed_lifecycle state")
	}
	// Archived workspace also suppresses Test notifications before send.
	lcMu.Lock()
	lc = LifecycleInfo{State: "archived", Generation: 4}
	lcMu.Unlock()
	d, err := h.svc.Test(context.Background(), "ws1", "admin", at)
	if err != nil {
		t.Fatal(err)
	}
	if d.State != DeliverySuppressedLifecycle || len(h.rec.posts) != 0 {
		t.Fatalf("archived test delivery not suppressed: %+v posts=%d", d, len(h.rec.posts))
	}
}

func TestTargetFingerprintFenceSuppressesChangedWebhook(t *testing.T) {
	h := newHarness(t, false)
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := t0
	for i := 0; i < 61; i++ {
		if err := h.svc.Evaluate(context.Background(), Scope{ID: "ws1", Active: true}, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	// Rotate webhook before Dispatch executes.
	newEp, _ := ParseWebhook("rotated-token-9999")
	h.ch.Endpoint = newEp

	if err := h.svc.Dispatch(context.Background(), at); err != nil {
		t.Fatal(err)
	}
	if len(h.rec.posts) != 0 {
		t.Fatalf("sent to changed webhook: %d posts", len(h.rec.posts))
	}
	if h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='suppressed_target_changed' AND last_error='target_changed'`) != 1 {
		t.Fatal("expected suppressed_target_changed state")
	}
}

func TestAmbiguousHTTPOutcomeMarksUncertainNeverRetries(t *testing.T) {
	h := newHarness(t, false)
	sender := NewHTTPSender(50 * time.Millisecond)
	var calls int
	sender.Client.Transport = rt(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return nil, context.DeadlineExceeded
		}
		return resp(200, "invalid json"), nil
	})
	h.svc.Transport = sender

	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := h.ticks(t, t0, 62)
	// Subsequent ticks must NEVER retry an uncertain row.
	at = h.ticks(t, at, 30)
	if calls != 1 || h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='uncertain' AND last_error='timeout'`) != 1 {
		t.Fatalf("timeout uncertain: calls=%d", calls)
	}
	d, err := h.svc.Test(context.Background(), "ws1", "admin", at)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || d.State != DeliveryUncertain || d.LastError == nil || *d.LastError != "response_invalid" {
		t.Fatalf("invalid 200 uncertain: calls=%d delivery=%+v", calls, d)
	}
}

func TestPostSendDBFailureAndRecoverInFlightNeverResend(t *testing.T) {
	h := newHarness(t, false)
	h.svc.WorkerID = "worker-a"
	h.svc.LeaseDuration = 30 * time.Second
	h.svc.PersistHook = func(context.Context, string, string, string) error {
		return errors.New("simulated sqlite commit error")
	}
	h.sigs = []Signal{sig("core", CategoryInfra, StatusProblem)}
	at := t0
	for i := 0; i < 61; i++ {
		if err := h.svc.Evaluate(context.Background(), Scope{ID: "ws1", Active: true}, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	if err := h.svc.Dispatch(context.Background(), at); err == nil || !strings.Contains(err.Error(), "simulated sqlite commit error") {
		t.Fatalf("expected persist error, got %v", err)
	}
	if len(h.rec.posts) != 1 || h.svc.Stats().PersistFailures != 1 {
		t.Fatalf("posts=%d stats=%+v", len(h.rec.posts), h.svc.Stats())
	}
	// Delivery remains claimed in 'sending' while lease holds; Dispatch before lease expiry must NOT resend.
	if h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='sending' AND claimed_by='worker-a'`) != 1 {
		t.Fatal("expected delivery to remain in sending state")
	}
	h.svc.PersistHook = nil
	if err := h.svc.Dispatch(context.Background(), at.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(h.rec.posts) != 1 {
		t.Fatalf("re-sent while lease active: %d", len(h.rec.posts))
	}

	// Simulate process restart with new WorkerID -> RecoverInFlight marks it uncertain.
	restarted := &Service{Store: h.svc.Store, Transport: h.rec, WorkerID: "worker-b", Scopes: h.svc.Scopes, Channel: h.svc.Channel}
	recovered, err := restarted.RecoverInFlight(context.Background(), at.Add(12*time.Second))
	if err != nil || recovered != 1 {
		t.Fatalf("RecoverInFlight: recovered=%d err=%v", recovered, err)
	}
	if err := restarted.Dispatch(context.Background(), at.Add(15*time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(h.rec.posts) != 1 || h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='uncertain' AND last_error='interrupted_in_flight'`) != 1 {
		t.Fatalf("unexpected state after RecoverInFlight: posts=%d", len(h.rec.posts))
	}

	// Also verify lease expiry path directly on another sending row.
	if err := h.svc.Store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE notification_deliveries SET state='sending', claimed_by='worker-c', lease_until=?`,
			"2026-12-08T10:02:00.000000000Z")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Dispatch(context.Background(), at.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(h.rec.posts) != 1 || h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='uncertain'`) != 1 {
		t.Fatalf("lease expiry failed to settle uncertain without resending")
	}
}
