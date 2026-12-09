// Package httpapi exposes the V2.0-A read-only API. Every non-public route is
// authorised on the server for each request (SECURITY-CONTRACT.md).
package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/live"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/notify"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// SessionCookie is the session cookie name.
const SessionCookie = "monitor_session"

// CSRFHeader carries the per-session CSRF token on unsafe requests.
const CSRFHeader = "X-CSRF-Token"

const maxBodyBytes = 64 << 10

// Scope decides authentication and authorisation for a route.
type Scope int

const (
	ScopePublic    Scope = iota // no authentication
	ScopeSession                // any authenticated principal
	ScopeWorkspace              // action checked against {ws}
	ScopeInstance               // instance action (Admin)
)

// Route is one API endpoint.
type Route struct {
	Method  string
	Path    string
	Scope   Scope
	Action  auth.Action
	Handler func(w http.ResponseWriter, r *http.Request, rc *requestContext) error
	// Stream routes (SSE) are not bounded by RequestTimeout; they bound
	// each write instead and end on revocation or shutdown.
	Stream bool
}

// Deps are the services the API uses.
type Deps struct {
	// Web is the embedded frontend build (nil: API only).
	Web        fs.FS
	Store      *storage.Store
	Auth       *auth.Service
	Workspaces *workspace.Service
	Inventory  *inventory.Repository
	Snapshots  *snapshot.Hub
	// Metrics is the Prometheus query base (nil when not configured).
	Metrics        *prom.Service
	Logger         *slog.Logger
	AllowedOrigins []string
	// AllowedHosts, when set, restricts the Host header (DNS rebinding
	// protection). Empty allows any host.
	AllowedHosts []string
	// CursorKey signs pagination cursors; empty generates a per-process key.
	CursorKey      []byte
	SecureCookies  bool
	Ready          func(ctx context.Context) map[string]string
	RequestTimeout time.Duration
	// Collection is the B1 collection runtime (nil when disabled).
	Collection CollectionView
	// Infra is the B2 infrastructure runtime (nil when disabled).
	Infra InfraView
	// Ping is the B3 Ping runtime and Custom its target store (nil when
	// disabled).
	Ping    PingView
	Custom  *ping.CustomStore
	History *ping.Historian
	Players PlayersView
	// Live is the unified snapshot composer and event source (B3-7/8);
	// SSE bounds the streams.
	Live *live.Composer
	SSE  SSEOptions
	// Topology is the published view; TopologyLog its change log and
	// replay (bounded history reads).
	Topology    TopologyView
	TopologyLog TopologyLog
	// Config is the V2.0-C configuration transaction service.
	Config *wsconfig.Service
	// DHCP, IPerf and IPerfSettings are the operator diagnostics (V2.0-D
	// F01); nil disables them.
	DHCP          *dhcp.Service
	IPerf         *iperf.Runner
	IPerfSettings func(ctx context.Context, ws string) (iperf.Settings, error)
	// Notify is the alert / notification service (V2.0-E E3).
	Notify *notify.Service
	// WANHistory reads WAN line history (V2.0-D F01; nil disables it).
	WANHistory func(ctx context.Context, ws string, req infra.WANHistoryRequest, identityValues bool) (json.RawMessage, error)
	// HistoryAfterReadHook is an optional test hook invoked after
	// History.Read completes and before post-query revalidation runs.
	HistoryAfterReadHook func()
	// Now is the clock of read-time freshness (default time.Now).
	Now func() time.Time
}

// InfraView is what the API reads from the infra runtime: the published
// view only (no Prometheus, SNMP or database access on a read).
type InfraView interface {
	Get(ws string, identityValues bool) (infra.View, bool)
}

// CollectionView is what the API reads from the collection runtime.
type CollectionView interface {
	Status() collect.Status
	Targets(ws string) []sched.TargetStatus
}

// HTTPRouteStats are the bounded per-route HTTP counters and latencies.
type HTTPRouteStats struct {
	Requests  int64   `json:"requests"`
	Status2xx int64   `json:"status_2xx"`
	Status4xx int64   `json:"status_4xx"`
	Status5xx int64   `json:"status_5xx"`
	LastMs    float64 `json:"last_ms"`
	MaxMs     float64 `json:"max_ms"`
	// P50/P95/P99 are the upper bounds of fixed latency buckets
	// (latencyBounds; streams excluded), null before any request.
	P50Ms *float64 `json:"p50_ms"`
	P95Ms *float64 `json:"p95_ms"`
	P99Ms *float64 `json:"p99_ms"`
}

// latencyBounds are the bucket upper bounds of route latencies (ms); the
// last bucket is open. A percentile is the bound of the bucket holding it,
// so it never understates the latency by more than one bucket.
var latencyBounds = []float64{0.5, 1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000}

type latencyHist struct {
	buckets [16]atomic.Int64
	count   atomic.Int64
}

func (h *latencyHist) add(ms float64) {
	i := len(latencyBounds)
	for j, b := range latencyBounds {
		if ms <= b {
			i = j
			break
		}
	}
	h.buckets[i].Add(1)
	h.count.Add(1)
}

// percentiles returns the bucket bounds of p50/p95/p99 (the open bucket
// reports the observed maximum).
func (h *latencyHist) percentiles(maxMs float64) (p50, p95, p99 *float64) {
	n := h.count.Load()
	if n == 0 {
		return nil, nil, nil
	}
	var counts [16]int64
	for i := range counts {
		counts[i] = h.buckets[i].Load()
	}
	at := func(q float64) *float64 {
		rank := int64(q*float64(n) + 0.999999)
		var acc int64
		for i, c := range counts {
			acc += c
			if acc >= rank {
				v := maxMs
				if i < len(latencyBounds) && latencyBounds[i] < maxMs {
					v = latencyBounds[i]
				}
				return &v
			}
		}
		v := maxMs
		return &v
	}
	return at(0.5), at(0.95), at(0.99)
}

// HTTPStats are the process-wide HTTP counters bounded strictly to registered routes.
type HTTPStats struct {
	Requests     int64                     `json:"requests"`
	Status2xx    int64                     `json:"status_2xx"`
	Status4xx    int64                     `json:"status_4xx"`
	Status5xx    int64                     `json:"status_5xx"`
	Unmatched404 int64                     `json:"unmatched_404"`
	Routes       map[string]HTTPRouteStats `json:"routes"`
}

type routeMetric struct {
	requests, s2xx, s4xx, s5xx, lastNs, maxNs atomic.Int64
	hist                                      latencyHist
}

type httpMetrics struct {
	routes       map[string]*routeMetric
	unmatched404 atomic.Int64
}

func (m *httpMetrics) record(key string, status int, dur time.Duration, stream bool) {
	rm := m.routes[key]
	if rm == nil {
		return
	}
	rm.requests.Add(1)
	switch {
	case status >= 200 && status < 300:
		rm.s2xx.Add(1)
	case status >= 400 && status < 500:
		rm.s4xx.Add(1)
	case status >= 500:
		rm.s5xx.Add(1)
	}
	if stream {
		return
	}
	ns := dur.Nanoseconds()
	rm.lastNs.Store(ns)
	rm.hist.add(float64(ns) / 1e6)
	for {
		cur := rm.maxNs.Load()
		if ns <= cur || rm.maxNs.CompareAndSwap(cur, ns) {
			return
		}
	}
}

// Server is the HTTP API.
type Server struct {
	deps      Deps
	routes    []Route
	mux       *http.ServeMux
	cursors   cursorCodec
	sse       sseLimiter
	httpStats httpMetrics
	trend     trendCache
}

type requestContext struct {
	id        string
	principal auth.Principal
	viaCookie bool
	ws        string
}

// New builds the API router.
func New(deps Deps) *Server {
	if deps.RequestTimeout <= 0 {
		deps.RequestTimeout = 10 * time.Second
	}
	s := &Server{deps: deps, mux: http.NewServeMux(), cursors: newCursorCodec(deps.CursorKey)}
	s.routes = s.routeTable()
	s.httpStats.routes = make(map[string]*routeMetric, len(s.routes))
	for _, route := range s.routes {
		route := route
		key := route.Method + " " + route.Path
		s.httpStats.routes[key] = &routeMetric{}
		s.mux.HandleFunc(key, func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, route) })
	}
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.serveWeb(w, r) {
			return
		}
		s.httpStats.unmatched404.Add(1)
		writeError(w, requestID(r), apperr.New(apperr.CodeNotFound, "route not found"))
	})
	return s
}

// HTTPStats returns bounded HTTP route metrics (fixed key cardinality matching Routes()).
func (s *Server) HTTPStats() HTTPStats {
	out := HTTPStats{
		Unmatched404: s.httpStats.unmatched404.Load(),
		Routes:       make(map[string]HTTPRouteStats, len(s.httpStats.routes)),
	}
	out.Requests += out.Unmatched404
	out.Status4xx += out.Unmatched404
	for k, rm := range s.httpStats.routes {
		rs := HTTPRouteStats{
			Requests:  rm.requests.Load(),
			Status2xx: rm.s2xx.Load(),
			Status4xx: rm.s4xx.Load(),
			Status5xx: rm.s5xx.Load(),
			LastMs:    float64(rm.lastNs.Load()) / 1e6,
			MaxMs:     float64(rm.maxNs.Load()) / 1e6,
		}
		rs.P50Ms, rs.P95Ms, rs.P99Ms = rm.hist.percentiles(rs.MaxMs)
		out.Requests += rs.Requests
		out.Status2xx += rs.Status2xx
		out.Status4xx += rs.Status4xx
		out.Status5xx += rs.Status5xx
		out.Routes[k] = rs
	}
	return out
}

// Routes returns the route table (used by the OpenAPI consistency test).
func (s *Server) Routes() []Route { return s.routes }

// Handler returns the root handler with security middleware.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("Cache-Control", "no-store")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, newRequestID()))
		if !s.hostAllowed(r.Host) {
			writeError(w, requestID(r), apperr.New(apperr.CodeBadRequest, "host not allowed"))
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

type requestIDKey struct{}

func newRequestID() string {
	raw := make([]byte, 8)
	rand.Read(raw)
	return hex.EncodeToString(raw)
}

func requestID(r *http.Request) string {
	id, _ := r.Context().Value(requestIDKey{}).(string)
	return id
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach Flush and write deadlines.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

var credentialQueryKeys = []string{"token", "access_token", "session", "kiosk", "password", "csrf"}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, route Route) {
	started := time.Now()
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	rc := &requestContext{id: requestID(r)}
	ctx, cancel := context.WithTimeout(r.Context(), s.deps.RequestTimeout)
	if route.Stream {
		ctx, cancel = context.WithCancel(r.Context())
	}
	defer cancel()
	r = r.WithContext(ctx)
	defer func() {
		if recovered := recover(); recovered != nil {
			s.deps.Logger.Error("handler panic", "request_id", rc.id, "route", route.Path, "panic", recovered)
			writeError(sw, rc.id, apperr.New(apperr.CodeInternal, "internal error"))
		}
		s.httpStats.record(route.Method+" "+route.Path, sw.status, time.Since(started), route.Stream)
		s.deps.Logger.Info("request", "request_id", rc.id, "method", r.Method, "route", route.Path,
			"status", sw.status, "duration_ms", time.Since(started).Milliseconds(), "principal", rc.principal.ID)
	}()
	if err := s.handle(sw, r, route, rc); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			// A timed-out or abandoned request is never reported as success
			// nor as an internal fault.
			err = apperr.Wrap(apperr.CodeUnavailable, "request timed out", err)
		}
		appErr := apperr.As(err)
		if appErr.Code == apperr.CodeInternal {
			s.deps.Logger.Error("request failed", "request_id", rc.id, "route", route.Path, "error", err.Error())
		}
		writeError(sw, rc.id, appErr)
	}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request, route Route, rc *requestContext) error {
	query := r.URL.Query()
	for _, key := range credentialQueryKeys {
		if query.Has(key) {
			return apperr.New(apperr.CodeBadRequest, "credentials must not be sent in URLs")
		}
	}
	unsafe := r.Method != http.MethodGet && r.Method != http.MethodHead
	if unsafe && !s.originAllowed(r) {
		return apperr.New(apperr.CodeForbidden, "cross-origin request rejected")
	}
	if route.Scope == ScopePublic {
		return route.Handler(w, r, rc)
	}
	principal, viaCookie, err := s.authenticate(r)
	if err != nil {
		return err
	}
	rc.principal, rc.viaCookie = principal, viaCookie
	if unsafe && viaCookie && !s.deps.Auth.CheckCSRF(r.Context(), principal.SessionID, r.Header.Get(CSRFHeader)) {
		return apperr.New(apperr.CodeForbidden, "missing or invalid CSRF token")
	}
	switch route.Scope {
	case ScopeWorkspace:
		rc.ws = r.PathValue("ws")
		if !principal.HasWorkspace(rc.ws) {
			s.deny(r, rc, route, "no binding")
			return apperr.New(apperr.CodeNotFound, "workspace not found")
		}
		if !principal.Can(route.Action, rc.ws) {
			s.deny(r, rc, route, "action not granted")
			return apperr.New(apperr.CodeForbidden, "not allowed")
		}
		wsRow, err := s.deps.Workspaces.Get(r.Context(), rc.ws)
		if err != nil {
			return err
		}
		// A deleted (tombstoned) Workspace is visible to Admins only, for
		// its preserved history; every write is refused in its transaction.
		if wsRow.Lifecycle == workspace.StateDeleted && !principal.IsAdmin() {
			return apperr.New(apperr.CodeNotFound, "workspace not found")
		}
	case ScopeInstance:
		if !principal.Can(route.Action, "") {
			s.deny(r, rc, route, "instance action not granted")
			return apperr.New(apperr.CodeForbidden, "not allowed")
		}
	}
	return route.Handler(w, r, rc)
}

// deny audits an authorisation denial within the per-principal budget
// (F-03): individual rows up to the budget, then counted summaries.
func (s *Server) deny(r *http.Request, rc *requestContext, route Route, reason string) {
	if err := s.deps.Auth.AuditDenied(r.Context(), rc.principal.ID, rc.ws, string(route.Action), route.Method+" "+route.Path, reason); err != nil {
		s.deps.Logger.Warn("denial audit failed", "request_id", rc.id, "error", err.Error())
	}
}

func (s *Server) hostAllowed(host string) bool {
	if len(s.deps.AllowedHosts) == 0 {
		return true
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	for _, allowed := range s.deps.AllowedHosts {
		if strings.EqualFold(host, allowed) {
			return true
		}
	}
	return false
}

func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Non-browser clients send no Origin; cookie writes still need CSRF.
		return r.Header.Get("Sec-Fetch-Site") == "" || r.Header.Get("Sec-Fetch-Site") == "same-origin"
	}
	if origin == "http://"+r.Host || origin == "https://"+r.Host {
		return true
	}
	for _, allowed := range s.deps.AllowedOrigins {
		if origin == allowed {
			return true
		}
	}
	return false
}

func (s *Server) authenticate(r *http.Request) (auth.Principal, bool, error) {
	if header := r.Header.Get("Authorization"); header != "" {
		token, ok := strings.CutPrefix(header, "Bearer ")
		if !ok {
			return auth.Principal{}, false, apperr.New(apperr.CodeUnauthenticated, "unsupported authorization scheme")
		}
		p, err := s.deps.Auth.Authenticate(r.Context(), strings.TrimSpace(token))
		return p, false, err
	}
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		return auth.Principal{}, false, apperr.New(apperr.CodeUnauthenticated, "authentication required")
	}
	p, err := s.deps.Auth.Authenticate(r.Context(), cookie.Value)
	return p, true, err
}

type errorBody struct {
	Error struct {
		Code      apperr.Code    `json:"code"`
		Reason    string         `json:"reason,omitempty"`
		Params    map[string]any `json:"params,omitempty"`
		Detail    any            `json:"detail,omitempty"`
		Message   string         `json:"message"`
		RequestID string         `json:"request_id"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, id string, err *apperr.Error) {
	var body errorBody
	body.Error.Code, body.Error.Message, body.Error.RequestID = err.Code, err.Message, id
	body.Error.Reason, body.Error.Params, body.Error.Detail = err.Reason, err.Params, err.Detail
	if err.Code == apperr.CodeUnauthenticated {
		w.Header().Set("WWW-Authenticate", `Bearer realm="monitor"`)
	}
	if err.Code == apperr.CodeRateLimited {
		switch sec := err.Params["retry_after_seconds"].(type) {
		case int:
			if sec > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(sec))
			}
		case int64:
			if sec > 0 {
				w.Header().Set("Retry-After", strconv.FormatInt(sec, 10))
			}
		case float64:
			if int(sec) > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int(sec)))
			}
		}
	}
	writeJSON(w, err.Status(), body)
}

func (s *Server) now() time.Time {
	if s.deps.Now != nil {
		return s.deps.Now()
	}
	return time.Now()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

func decodeJSON(r *http.Request, w http.ResponseWriter, v any) error {
	return decodeJSONLimit(r, w, v, maxBodyBytes)
}

// decodeJSONLimit is decodeJSON with an explicit body bound (configuration
// drafts are bounded by the aggregate's own limit).
func decodeJSONLimit(r *http.Request, w http.ResponseWriter, v any, limit int64) error {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return apperr.New(apperr.CodeBadRequest, "content type must be application/json")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return apperr.Wrap(apperr.CodeBadRequest, "invalid JSON body", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return apperr.New(apperr.CodeBadRequest, "body must contain a single JSON object")
	}
	return nil
}

func intQuery(r *http.Request, key string, def, min, max int) (int, error) {
	value := r.URL.Query().Get(key)
	if value == "" {
		return def, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < min || n > max {
		return 0, apperr.New(apperr.CodeBadRequest, key+" is out of range")
	}
	return n, nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: s.deps.SecureCookies, SameSite: http.SameSiteStrictMode})
}
