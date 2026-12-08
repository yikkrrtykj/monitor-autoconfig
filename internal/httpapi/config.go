package httpapi

import (
	"net/http"
	"strconv"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// configRoutes are the V2.0-C C2-C4 configuration transaction endpoints.
// Every route needs workspace.config.write (Operator / Admin): the
// configuration names addresses and integration endpoints, and secrets are
// always redacted. Writes are accepted while the Workspace is active or
// disabled (a disabled Workspace is configured before it is enabled);
// archived, template and deleted Workspaces are read-only.
func configRoutes(s *Server) []Route {
	w := auth.ActionConfigWrite
	p := "/api/v2/workspaces/{ws}/config"
	return []Route{
		{Method: "GET", Path: p, Scope: ScopeWorkspace, Action: w, Handler: s.configActive},
		{Method: "GET", Path: p + "/revisions", Scope: ScopeWorkspace, Action: w, Handler: s.configRevisions},
		{Method: "GET", Path: p + "/revisions/{rev}", Scope: ScopeWorkspace, Action: w, Handler: s.configRevision},
		{Method: "POST", Path: p + "/revisions/{rev}/restore", Scope: ScopeWorkspace, Action: w, Handler: s.configRestore},
		{Method: "GET", Path: p + "/drafts", Scope: ScopeWorkspace, Action: w, Handler: s.configDrafts},
		{Method: "POST", Path: p + "/drafts", Scope: ScopeWorkspace, Action: w, Handler: s.configSaveDraft},
		{Method: "GET", Path: p + "/drafts/{id}", Scope: ScopeWorkspace, Action: w, Handler: s.configDraft},
		{Method: "PUT", Path: p + "/drafts/{id}", Scope: ScopeWorkspace, Action: w, Handler: s.configSaveDraft},
		{Method: "DELETE", Path: p + "/drafts/{id}", Scope: ScopeWorkspace, Action: w, Handler: s.configDeleteDraft},
		{Method: "GET", Path: p + "/drafts/{id}/diff", Scope: ScopeWorkspace, Action: w, Handler: s.configDiff},
		{Method: "POST", Path: p + "/drafts/{id}/preflight", Scope: ScopeWorkspace, Action: w, Handler: s.configPreflight},
		{Method: "POST", Path: p + "/apply", Scope: ScopeWorkspace, Action: w, Handler: s.configApply},
		{Method: "GET", Path: p + "/operations", Scope: ScopeWorkspace, Action: w, Handler: s.configOperations},
		{Method: "GET", Path: p + "/operations/{id}", Scope: ScopeWorkspace, Action: w, Handler: s.configOperation},
		{Method: "POST", Path: p + "/operations/{id}/recheck", Scope: ScopeWorkspace, Action: w, Handler: s.configRecheck},
		{Method: "GET", Path: p + "/runtime", Scope: ScopeWorkspace, Action: w, Handler: s.configRuntime},
	}
}

func (s *Server) configSvc() (*wsconfig.Service, error) {
	if s.deps.Config == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "configuration service not configured")
	}
	return s.deps.Config, nil
}

func (s *Server) configGuard(rc *requestContext) auth.TxGuard {
	return s.deps.Auth.Guard(rc.principal, auth.ActionConfigWrite).WithStates(workspace.StateActive, workspace.StateDisabled)
}

func (s *Server) configActive(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	a, rev, err := svc.Active(r.Context(), rc.ws)
	if err != nil {
		return err
	}
	runtime, err := svc.RuntimeRevisions(r.Context(), rc.ws)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: map[string]any{"revision": rev, "config": a, "runtime": runtime,
		"modules": map[string]any{"remote_ob": a.RemoteOB.Status(), "business_vlan": a.BusinessVLAN.Status()}}})
	return nil
}

func (s *Server) configRevisions(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	limit, err := intQuery(r, "limit", 50, 1, 200)
	if err != nil {
		return err
	}
	revs, err := svc.Revisions(r.Context(), rc.ws, limit)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: revs})
	return nil
}

func revParam(r *http.Request) (int, error) {
	n, err := strconv.Atoi(r.PathValue("rev"))
	if err != nil || n < 1 {
		return 0, apperr.New(apperr.CodeBadRequest, "revision must be a positive integer")
	}
	return n, nil
}

func (s *Server) configRevision(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	n, err := revParam(r)
	if err != nil {
		return err
	}
	a, rev, err := svc.RevisionBody(r.Context(), rc.ws, n)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: map[string]any{"revision": rev, "config": a}})
	return nil
}

func (s *Server) configRestore(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	n, err := revParam(r)
	if err != nil {
		return err
	}
	d, err := svc.RestoreDraft(r.Context(), s.configGuard(rc), rc.ws, n)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, envelope{Data: d})
	return nil
}

func (s *Server) configDrafts(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	list, err := svc.Drafts(r.Context(), rc.ws, s.configGuard(rc).Actor())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: list})
	return nil
}

func (s *Server) configDraft(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	d, err := svc.GetDraft(r.Context(), rc.ws, r.PathValue("id"), s.configGuard(rc).Actor())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: d})
	return nil
}

func (s *Server) configSaveDraft(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	var req wsconfig.SaveDraftRequest
	if err := decodeJSONLimit(r, w, &req, wsconfig.MaxBytes+(64<<10)); err != nil {
		return err
	}
	status := http.StatusCreated
	if id := r.PathValue("id"); id != "" {
		req.ID, status = id, http.StatusOK
	} else if req.ID != "" {
		return apperr.New(apperr.CodeBadRequest, "a new draft has no id")
	}
	d, err := svc.SaveDraft(r.Context(), s.configGuard(rc), rc.ws, req)
	if err != nil {
		return err
	}
	writeJSON(w, status, envelope{Data: d})
	return nil
}

func (s *Server) configDeleteDraft(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	if err := svc.DeleteDraft(r.Context(), s.configGuard(rc), rc.ws, r.PathValue("id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) configDiff(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	d, err := svc.DraftDiff(r.Context(), rc.ws, r.PathValue("id"), s.configGuard(rc).Actor())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: d})
	return nil
}

func (s *Server) configPreflight(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	rec, err := svc.RunPreflight(r.Context(), s.configGuard(rc), rc.ws, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: rec})
	return nil
}

func (s *Server) configApply(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	var req wsconfig.ApplyRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	op, repeated, err := svc.Apply(r.Context(), s.configGuard(rc), rc.ws, req)
	if err != nil {
		return err
	}
	// 202: the commit is durable; runtime load and verification follow.
	// A repeated request returns the recorded operation.
	writeJSON(w, http.StatusAccepted, envelope{Data: map[string]any{"operation": op, "repeated": repeated}})
	return nil
}

func (s *Server) configOperations(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	limit, err := intQuery(r, "limit", 20, 1, 100)
	if err != nil {
		return err
	}
	ops, err := svc.Operations(r.Context(), rc.ws, limit)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: ops})
	return nil
}

func (s *Server) configOperation(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	op, err := svc.GetOperation(r.Context(), rc.ws, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: op})
	return nil
}

func (s *Server) configRecheck(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	op, err := svc.Recheck(r.Context(), s.configGuard(rc), rc.ws, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusAccepted, envelope{Data: op})
	return nil
}

func (s *Server) configRuntime(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	rr, err := svc.RuntimeRevisions(r.Context(), rc.ws)
	if err != nil {
		return err
	}
	ops, err := svc.Operations(r.Context(), rc.ws, 1)
	if err != nil {
		return err
	}
	var last any
	if len(ops) > 0 {
		last = ops[0]
	}
	writeJSON(w, http.StatusOK, envelope{Data: map[string]any{"modules": rr, "last_operation": last}})
	return nil
}
