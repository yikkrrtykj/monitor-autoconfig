package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// SSEOptions bound the event streams (config sse_*).
type SSEOptions struct {
	MaxConnections   int
	MaxPerPrincipal  int
	Heartbeat        time.Duration
	Revalidate       time.Duration
	QueueSize        int
	WriteTimeout     time.Duration
	RetryMillis      int
	MaxStreamSeconds int // 0: no limit
}

func (o SSEOptions) withDefaults() SSEOptions {
	if o.MaxConnections <= 0 {
		o.MaxConnections = 256
	}
	if o.MaxPerPrincipal <= 0 {
		o.MaxPerPrincipal = 8
	}
	if o.Heartbeat <= 0 {
		o.Heartbeat = 15 * time.Second
	}
	if o.Revalidate <= 0 {
		o.Revalidate = 5 * time.Second
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 64
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 10 * time.Second
	}
	if o.RetryMillis <= 0 {
		o.RetryMillis = 5000
	}
	return o
}

// sseLimiter counts open streams in total and per principal.
type sseLimiter struct {
	mu    sync.Mutex
	total int
	per   map[string]int
	// Counters for System Health.
	opened, rejected, revoked, resyncs, slowClosed atomic.Int64
	lastDeliveryNs, maxDeliveryNs                  atomic.Int64
}

func (l *sseLimiter) acquire(principal string, o SSEOptions) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.per == nil {
		l.per = map[string]int{}
	}
	if l.total >= o.MaxConnections || l.per[principal] >= o.MaxPerPrincipal {
		l.rejected.Add(1)
		return false
	}
	l.total++
	l.per[principal]++
	l.opened.Add(1)
	return true
}

func (l *sseLimiter) release(principal string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.per[principal]--; l.per[principal] <= 0 {
		delete(l.per, principal)
	}
}

func (l *sseLimiter) delivered(d time.Duration) {
	n := d.Nanoseconds()
	l.lastDeliveryNs.Store(n)
	for {
		m := l.maxDeliveryNs.Load()
		if n <= m || l.maxDeliveryNs.CompareAndSwap(m, n) {
			return
		}
	}
}

// SSEStats are the stream counters (System Health).
type SSEStats struct {
	Open            int      `json:"open"`
	Opened          int64    `json:"opened"`
	Rejected        int64    `json:"rejected"`
	Revoked         int64    `json:"revoked"`
	Resyncs         int64    `json:"resyncs"`
	SlowClosed      int64    `json:"slow_closed"`
	LastDeliveryMs  *float64 `json:"last_delivery_ms"`
	MaxDeliveryMs   *float64 `json:"max_delivery_ms"`
	MaxConnections  int      `json:"max_connections"`
	MaxPerPrincipal int      `json:"max_per_principal"`
}

// SSEStats returns the stream counters.
func (s *Server) SSEStats() SSEStats {
	o := s.deps.SSE.withDefaults()
	s.sse.mu.Lock()
	open := s.sse.total
	s.sse.mu.Unlock()
	st := SSEStats{Open: open, Opened: s.sse.opened.Load(), Rejected: s.sse.rejected.Load(), Revoked: s.sse.revoked.Load(),
		Resyncs: s.sse.resyncs.Load(), SlowClosed: s.sse.slowClosed.Load(), MaxConnections: o.MaxConnections, MaxPerPrincipal: o.MaxPerPrincipal}
	if s.sse.opened.Load() > 0 && s.sse.maxDeliveryNs.Load() > 0 {
		l, m := float64(s.sse.lastDeliveryNs.Load())/1e6, float64(s.sse.maxDeliveryNs.Load())/1e6
		st.LastDeliveryMs, st.MaxDeliveryMs = &l, &m
	}
	return st
}

// domainAction is the right a reader needs for a domain of the unified
// snapshot: the Kiosk sees the tournament projection only.
var domainAction = map[string]auth.Action{
	live.DomainInventory: auth.ActionSnapshotRead, live.DomainInfra: auth.ActionSnapshotRead, live.DomainPing: auth.ActionSnapshotRead,
	live.DomainPlayers: auth.ActionSnapshotRead, live.DomainTopology: auth.ActionSnapshotRead, live.DomainHealth: auth.ActionSnapshotRead,
	live.DomainTournament: auth.ActionProjectionRead,
}

func liveRoutes(s *Server) []Route {
	return []Route{
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/live", Scope: ScopeWorkspace, Action: auth.ActionProjectionRead, Handler: s.liveSnapshot},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/stream", Scope: ScopeWorkspace, Action: auth.ActionProjectionRead, Handler: s.liveStream, Stream: true},
	}
}

type liveDomain struct {
	live.DomainRef
	Expired bool            `json:"expired"`
	Body    json.RawMessage `json:"body,omitempty"`
}

type liveBody struct {
	Workspace  string                `json:"workspace_id"`
	Seq        int64                 `json:"seq"`
	EventID    string                `json:"event_id"`
	ComposedAt string                `json:"composed_at"`
	Domains    map[string]liveDomain `json:"domains"`
}

// render is the reader's view of a unified snapshot: only the domains it
// may read, bodies redacted without identity values, expiry compared with
// now (never renewed).
func (s *Server) render(u *live.Unified, rc *requestContext, only string) liveBody {
	identity := rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws)
	now := s.now()
	out := liveBody{Workspace: u.Workspace, Seq: u.Seq, EventID: u.EventID, ComposedAt: u.ComposedAt, Domains: map[string]liveDomain{}}
	for _, d := range live.AllDomains {
		if only != "" && d != only || !rc.principal.Can(domainAction[d], rc.ws) {
			continue
		}
		ld := liveDomain{DomainRef: u.Domains[d]}
		if st, ok := u.State(d); ok {
			ld.Expired = !now.Before(st.ValidUntil)
			ld.Body = st.Redacted
			if identity {
				ld.Body = st.Full
			}
		}
		out.Domains[d] = ld
	}
	return out
}

func (s *Server) liveSnapshot(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Live == nil {
		return apperr.New(apperr.CodeUnavailable, "live snapshot is not enabled")
	}
	u, ok := s.deps.Live.Get(rc.ws)
	if !ok {
		return apperr.New(apperr.CodeUnavailable, "live snapshot not yet available")
	}
	writeJSON(w, http.StatusOK, envelope{Data: s.render(u, rc, "")})
	return nil
}

// sseWriter writes events with a per-write deadline (a slow client is
// closed, never allowed to hold the composer or a goroutine forever).
type sseWriter struct {
	w   io.Writer
	rc  *http.ResponseController
	max time.Duration
}

func (sw sseWriter) send(id, event string, data any) error {
	_ = sw.rc.SetWriteDeadline(time.Now().Add(sw.max))
	var b []byte
	if data != nil {
		var err error
		if b, err = json.Marshal(data); err != nil {
			return err
		}
	}
	msg := ""
	if id != "" {
		msg += "id: " + id + "\n"
	}
	if event != "" {
		msg += "event: " + event + "\n"
	}
	if b != nil {
		msg += "data: " + string(b) + "\n"
	}
	if _, err := io.WriteString(sw.w, msg+"\n"); err != nil {
		return err
	}
	return sw.rc.Flush()
}

func (sw sseWriter) comment(text string) error {
	_ = sw.rc.SetWriteDeadline(time.Now().Add(sw.max))
	if _, err := io.WriteString(sw.w, ": "+text+"\n\n"); err != nil {
		return err
	}
	return sw.rc.Flush()
}

// liveStream streams the unified snapshot of a Workspace (SSE). Credentials
// come only from the session cookie or Authorization header, never the
// URL; the session and rights are revalidated every interval and a
// revocation ends the stream. Event ids are "<epoch>-<n>", monotonic per
// Workspace; Last-Event-ID replays the coalesced domain changes kept in
// the bounded ring, otherwise a resync event and a full snapshot are sent.
func (s *Server) liveStream(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Live == nil {
		return apperr.New(apperr.CodeUnavailable, "live events are not enabled")
	}
	if r.URL.RawQuery != "" {
		return apperr.New(apperr.CodeBadRequest, "the event stream takes no query parameters")
	}
	o := s.deps.SSE.withDefaults()
	if !s.sse.acquire(rc.principal.ID, o) {
		return apperr.New(apperr.CodeRateLimited, "too many event streams")
	}
	defer s.sse.release(rc.principal.ID)
	sub, upTo, err := s.deps.Live.Subscribe(rc.ws, o.QueueSize)
	if err != nil {
		return apperr.New(apperr.CodeUnavailable, "live events not yet available")
	}
	defer s.deps.Live.Unsubscribe(sub)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	sw := sseWriter{w: w, rc: http.NewResponseController(w), max: o.WriteTimeout}
	ctx := r.Context()
	if _, err := io.WriteString(w, fmt.Sprintf("retry: %d\n\n", o.RetryMillis)); err != nil {
		return nil
	}
	lastSent := upTo
	sendDomain := func(n uint64, domain string, at time.Time) error {
		if !rc.principal.Can(domainAction[domain], rc.ws) {
			return nil
		}
		u, ok := s.deps.Live.Get(rc.ws)
		if !ok {
			return nil
		}
		body := s.render(u, rc, domain)
		err := sw.send(s.deps.Live.FormatID(n), "domain", map[string]any{"domain": domain, "seq": u.Seq, "state": body.Domains[domain]})
		if err == nil && !at.IsZero() {
			s.sse.delivered(time.Since(at))
		}
		return err
	}
	snapshot := func(event string) error {
		u, ok := s.deps.Live.Get(rc.ws)
		if !ok {
			return sw.send("", event, map[string]any{"available": false})
		}
		return sw.send(u.EventID, event, s.render(u, rc, ""))
	}
	replayed := false
	if lei := r.Header.Get("Last-Event-ID"); lei != "" {
		if n, ok := s.deps.Live.ParseID(lei); ok {
			if evs, ok := s.deps.Live.Replay(rc.ws, n, upTo); ok {
				replayed = true
				for _, e := range evs {
					if err := sendDomain(e.N, e.Domain, time.Time{}); err != nil {
						return nil
					}
				}
			}
		}
		if !replayed {
			s.sse.resyncs.Add(1)
			if err := sw.send("", "resync", map[string]string{"reason": "last_event_id_not_replayable"}); err != nil {
				return nil
			}
		}
	}
	if !replayed {
		if err := snapshot("snapshot"); err != nil {
			return nil
		}
	}
	hb := time.NewTicker(o.Heartbeat)
	defer hb.Stop()
	rv := time.NewTicker(o.Revalidate)
	defer rv.Stop()
	var deadline <-chan time.Time
	if o.MaxStreamSeconds > 0 {
		t := time.NewTimer(time.Duration(o.MaxStreamSeconds) * time.Second)
		defer t.Stop()
		deadline = t.C
	}
	for {
		if sub.Overflowed() {
			// The queue overflowed: the client is too slow for the change
			// rate. Resync it from the current snapshot.
			s.sse.resyncs.Add(1)
			for len(sub.C) > 0 {
				<-sub.C
			}
			if err := sw.send("", "resync", map[string]string{"reason": "queue_overflow"}); err != nil {
				s.sse.slowClosed.Add(1)
				return nil
			}
			if err := snapshot("snapshot"); err != nil {
				s.sse.slowClosed.Add(1)
				return nil
			}
			if u, ok := s.deps.Live.Get(rc.ws); ok {
				if n, ok := s.deps.Live.ParseID(u.EventID); ok {
					lastSent = n
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-sub.Done():
			_ = sw.send("", "close", map[string]string{"reason": "server_stopping_or_workspace_removed"})
			return nil
		case <-deadline:
			return nil
		case e := <-sub.C:
			if e.N <= lastSent {
				continue
			}
			if err := sendDomain(e.N, e.Domain, e.At); err != nil {
				s.sse.slowClosed.Add(1)
				return nil
			}
			lastSent = e.N
		case <-hb.C:
			if err := sw.comment("keep-alive " + timefmt.Format(s.now())); err != nil {
				return nil
			}
		case <-rv.C:
			ok, err := s.deps.Auth.StillAuthorized(ctx, rc.principal)
			if err == nil && ok {
				_, err = s.deps.Workspaces.Get(ctx, rc.ws)
			}
			if err != nil || !ok {
				s.sse.revoked.Add(1)
				_ = sw.send("", "revoked", map[string]string{"reason": "session_or_rights_changed"})
				return nil
			}
		}
	}
}
