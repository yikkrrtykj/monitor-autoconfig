package httpapi

import (
	"net/http"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/workspace"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/wsconfig"
)

// importRoutes are the V2.0-C C7 V1 import endpoints (Admin only): a
// side-effect-free plan, and the creation of an isolated, disabled
// candidate Workspace that is then reviewed through the configuration
// transaction (diff against the Workspace it would replace, pre-flight,
// apply) before an Admin enables it. V1 files are never modified; the
// production cut-over is V2.0-E.
func importRoutes(s *Server) []Route {
	return []Route{
		{Method: "POST", Path: "/api/v2/imports/v1/plan", Scope: ScopeInstance, Action: auth.ActionWorkspaceCreate, Handler: s.importPlan},
		{Method: "POST", Path: "/api/v2/imports/v1", Scope: ScopeInstance, Action: auth.ActionWorkspaceCreate, Handler: s.importCandidate},
		{Method: "POST", Path: "/api/v2/templates", Scope: ScopeInstance, Action: auth.ActionWorkspaceCreate, Handler: s.saveTemplate},
		{Method: "POST", Path: "/api/v2/workspaces/from-template", Scope: ScopeInstance, Action: auth.ActionWorkspaceCreate, Handler: s.fromTemplate},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/imports/v1/draft", Scope: ScopeWorkspace, Action: auth.ActionWorkspaceManage, Handler: s.recreateImportDraft},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/config/compare", Scope: ScopeWorkspace, Action: auth.ActionWorkspaceManage, Handler: s.configCompare},
	}
}

type importRequest struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	Name        string `json:"name,omitempty"`
	EventConfig string `json:"event_config"`
	DNSState    string `json:"dns_state,omitempty"`
	// Env is the V1 .env and CustomPing the V1 custom-ping.json manifest
	// (optional, read only; sensitive .env values are dropped on parse).
	Env        string `json:"env,omitempty"`
	CustomPing string `json:"custom_ping,omitempty"`
}

const importBodyLimit = 4*v1import.MaxInputBytes + (64 << 10)

func (s *Server) buildImport(w http.ResponseWriter, r *http.Request) (importRequest, v1import.Plan, error) {
	var req importRequest
	if err := decodeJSONLimit(r, w, &req, importBodyLimit); err != nil {
		return req, v1import.Plan{}, err
	}
	if req.EventConfig == "" || len(req.EventConfig) > v1import.MaxInputBytes || len(req.DNSState) > v1import.MaxInputBytes ||
		len(req.Env) > v1import.MaxInputBytes || len(req.CustomPing) > v1import.MaxInputBytes {
		return req, v1import.Plan{}, apperr.Reasoned(apperr.CodeBadRequest, "import_input_invalid", "event_config is required and inputs are at most 4 MiB", nil)
	}
	in := v1import.Inputs{EventConfig: []byte(req.EventConfig)}
	if req.DNSState != "" {
		in.DNSState = []byte(req.DNSState)
	}
	if req.Env != "" {
		in.Env = []byte(req.Env)
	}
	if req.CustomPing != "" {
		in.CustomPing = []byte(req.CustomPing)
	}
	plan, err := v1import.BuildPlan(in)
	if err != nil {
		return req, plan, apperr.Reasoned(apperr.CodeBadRequest, "import_input_invalid", "V1 inputs could not be parsed", nil)
	}
	return req, plan, nil
}

func (s *Server) importPlan(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	_, plan, err := s.buildImport(w, r)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: plan})
	return nil
}

func (s *Server) importCandidate(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	req, plan, err := s.buildImport(w, r)
	if err != nil {
		return err
	}
	for _, is := range plan.Issues {
		if is.Field == "schema_version" {
			// Not a V1 configuration of the supported schema: a candidate
			// is never created from it (the plan still reports it).
			return apperr.Reasoned(apperr.CodeBadRequest, "import_schema_unsupported", "the input is not a supported V1 configuration", nil)
		}
	}
	ws, run, err := v1import.ApplyCandidate(r.Context(), s.deps.Workspaces, s.deps.Auth.Guard(rc.principal, auth.ActionWorkspaceCreate), req.WorkspaceID, req.Name, plan, s.now())
	if err != nil {
		return err
	}
	out := map[string]any{"workspace": ws, "import_run": run, "issues": plan.Issues, "wireless": plan.Wireless, "conversion": plan.Conversion}
	// The converted Schema 2 aggregate becomes the importing Admin's draft
	// of the (disabled) candidate: it runs only after its redacted diff
	// is reviewed, its pre-flight passes and it is applied. Critical rows
	// keep enabling refused until then (v1import.EnableGateTx).
	if svc, err := s.configSvc(); err == nil {
		d, err := s.importDraft(r, rc, svc, ws.ID, plan)
		if err != nil {
			out["draft_error"] = apperr.As(err).Reason
		} else {
			out["draft"] = d
		}
	}
	writeJSON(w, http.StatusCreated, envelope{Data: out})
	return nil
}

func (s *Server) importDraft(r *http.Request, rc *requestContext, svc *wsconfig.Service, ws string, _ v1import.Plan) (wsconfig.Draft, error) {
	return svc.ImportDraft(r.Context(), s.configGuard(rc), ws)
}

// recreateImportDraft recreates the V1 import draft of a candidate from
// its stored import plan (Admin): the recovery path when the draft could
// not be created, was deleted, or its Apply failed or was recovered. Only
// applying the newest import draft releases the enable gate.
func (s *Server) recreateImportDraft(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	d, err := svc.ImportDraft(r.Context(), s.configGuard(rc), rc.ws)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, envelope{Data: d})
	return nil
}

func (s *Server) configCompare(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	with := r.URL.Query().Get("with")
	if with == "" || with == rc.ws {
		return apperr.New(apperr.CodeBadRequest, "with must name another Workspace")
	}
	out, err := svc.Compare(r.Context(), rc.ws, with)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: out})
	return nil
}

func (s *Server) saveTemplate(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	return s.copyWorkspace(w, r, rc, true)
}

func (s *Server) fromTemplate(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	return s.copyWorkspace(w, r, rc, false)
}

// copyWorkspace saves a Workspace's configuration as a template or creates
// a disabled Workspace from a template (V2.0-C C8; Admin only).
func (s *Server) copyWorkspace(w http.ResponseWriter, r *http.Request, rc *requestContext, asTemplate bool) error {
	svc, err := s.configSvc()
	if err != nil {
		return err
	}
	var req wsconfig.CopyRequest
	if err := decodeJSON(r, w, &req); err != nil {
		return err
	}
	g := s.deps.Auth.Guard(rc.principal, auth.ActionWorkspaceCreate)
	var ws workspace.Workspace
	if asTemplate {
		ws, err = svc.SaveAsTemplate(r.Context(), s.deps.Workspaces, g, req)
	} else {
		ws, err = svc.FromTemplate(r.Context(), s.deps.Workspaces, g, req)
	}
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, envelope{Data: ws})
	return nil
}
