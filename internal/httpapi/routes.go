package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/collect/sched"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/snapshot"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

type listMeta struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	Count       int    `json:"count"`
	Source      string `json:"source"`
	AsOf        string `json:"as_of"`
	Limit       int    `json:"limit,omitempty"`
	NextCursor  string `json:"next_cursor,omitempty"`
}

type envelope struct {
	Data any       `json:"data"`
	Meta *listMeta `json:"meta,omitempty"`
}

func now() string { return timefmt.Format(time.Now()) }

func (s *Server) routeTable() []Route {
	out := append(s.baseRoutes(), pingRoutes(s)...)
	out = append(out, b3Routes(s)...)
	out = append(out, lifecycleRoutes(s)...)
	out = append(out, configRoutes(s)...)
	out = append(out, diagnosticsRoutes(s)...)
	out = append(out, alertRoutes(s)...)
	return append(out, importRoutes(s)...)
}

func (s *Server) baseRoutes() []Route {
	return []Route{
		{Method: "GET", Path: "/healthz", Scope: ScopePublic, Handler: s.healthz},
		{Method: "GET", Path: "/readyz", Scope: ScopePublic, Handler: s.readyz},
		{Method: "POST", Path: "/api/v2/auth/login", Scope: ScopePublic, Handler: s.login},
		{Method: "POST", Path: "/api/v2/auth/kiosk", Scope: ScopePublic, Handler: s.kioskExchange},
		{Method: "POST", Path: "/api/v2/auth/logout", Scope: ScopeSession, Handler: s.logout},
		{Method: "GET", Path: "/api/v2/auth/session", Scope: ScopeSession, Handler: s.session},
		{Method: "GET", Path: "/api/v2/workspaces", Scope: ScopeSession, Handler: s.listWorkspaces},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}", Scope: ScopeWorkspace, Action: auth.ActionWorkspaceRead, Handler: s.getWorkspace},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/devices", Scope: ScopeWorkspace, Action: auth.ActionInventoryRead, Handler: s.devices},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/devices/{device}", Scope: ScopeWorkspace, Action: auth.ActionInventoryRead, Handler: s.device},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ports", Scope: ScopeWorkspace, Action: auth.ActionInventoryRead, Handler: s.ports},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/links", Scope: ScopeWorkspace, Action: auth.ActionInventoryRead, Handler: s.links},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/bindings", Scope: ScopeWorkspace, Action: auth.ActionInventoryRead, Handler: s.bindings},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/events", Scope: ScopeWorkspace, Action: auth.ActionInventoryRead, Handler: s.events},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/identity-reviews", Scope: ScopeWorkspace, Action: auth.ActionReviewRead, Handler: s.reviews},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/identity-reviews/{id}", Scope: ScopeWorkspace, Action: auth.ActionReviewRead, Handler: s.review},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/identity-reviews/{id}/decisions", Scope: ScopeWorkspace, Action: auth.ActionReviewResolve, Handler: s.resolveReview},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/snapshot", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.snapshot},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/infra", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.infra},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/projections/bigscreen", Scope: ScopeWorkspace, Action: auth.ActionProjectionRead, Handler: s.bigscreen},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/kiosk-credentials", Scope: ScopeWorkspace, Action: auth.ActionKioskManage, Handler: s.issueKiosk},
		{Method: "DELETE", Path: "/api/v2/workspaces/{ws}/kiosk-credentials/{id}", Scope: ScopeWorkspace, Action: auth.ActionKioskManage, Handler: s.revokeKiosk},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/metrics/{template}", Scope: ScopeWorkspace, Action: auth.ActionMetricsRead, Handler: s.metrics},
		{Method: "GET", Path: "/api/v2/system/audit", Scope: ScopeInstance, Action: auth.ActionAuditRead, Handler: s.audit},
		{Method: "GET", Path: "/api/v2/system/storage", Scope: ScopeInstance, Action: auth.ActionAuditRead, Handler: s.storage},
		{Method: "GET", Path: "/api/v2/system/collection", Scope: ScopeInstance, Action: auth.ActionAuditRead, Handler: s.collectionStatus},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/collection/targets", Scope: ScopeWorkspace, Action: auth.ActionIdentityValuesRead, Handler: s.collectionTargets},
	}
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request, _ *requestContext) error {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	return nil
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request, _ *requestContext) error {
	checks := s.deps.Ready(r.Context())
	status := http.StatusOK
	overall := "ready"
	for _, v := range checks {
		if v != "ok" {
			status, overall = http.StatusServiceUnavailable, "not_ready"
		}
	}
	writeJSON(w, status, map[string]any{"status": overall, "checks": checks})
	return nil
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type sessionResponse struct {
	Principal auth.Principal `json:"principal"`
	CSRFToken string         `json:"csrf_token"`
	ExpiresAt string         `json:"expires_at"`
}

func (s *Server) login(w http.ResponseWriter, r *http.Request, _ *requestContext) error {
	var req loginRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	session, err := s.deps.Auth.Login(r.Context(), req.Username, req.Password, clientAddress(r))
	if err != nil {
		return err
	}
	s.setSessionCookie(w, session.Token, session.ExpiresAt)
	writeJSON(w, http.StatusOK, envelope{Data: sessionResponse{session.Principal, session.CSRF, session.ExpiresAt.Format(time.RFC3339)}})
	return nil
}

type kioskRequest struct {
	Token string `json:"token"`
}

func (s *Server) kioskExchange(w http.ResponseWriter, r *http.Request, _ *requestContext) error {
	var req kioskRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	session, err := s.deps.Auth.ExchangeKiosk(r.Context(), req.Token, clientAddress(r))
	if err != nil {
		return err
	}
	s.setSessionCookie(w, session.Token, session.ExpiresAt)
	writeJSON(w, http.StatusOK, envelope{Data: sessionResponse{session.Principal, session.CSRF, session.ExpiresAt.Format(time.RFC3339)}})
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if err := s.deps.Auth.Logout(r.Context(), rc.principal); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: s.deps.SecureCookies, SameSite: http.SameSiteStrictMode})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) session(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	writeJSON(w, http.StatusOK, envelope{Data: rc.principal})
	return nil
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if rc.principal.Kind == "kiosk" {
		return apperr.New(apperr.CodeForbidden, "not allowed")
	}
	list, err := s.deps.Workspaces.List(r.Context(), rc.principal.Workspaces())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: list, Meta: &listMeta{Count: len(list), Source: "sqlite", AsOf: now()}})
	return nil
}

type moduleView struct {
	Enabled  bool   `json:"enabled"`
	Status   string `json:"status"`
	Mappings int    `json:"mappings"`
	Source   string `json:"source"`
}

func (s *Server) getWorkspace(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	ws, err := s.deps.Workspaces.Get(r.Context(), rc.ws)
	if err != nil {
		return err
	}
	settings, revision, err := s.deps.Workspaces.Settings(r.Context(), rc.ws)
	if err != nil {
		return err
	}
	data := map[string]any{
		"workspace":       ws,
		"config_revision": revision,
		"event_name":      settings.EventName,
		"stage_layout":    settings.StageLayout,
		"stage_groups":    settings.StageGroups,
		"modules": map[string]moduleView{
			"remote_ob":     {settings.RemoteOB.Enabled, settings.RemoteOB.Status(), len(settings.RemoteOB.Mappings), settings.RemoteOB.Source},
			"business_vlan": {settings.BusinessVLAN.Enabled, settings.BusinessVLAN.Status(), len(settings.BusinessVLAN.Mappings), settings.BusinessVLAN.Source},
		},
	}
	writeJSON(w, http.StatusOK, envelope{Data: data})
	return nil
}

func meta(ws string, n int) *listMeta {
	return &listMeta{WorkspaceID: ws, Count: n, Source: "sqlite-inventory", AsOf: now()}
}

func (s *Server) pageMeta(ws, list, filter string, n, limit int, after string) *listMeta {
	m := meta(ws, n)
	m.Limit = limit
	m.NextCursor = s.cursors.encode(ws, list, filter, after)
	return m
}

func (s *Server) devices(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	page, err := s.pageRequest(r, rc.ws, "devices", "")
	if err != nil {
		return err
	}
	list, after, err := s.deps.Inventory.DevicesPage(r.Context(), rc.ws, page)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: s.projector(rc).devices(list), Meta: s.pageMeta(rc.ws, "devices", "", len(list), page.Limit, after)})
	return nil
}

func (s *Server) device(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	d, err := s.deps.Inventory.Device(r.Context(), rc.ws, r.PathValue("device"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: s.projector(rc).device(d)})
	return nil
}

func (s *Server) ports(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	deviceID := r.URL.Query().Get("device_id")
	if len(deviceID) > 128 {
		return apperr.New(apperr.CodeBadRequest, "device_id is too long")
	}
	page, err := s.pageRequest(r, rc.ws, "ports", deviceID)
	if err != nil {
		return err
	}
	list, after, err := s.deps.Inventory.PortsPage(r.Context(), rc.ws, deviceID, page)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: list, Meta: s.pageMeta(rc.ws, "ports", deviceID, len(list), page.Limit, after)})
	return nil
}

func (s *Server) links(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	include := r.URL.Query().Get("include_expired")
	if include != "" && include != "true" && include != "false" {
		return apperr.New(apperr.CodeBadRequest, "include_expired must be true or false")
	}
	filter := "include_expired=" + strconv.FormatBool(include == "true")
	page, err := s.pageRequest(r, rc.ws, "links", filter)
	if err != nil {
		return err
	}
	list, after, err := s.deps.Inventory.LinksPage(r.Context(), rc.ws, include == "true", page)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: list, Meta: s.pageMeta(rc.ws, "links", filter, len(list), page.Limit, after)})
	return nil
}

func (s *Server) bindings(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	page, err := s.pageRequest(r, rc.ws, "bindings", "")
	if err != nil {
		return err
	}
	list, after, err := s.deps.Inventory.BindingsPage(r.Context(), rc.ws, page)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: list, Meta: s.pageMeta(rc.ws, "bindings", "", len(list), page.Limit, after)})
	return nil
}

func (s *Server) events(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	page, err := s.pageRequest(r, rc.ws, "events", "")
	if err != nil {
		return err
	}
	list, after, err := s.deps.Inventory.EventsPage(r.Context(), rc.ws, page)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: s.projector(rc).events(list), Meta: s.pageMeta(rc.ws, "events", "", len(list), page.Limit, after)})
	return nil
}

func (s *Server) reviews(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	state := r.URL.Query().Get("state")
	switch state {
	case "", "pending", "resolved":
	default:
		return apperr.New(apperr.CodeBadRequest, "state must be pending or resolved")
	}
	page, err := s.pageRequest(r, rc.ws, "reviews", "state="+state)
	if err != nil {
		return err
	}
	list, after, err := s.deps.Inventory.ReviewsPage(r.Context(), rc.ws, state, page)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: list, Meta: s.pageMeta(rc.ws, "reviews", "state="+state, len(list), page.Limit, after)})
	return nil
}

// published returns the snapshot published by the hub; GET never computes,
// persists or creates a version (F-01).
func (s *Server) published(ws string) (*snapshot.Snapshot, error) {
	snap, err := s.deps.Snapshots.Get(ws)
	if errors.Is(err, snapshot.ErrNotReady) {
		return nil, apperr.New(apperr.CodeUnavailable, "snapshot not yet available")
	}
	return snap, err
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	snap, err := s.published(rc.ws)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: snap})
	return nil
}

// infra serves the published B2 infrastructure snapshot of the Workspace.
// The read only computes the snapshot's age (stale after the runtime's
// limit); it never queries Prometheus, SNMP or the database.
func (s *Server) infra(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Infra == nil {
		return apperr.New(apperr.CodeUnavailable, "infrastructure monitoring is not enabled")
	}
	// Management and MAC addresses are identity values (F-10).
	v, ok := s.deps.Infra.Get(rc.ws, rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws))
	if !ok {
		return apperr.New(apperr.CodeUnavailable, "infrastructure snapshot not yet available")
	}
	writeJSON(w, http.StatusOK, envelope{Data: v})
	return nil
}

// bigscreenProjection carries only fields safe for an audience-facing screen:
// no addresses, device names, serials or per-target detail.
type bigscreenProjection struct {
	WorkspaceName          string  `json:"workspace_name"`
	Version                int     `json:"version"`
	GeneratedAt            string  `json:"generated_at"`
	ExpiresAt              string  `json:"expires_at"`
	Freshness              string  `json:"freshness"`
	NetworkHealth          string  `json:"network_health"`
	LastKnownNetworkHealth string  `json:"last_known_network_health,omitempty"`
	Coverage               string  `json:"coverage"`
	InfraTotal             int     `json:"infra_total"`
	InfraUp                int     `json:"infra_up"`
	InfraDown              int     `json:"infra_down"`
	InfraUnknown           int     `json:"infra_unknown"`
	PlayersOnline          any     `json:"players_online"`
	StageLayout            string  `json:"stage_layout"`
	StageGroups            [][]int `json:"stage_groups"`
	// Language is the screen's own UI language (C11), not the viewer's.
	Language string `json:"language"`
}

func bigscreenLanguage(l string) string {
	if l == "" {
		return "zh-CN"
	}
	return l
}

// bigscreen serves the projection from the published snapshot only: the
// Workspace name is part of the published body, so no extra query (R-04).
// A stale snapshot reports network_health "unknown" (R-05).
func (s *Server) bigscreen(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	snap, err := s.published(rc.ws)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: bigscreenProjection{
		WorkspaceName: snap.WorkspaceName, Version: snap.Version, GeneratedAt: snap.GeneratedAt, ExpiresAt: snap.ExpiresAt,
		Freshness: snap.Freshness, NetworkHealth: snap.NetworkHealth, LastKnownNetworkHealth: snap.LastKnownNetworkHealth,
		Coverage: snap.Coverage.State, InfraTotal: snap.Infra.Total,
		InfraUp: snap.Infra.Up, InfraDown: snap.Infra.Down, InfraUnknown: snap.Infra.Unknown,
		PlayersOnline: snap.Players.Online, StageLayout: snap.StageLayout, StageGroups: snap.StageGroups,
		Language: bigscreenLanguage(snap.BigscreenLanguage),
	}})
	return nil
}

type kioskIssueRequest struct {
	TTLSeconds int `json:"ttl_seconds"`
}

func (s *Server) issueKiosk(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	var req kioskIssueRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	cred, err := s.deps.Auth.IssueKiosk(r.Context(), rc.principal, rc.ws, time.Duration(req.TTLSeconds)*time.Second)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, envelope{Data: cred})
	return nil
}

func (s *Server) revokeKiosk(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if err := s.deps.Auth.RevokeKiosk(r.Context(), rc.principal, rc.ws, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	page, err := s.pageRequest(r, "", "audit", "")
	if err != nil {
		return err
	}
	after := int64(0)
	if page.After != "" {
		if after, err = strconv.ParseInt(page.After, 10, 64); err != nil {
			return errCursor
		}
	}
	entries, err := s.deps.Auth.AuditEntries(r.Context(), after, page.Limit)
	if err != nil {
		return err
	}
	next := ""
	if len(entries) == page.Limit {
		next = strconv.FormatInt(entries[len(entries)-1].Seq, 10)
	}
	m := &listMeta{Count: len(entries), Source: "audit_log", AsOf: now(), Limit: page.Limit, NextCursor: s.cursors.encode("", "audit", "", next)}
	writeJSON(w, http.StatusOK, envelope{Data: entries, Meta: m})
	return nil
}

func (s *Server) storage(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	stats, err := s.deps.Store.Stats(r.Context())
	if err != nil {
		return err
	}
	wal, err := s.deps.Store.WALStatus(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: struct {
		storage.Stats
		LatestSchema int               `json:"latest_schema_version"`
		WAL          storage.WALStatus `json:"wal_maintenance"`
	}{stats, storage.LatestSchemaVersion(), wal}})
	return nil
}

// collectionStatus is the collection runtime's self-monitoring view (B1-7):
// aggregated by source and class, no per-target series. Disabled
// collection reports enabled=false, never zeros that look like data.
func (s *Server) collectionStatus(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Collection == nil {
		writeJSON(w, http.StatusOK, envelope{Data: struct {
			Enabled bool `json:"enabled"`
		}{false}})
		return nil
	}
	writeJSON(w, http.StatusOK, envelope{Data: s.deps.Collection.Status()})
	return nil
}

// collectionTargets lists the per-target task state of one Workspace. The
// targets are management addresses, so identity value rights are needed.
func (s *Server) collectionTargets(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Collection == nil {
		writeJSON(w, http.StatusOK, envelope{Data: struct {
			Enabled bool `json:"enabled"`
		}{false}})
		return nil
	}
	targets := s.deps.Collection.Targets(rc.ws)
	if targets == nil {
		targets = []sched.TargetStatus{}
	}
	writeJSON(w, http.StatusOK, envelope{Data: struct {
		Enabled bool                 `json:"enabled"`
		Targets []sched.TargetStatus `json:"targets"`
	}{true, targets}})
	return nil
}

// review returns one review with structured evidence (B0-1). Evidence
// values are identity data: the caller must also hold identity value rights.
func (s *Server) review(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if !rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws) {
		return apperr.New(apperr.CodeForbidden, "not allowed")
	}
	detail, err := s.deps.Inventory.Review(r.Context(), rc.ws, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: detail})
	return nil
}

// resolveReview applies one decision. Rights are checked again inside the
// decision transaction; a refusal there is audited like a route denial.
func (s *Server) resolveReview(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	var req inventory.ResolveRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	result, err := s.deps.Inventory.ResolveReview(r.Context(), rc.ws, r.PathValue("id"), req, s.deps.Auth.Guard(rc.principal, auth.ActionReviewResolve))
	if err != nil {
		if apperr.As(err).Code == apperr.CodeForbidden {
			s.deny(r, rc, Route{Method: r.Method, Path: "/api/v2/workspaces/{ws}/identity-reviews/{id}/decisions", Action: auth.ActionReviewResolve}, "rights changed before the decision")
		}
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: result})
	return nil
}

// metrics runs a server-defined template query (B0-4). There is no way to
// send PromQL or label matchers.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	q := r.URL.Query()
	for key := range q {
		switch key {
		case "device", "port", "start", "end", "step":
		default:
			return apperr.New(apperr.CodeBadRequest, "unknown query parameter "+key)
		}
	}
	req, err := prom.ParseRequest(r.PathValue("template"), q.Get("device"), q.Get("port"), q.Get("start"), q.Get("end"), q.Get("step"))
	if err != nil {
		return err
	}
	if s.deps.Metrics == nil {
		return apperr.New(apperr.CodeUnavailable, "metrics source not configured")
	}
	result, err := s.deps.Metrics.Query(r.Context(), rc.principal, rc.ws, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: result})
	return nil
}
