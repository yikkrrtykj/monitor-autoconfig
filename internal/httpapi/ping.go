package httpapi

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

// PingView is what the API reads from the Ping runtime: published views
// only (no Prometheus, DNS or database access on a read).
type PingView interface {
	Get(ws string) (*ping.View, bool)
	Config(ws string) (ping.Config, bool)
}

func pingRoutes(s *Server) []Route {
	return []Route{
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.pingView},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping/targets/{key}", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.pingTarget},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/ping/custom", Scope: ScopeWorkspace, Action: auth.ActionConfigWrite, Handler: s.customCreate},
		{Method: "PATCH", Path: "/api/v2/workspaces/{ws}/ping/custom/{id}", Scope: ScopeWorkspace, Action: auth.ActionConfigWrite, Handler: s.customUpdate},
		{Method: "DELETE", Path: "/api/v2/workspaces/{ws}/ping/custom/{id}", Scope: ScopeWorkspace, Action: auth.ActionConfigWrite, Handler: s.customDelete},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping/custom/{id}/resolutions", Scope: ScopeWorkspace, Action: auth.ActionIdentityValuesRead, Handler: s.customHistory},
	}
}

func (s *Server) pingPublished(rc *requestContext) (*ping.View, error) {
	if s.deps.Ping == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "ping monitoring is not enabled")
	}
	v, ok := s.deps.Ping.Get(rc.ws)
	if !ok {
		return nil, apperr.New(apperr.CodeUnavailable, "ping view not yet available")
	}
	return v, nil
}

// writeView writes a published body with its read-time freshness: the
// validity is fixed at publication, a read only compares it with now.
func writeView(w http.ResponseWriter, body json.RawMessage, expired bool) {
	writeJSON(w, http.StatusOK, struct {
		Data    json.RawMessage `json:"data"`
		Expired bool            `json:"expired"`
	}{body, expired})
}

func (s *Server) pingView(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	v, err := s.pingPublished(rc)
	if err != nil {
		return err
	}
	writeView(w, v.Body(rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws)), v.Expired(s.now()))
	return nil
}

func (s *Server) pingTarget(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	v, err := s.pingPublished(rc)
	if err != nil {
		return err
	}
	body, ok := v.TargetBody(r.PathValue("key"), rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws))
	if !ok {
		return apperr.New(apperr.CodeNotFound, "ping target not found")
	}
	writeView(w, body, v.Expired(s.now()))
	return nil
}

// customPolicy is the address policy of a write: the Workspace's
// configured and currently probed targets are taken.
func (s *Server) customPolicy(rc *requestContext) (ping.PolicyFunc, error) {
	if s.deps.Ping == nil || s.deps.Custom == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "custom ping is not enabled")
	}
	cfg, ok := s.deps.Ping.Config(rc.ws)
	if !ok || !cfg.Custom.Enabled {
		return nil, apperr.New(apperr.CodeUnavailable, "custom ping is not enabled for this workspace")
	}
	p := ping.AddressPolicy{Allowed: cfg.Custom.AllowedCIDRs, Reserved: cfg.Custom.ReservedCIDRs, Taken: map[netip.Addr]string{}}
	for _, t := range cfg.Targets {
		if a, err := netip.ParseAddr(t.Address); err == nil {
			p.Taken[a] = t.Job
		}
	}
	if v, ok := s.deps.Ping.Get(rc.ws); ok {
		for _, t := range v.Targets {
			if t.Origin == ping.OriginCustom {
				continue // custom duplicates are caught by the store's unique identity
			}
			if a, err := netip.ParseAddr(t.Address); err == nil {
				p.Taken[a] = t.Job
			}
		}
	}
	return p.Check, nil
}

func (s *Server) customWriteError(r *http.Request, rc *requestContext, err error) error {
	if apperr.As(err).Code == apperr.CodeForbidden {
		s.deny(r, rc, Route{Method: r.Method, Path: r.Pattern, Action: auth.ActionConfigWrite}, "rights changed before the write")
	}
	return err
}

func (s *Server) customCreate(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	check, err := s.customPolicy(rc)
	if err != nil {
		return err
	}
	var req ping.CustomChange
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	t, err := s.deps.Custom.Create(r.Context(), s.deps.Auth.Guard(rc.principal, auth.ActionConfigWrite), rc.ws, req, check)
	if err != nil {
		return s.customWriteError(r, rc, err)
	}
	writeJSON(w, http.StatusCreated, envelope{Data: t})
	return nil
}

type customUpdateRequest struct {
	ExpectedRevision int64             `json:"expected_revision"`
	Change           ping.CustomChange `json:"change"`
}

func (s *Server) customUpdate(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	check, err := s.customPolicy(rc)
	if err != nil {
		return err
	}
	var req customUpdateRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !ping.ValidCustomID(id) || req.ExpectedRevision < 1 {
		return apperr.New(apperr.CodeBadRequest, "invalid id or expected_revision")
	}
	t, err := s.deps.Custom.Update(r.Context(), s.deps.Auth.Guard(rc.principal, auth.ActionConfigWrite), rc.ws, id, req.ExpectedRevision, req.Change, check)
	if err != nil {
		return s.customWriteError(r, rc, err)
	}
	writeJSON(w, http.StatusOK, envelope{Data: t})
	return nil
}

func (s *Server) customDelete(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Custom == nil {
		return apperr.New(apperr.CodeUnavailable, "custom ping is not enabled")
	}
	id := r.PathValue("id")
	rev, err := strconv.ParseInt(r.URL.Query().Get("expected_revision"), 10, 64)
	if !ping.ValidCustomID(id) || err != nil || rev < 1 {
		return apperr.New(apperr.CodeBadRequest, "invalid id or expected_revision")
	}
	if err := s.deps.Custom.Delete(r.Context(), s.deps.Auth.Guard(rc.principal, auth.ActionConfigWrite), rc.ws, id, rev); err != nil {
		return s.customWriteError(r, rc, err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// customHistory pages the resolution windows of one target (addresses:
// identity values only).
func (s *Server) customHistory(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.Custom == nil {
		return apperr.New(apperr.CodeUnavailable, "custom ping is not enabled")
	}
	id := r.PathValue("id")
	var after int64
	if c := r.URL.Query().Get("after_generation"); c != "" {
		v, err := strconv.ParseInt(c, 10, 64)
		if err != nil || v < 0 {
			return apperr.New(apperr.CodeBadRequest, "invalid after_generation")
		}
		after = v
	}
	if !ping.ValidCustomID(id) {
		return apperr.New(apperr.CodeBadRequest, "invalid id")
	}
	segs, more, err := s.deps.Custom.History(r.Context(), rc.ws, id, after)
	if err != nil {
		return err
	}
	if segs == nil {
		segs = []ping.Segment{}
	}
	writeJSON(w, http.StatusOK, envelope{Data: map[string]any{"windows": segs, "more": more}})
	return nil
}
