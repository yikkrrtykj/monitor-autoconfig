package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

// PingView is what the API reads from the Ping runtime: published views
// only (no Prometheus, DNS or database access on a read).
type PingView interface {
	Get(ws string) (*ping.View, bool)
	Config(ws string) (ping.Config, bool)
	ConfigGen(ws string) (int64, bool)
	RedactKey(ws string) []byte
	TargetClaims() map[string]map[string]bool
}

func pingRoutes(s *Server) []Route {
	return []Route{
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.pingView},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping/targets/{key}", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.pingTarget},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/ping/custom", Scope: ScopeWorkspace, Action: auth.ActionConfigWrite, Handler: s.customCreate},
		{Method: "PATCH", Path: "/api/v2/workspaces/{ws}/ping/custom/{id}", Scope: ScopeWorkspace, Action: auth.ActionConfigWrite, Handler: s.customUpdate},
		{Method: "DELETE", Path: "/api/v2/workspaces/{ws}/ping/custom/{id}", Scope: ScopeWorkspace, Action: auth.ActionConfigWrite, Handler: s.customDelete},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping/history", Scope: ScopeWorkspace, Action: auth.ActionMetricsRead, Handler: s.pingHistory},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/ping/history.csv", Scope: ScopeWorkspace, Action: auth.ActionMetricsRead, Handler: s.pingHistoryCSV},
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
// configured and currently probed targets are taken, plus other
// Workspaces' B0 device holders when available.
func (s *Server) customPolicy(ctx context.Context, rc *requestContext) (ping.PolicyFunc, error) {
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
	baseCheck := p.Check
	return func(a netip.Addr) (string, string) {
		if code, src := baseCheck(a); code != ping.PolicyOK {
			return code, src
		}
		if s.deps.History != nil && s.deps.History.Attributor != nil {
			now := s.now().UTC()
			if b, err := s.deps.History.Attributor.Resolve(ctx, rc.ws, nil, []string{a.String()}, now.Add(-time.Minute), now); err == nil {
				if !b.Active {
					return ping.PolicyReserved, "workspace_inactive"
				}
				if holders, ok := b.HoldersOf(a.String()); ok {
					for _, h := range holders {
						if h != rc.ws {
							return ping.PolicyDuplicate, "held_by_other_workspace"
						}
					}
				}
			}
		}
		return ping.PolicyOK, ""
	}, nil
}

func (s *Server) customWriteError(r *http.Request, rc *requestContext, err error) error {
	if apperr.As(err).Code == apperr.CodeForbidden {
		s.deny(r, rc, Route{Method: r.Method, Path: r.Pattern, Action: auth.ActionConfigWrite}, "rights changed before the write")
	}
	return err
}

func (s *Server) customCreate(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	check, err := s.customPolicy(r.Context(), rc)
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
	check, err := s.customPolicy(r.Context(), rc)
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

// readHistory validates the request, reads attributed history (including
// deleted/historical custom or device keys), and re-validates session,
// permissions, workspace activity, and attribution/config generation before
// sending either JSON or CSV.
func (s *Server) readHistory(r *http.Request, rc *requestContext) (ping.HistoryResult, error) {
	q := r.URL.Query()
	for key := range q {
		switch key {
		case "target", "range", "start", "end":
		default:
			return ping.HistoryResult{}, apperr.New(apperr.CodeBadRequest, "unknown query parameter "+key)
		}
	}
	if s.deps.History == nil || s.deps.Ping == nil {
		return ping.HistoryResult{}, apperr.New(apperr.CodeUnavailable, "ping history is not enabled")
	}
	req, err := ping.ParseHistory(q["target"], q.Get("range"), q.Get("start"), q.Get("end"), s.now())
	if err != nil {
		return ping.HistoryResult{}, err
	}
	identity := rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws)
	v, vOK := s.deps.Ping.Get(rc.ws)
	cfg, cfgOK := s.deps.Ping.Config(rc.ws)
	preGen, preGenOK := s.deps.Ping.ConfigGen(rc.ws)
	liveKeys := map[string]bool{}
	preAttrib := map[string]string{}

	for i, k := range req.Keys {
		if vOK {
			if real, ok := v.ResolveKey(k, identity); ok {
				req.Keys[i] = real
				liveKeys[real] = true
				preAttrib[real] = v.AttributionDigest(real)
				continue
			}
		}
		histOK, herr := s.deps.History.HasHistoricalTarget(r.Context(), rc.ws, k, req.Start, req.End)
		if herr != nil {
			return ping.HistoryResult{}, herr
		}
		if histOK {
			continue
		}
		if !vOK && !cfgOK {
			return ping.HistoryResult{}, apperr.New(apperr.CodeUnavailable, "ping view not yet available")
		}
		return ping.HistoryResult{}, apperr.New(apperr.CodeNotFound, "ping target not found")
	}
	if !vOK && !cfgOK {
		return ping.HistoryResult{}, apperr.New(apperr.CodeUnavailable, "ping view not yet available")
	}

	res, err := s.deps.History.Read(r.Context(), rc.ws, v, req, func(job string) time.Duration { return infra.JobInterval(job, cfg.Intervals) })
	if s.deps.HistoryAfterReadHook != nil {
		s.deps.HistoryAfterReadHook()
	}
	if err != nil {
		return res, err
	}

	// Post-query revalidation BEFORE emitting JSON or CSV: session, role,
	// workspace activity, config generation, and target attribution.
	if s.deps.Auth != nil {
		ok, aerr := s.deps.Auth.StillAuthorized(r.Context(), rc.principal)
		if aerr != nil {
			return ping.HistoryResult{}, apperr.New(apperr.CodeUnavailable, "auth check failed")
		}
		if !ok {
			s.deny(r, rc, Route{Method: r.Method, Path: r.Pattern, Action: auth.ActionMetricsRead}, "rights or session ended during history read")
			return ping.HistoryResult{}, apperr.New(apperr.CodeForbidden, "authorization changed during request")
		}
	}
	if s.deps.Workspaces != nil {
		ws, werr := s.deps.Workspaces.Get(r.Context(), rc.ws)
		if werr != nil {
			return ping.HistoryResult{}, werr
		}
		if ws.Status != "active" {
			return ping.HistoryResult{}, apperr.New(apperr.CodeConflict, "workspace is inactive")
		}
	}
	if preGenOK {
		curGen, curOK := s.deps.Ping.ConfigGen(rc.ws)
		if !curOK || curGen != preGen {
			return ping.HistoryResult{}, apperr.New(apperr.CodeConflict, "configuration changed during history read")
		}
	}
	if vOK {
		if v2, ok2 := s.deps.Ping.Get(rc.ws); !ok2 || v2.ConfigGeneration != preGen {
			return ping.HistoryResult{}, apperr.New(apperr.CodeConflict, "configuration changed during history read")
		} else {
			for k := range liveKeys {
				if t2, ok := v2.Target(k); !ok || t2.Scope != "ok" || v2.AttributionDigest(k) != preAttrib[k] {
					return ping.HistoryResult{}, apperr.New(apperr.CodeConflict, "target attribution changed during history read")
				}
			}
		}
	}

	if identity {
		return res, nil
	}
	redactKey := s.deps.Ping.RedactKey(rc.ws)
	if vOK && len(v.RedactKey()) > 0 {
		redactKey = v.RedactKey()
	}
	body, err := json.Marshal(res)
	if err != nil {
		return res, err
	}
	if body, err = infra.Redact(body, redactKey); err != nil {
		return res, err
	}
	var red ping.HistoryResult
	err = json.Unmarshal(body, &red)
	return red, err
}

func (s *Server) pingHistory(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	res, err := s.readHistory(r, rc)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: res})
	return nil
}

// pingHistoryCSV streams the same rows as CSV (cells that a spreadsheet
// would evaluate are neutralised).
func (s *Server) pingHistoryCSV(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	res, err := s.readHistory(r, rc)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="ping-history.csv"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if err := ping.WriteCSV(w, res); err != nil {
		s.deps.Logger.Warn("history csv aborted", "request_id", rc.id)
	}
	return nil
}
