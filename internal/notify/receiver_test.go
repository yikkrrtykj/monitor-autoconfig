package notify

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// receiver is a controllable HTTPS endpoint standing in for Feishu. It counts
// the requests whose body it fully received, so a test can tell apart send
// attempts (delivery attempts column) from what the far end actually got.
type receiver struct {
	srv      *httptest.Server
	received atomic.Int32
	mode     atomic.Value // func(n int32, w http.ResponseWriter)
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{}
	r.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return
		}
		n := r.received.Add(1)
		r.mode.Load().(func(int32, http.ResponseWriter))(n, w)
	}))
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) set(f func(n int32, w http.ResponseWriter)) { r.mode.Store(f) }

// sender returns the production HTTPSender whose connections are dialled to
// the local receiver; host checks, no-redirect and signing stay unchanged.
func (r *receiver) sender(timeout time.Duration) *HTTPSender {
	s := NewHTTPSender(timeout)
	pool := x509.NewCertPool()
	pool.AddCert(r.srv.Certificate())
	tr := s.Client.Transport.(*http.Transport).Clone()
	addr := r.srv.Listener.Addr().String()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig.RootCAs = pool
	tr.TLSClientConfig.ServerName = "example.com" // httptest certificate name
	s.Client.Transport = tr
	return s
}

func okBody(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"code":0}`) }

func TestRealReceiverFaultInjection(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name         string
		mode         func(n int32, w http.ResponseWriter)
		stop         bool // receiver is down before the send (dial refused)
		want         string
		wantCode     string
		wantReceived int32 // after the first attempt
		finalState   string
		finalRecv    int32 // after further dispatch ticks
	}{
		{name: "accepted", mode: func(_ int32, w http.ResponseWriter) { okBody(w) },
			want: DeliverySent, wantReceived: 1, finalState: DeliverySent, finalRecv: 1},
		{name: "reset after the body was received", mode: func(_ int32, w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, want: DeliveryUncertain, wantCode: "transport_ambiguous", wantReceived: 1, finalState: DeliveryUncertain, finalRecv: 1},
		{name: "slow reply past the send timeout", mode: func(_ int32, w http.ResponseWriter) {
			time.Sleep(400 * time.Millisecond)
			okBody(w)
		}, want: DeliveryUncertain, wantCode: "timeout", wantReceived: 1, finalState: DeliveryUncertain, finalRecv: 1},
		{name: "gateway 502 is ambiguous", mode: func(_ int32, w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
			want: DeliveryUncertain, wantCode: "http_502", wantReceived: 1, finalState: DeliveryUncertain, finalRecv: 1},
		{name: "503 back-pressure then accepted", mode: func(n int32, w http.ResponseWriter) {
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			okBody(w)
		}, want: DeliveryPending, wantCode: "http_503", wantReceived: 1, finalState: DeliverySent, finalRecv: 2},
		{name: "redirect is refused, never followed", mode: func(_ int32, w http.ResponseWriter) {
			w.Header().Set("Location", "https://evil.example/hook")
			w.WriteHeader(http.StatusFound)
		}, want: DeliveryFailed, wantCode: "redirect_refused", wantReceived: 1, finalState: DeliveryFailed, finalRecv: 1},
		{name: "receiver down: dial refused before sending", stop: true,
			want: DeliveryPending, wantCode: "connect", wantReceived: 0, finalState: DeliveryPending, finalRecv: 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, false)
			rc := newReceiver(t)
			if c.mode != nil {
				rc.set(c.mode)
			}
			h.svc.Transport = rc.sender(150 * time.Millisecond)
			if c.stop {
				rc.srv.Close()
			}
			d, err := h.svc.Test(ctx, "ws1", "admin", t0)
			if err != nil {
				t.Fatal(err)
			}
			if d.State != c.want || d.Attempts != 1 || rc.received.Load() != c.wantReceived {
				t.Fatalf("first attempt: state=%s attempts=%d received=%d", d.State, d.Attempts, rc.received.Load())
			}
			if c.wantCode != "" && (d.LastError == nil || *d.LastError != c.wantCode) {
				t.Fatalf("last_error=%v want %s", d.LastError, c.wantCode)
			}
			// Further dispatch rounds: an uncertain or failed row is never
			// sent again; a provably unsent one is retried with backoff.
			at := t0
			for i := 0; i < 20; i++ {
				at = at.Add(time.Second)
				_ = h.svc.Dispatch(ctx, at)
			}
			if c.stop {
				return // nothing listens any more; the row stays pending for a later retry
			}
			var state string
			if err := h.db.QueryRow(`SELECT state FROM notification_deliveries WHERE id=?`, d.ID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if state != c.finalState || rc.received.Load() != c.finalRecv {
				t.Fatalf("after dispatch: state=%s received=%d want %s/%d", state, rc.received.Load(), c.finalState, c.finalRecv)
			}
		})
	}
}

// Concurrent Test and Dispatch against the real receiver: every delivery is
// received at most once although both paths run at the same time.
func TestRealReceiverConcurrentDispatchAndTestSingleExecutor(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, false)
	rc := newReceiver(t)
	rc.set(func(_ int32, w http.ResponseWriter) {
		time.Sleep(20 * time.Millisecond)
		okBody(w)
	})
	h.svc.Transport = rc.sender(2 * time.Second)
	h.svc.MaxConcurrent = 4
	for i := 0; i < 8; i++ {
		h.sigs = append(h.sigs, sig("core-"+string(rune('a'+i)), CategoryInfra, StatusProblem))
	}
	// Evaluate only (no dispatch) until the firing rows are pending.
	at := t0
	for i := 0; i < 62; i++ {
		if err := h.svc.Evaluate(ctx, Scope{ID: "ws1", Active: true}, at); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Second)
	}
	pending := h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='pending'`)
	if pending != 8 {
		t.Fatalf("pending=%d", pending)
	}
	svc2 := &Service{Store: h.svc.Store, Transport: rc.sender(2 * time.Second), RetryBase: time.Second, MaxConcurrent: 4,
		Scopes: h.svc.Scopes, Channel: h.svc.Channel, Signals: h.svc.Signals}
	done := make(chan struct{}, 4)
	for _, s := range []*Service{h.svc, svc2, h.svc, svc2} {
		go func(s *Service) {
			_ = s.Dispatch(ctx, at)
			done <- struct{}{}
		}(s)
	}
	tests := make(chan Delivery, 3)
	for i := 0; i < 3; i++ {
		go func() {
			d, _ := h.svc.Test(ctx, "ws1", "admin", at)
			tests <- d
		}()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	for i := 0; i < 3; i++ {
		if d := <-tests; d.State != DeliverySent {
			t.Fatalf("test delivery %s", d.State)
		}
	}
	if got := rc.received.Load(); got != 8+3 {
		t.Fatalf("receiver got %d requests for 11 deliveries", got)
	}
	if n := h.count(t, `SELECT count(*) FROM notification_deliveries WHERE state='sent' AND attempts=1`); n != 11 {
		t.Fatalf("sent once rows=%d", n)
	}
}
