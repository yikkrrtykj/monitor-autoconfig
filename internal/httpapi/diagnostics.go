package httpapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/dhcp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/iperf"
)

// V2.0-D F01 operator diagnostics (V1 /dhcp and iPerf3).
//
// Rights: the pool view is a metrics read (it may refresh at most once
// per 30 s from cache); a forced refresh, the lease table (addresses and
// MAC), the login test and every iPerf action need diagnostics.run
// (Admin / Operator). Device-touching actions are POST (CSRF + Origin).
func diagnosticsRoutes(s *Server) []Route {
	return []Route{
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/diagnostics/dhcp", Scope: ScopeWorkspace, Action: auth.ActionMetricsRead, Handler: s.dhcpView},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/diagnostics/dhcp/refresh", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.dhcpRefresh},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/diagnostics/dhcp/leases", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.dhcpLeases},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/diagnostics/dhcp/test", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.dhcpTest},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/diagnostics/dhcp/ssh-hostkey/probe", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.dhcpProbeHostKey},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/diagnostics/iperf", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.iperfView},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/diagnostics/iperf", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.iperfStart},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/diagnostics/iperf/{id}", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.iperfTask},
		{Method: "POST", Path: "/api/v2/workspaces/{ws}/diagnostics/iperf/{id}/stop", Scope: ScopeWorkspace, Action: auth.ActionDiagnosticsRun, Handler: s.iperfStop},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/infra/wan/history", Scope: ScopeWorkspace, Action: auth.ActionMetricsRead, Handler: s.wanHistory},
	}
}

func dhcpError(err error) error {
	var e *dhcp.Error
	if !errors.As(err, &e) {
		return err
	}
	switch e.Code {
	case dhcp.ErrBusy:
		return apperr.Reasoned(apperr.CodeConflict, e.Code, "dhcp read in progress", nil)
	case dhcp.ErrRateLimited:
		return apperr.Reasoned(apperr.CodeRateLimited, e.Code, "dhcp device session rate limit active", e.Params)
	case dhcp.ErrScopeChanged:
		return apperr.Reasoned(apperr.CodeConflict, e.Code, "dhcp scope changed during read", nil)
	case dhcp.ErrWorkspaceInactive:
		return apperr.Reasoned(apperr.CodeConflict, e.Code, "workspace is not active", nil)
	case "dhcp_address_invalid", "dhcp_port_invalid":
		return apperr.Reasoned(apperr.CodeBadRequest, e.Code, "invalid dhcp probe target", nil)
	case dhcp.ErrNotConfigured:
		return apperr.Reasoned(apperr.CodeUnavailable, e.Code, "dhcp source not configured", nil)
	}
	// Device failures are reported with their stable code and safe structured
	// params only (no device text, no secrets).
	return apperr.Reasoned(apperr.CodeUnavailable, e.Code, "dhcp source failed", e.Params)
}

func (s *Server) dhcpService() (*dhcp.Service, error) {
	if s.deps.DHCP == nil {
		return nil, apperr.New(apperr.CodeUnavailable, "dhcp diagnostics are not enabled")
	}
	return s.deps.DHCP, nil
}

func (s *Server) dhcpRead(w http.ResponseWriter, r *http.Request, rc *requestContext, force bool) error {
	svc, err := s.dhcpService()
	if err != nil {
		return err
	}
	v, err := svc.Dashboard(r.Context(), rc.ws, force)
	if force {
		result := "success"
		detail := map[string]any{"code": dhcp.CodeOf(err)}
		if err != nil {
			result = "failure"
		} else {
			detail["state"] = v.State
			detail["cached"] = v.Cached
			detail["rate_limited"] = v.RateLimited
			if v.Error != "" {
				detail["code"] = v.Error
			}
		}
		s.auditDiag(r.Context(), rc, "diagnostics.dhcp.refresh", result, detail)
	}
	if err != nil {
		return dhcpError(err)
	}
	writeJSON(w, http.StatusOK, envelope{Data: v})
	return nil
}

func (s *Server) dhcpView(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	return s.dhcpRead(w, r, rc, false)
}

func (s *Server) dhcpRefresh(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	return s.dhcpRead(w, r, rc, true)
}

func (s *Server) dhcpLeases(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.dhcpService()
	if err != nil {
		return err
	}
	l, err := svc.Leases(r.Context(), rc.ws)
	result := "success"
	detail := map[string]any{"code": dhcp.CodeOf(err)}
	if err != nil {
		result = "failure"
	} else {
		detail["bindings"] = len(l.Bindings)
		detail["arp"] = len(l.ARP)
		detail["cached"] = l.Cached
		detail["rate_limited"] = l.RateLimited
	}
	s.auditDiag(r.Context(), rc, "diagnostics.dhcp.leases", result, detail)
	if err != nil {
		return dhcpError(err)
	}
	writeJSON(w, http.StatusOK, envelope{Data: l})
	return nil
}

func (s *Server) dhcpTest(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.dhcpService()
	if err != nil {
		return err
	}
	res, err := svc.Test(r.Context(), rc.ws)
	result := "success"
	if err != nil {
		result = "failure"
	}
	s.auditDiag(r.Context(), rc, "diagnostics.dhcp.test", result, map[string]any{"code": dhcp.CodeOf(err)})
	if err != nil {
		return dhcpError(err)
	}
	writeJSON(w, http.StatusOK, envelope{Data: res})
	return nil
}

func (s *Server) dhcpProbeHostKey(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	svc, err := s.dhcpService()
	if err != nil {
		return err
	}
	var req *dhcp.HostKeyProbeRequest
	if r.Body != nil && r.ContentLength != 0 {
		var body dhcp.HostKeyProbeRequest
		if err := decodeJSON(r, w, &body); err != nil {
			return err
		}
		req = &body
	}
	res, err := svc.ProbeHostKey(r.Context(), rc.ws, req)
	result := "success"
	detail := map[string]any{"code": dhcp.CodeOf(err)}
	if err != nil {
		result = "failure"
	} else {
		detail["status"] = res.Status
		detail["key_type"] = res.KeyType
		detail["fingerprint_sha256"] = res.FingerprintSHA256
	}
	s.auditDiag(r.Context(), rc, "diagnostics.dhcp.ssh_hostkey_probe", result, detail)
	if err != nil {
		return dhcpError(err)
	}
	writeJSON(w, http.StatusOK, envelope{Data: res})
	return nil
}

func (s *Server) auditDiag(ctx context.Context, rc *requestContext, action, result string, detail map[string]any) {
	if err := s.deps.Auth.Audit(context.WithoutCancel(ctx), rc.principal.ID, rc.ws, action, "workspace:"+rc.ws, result, detail); err != nil {
		s.deps.Logger.Warn("diagnostics audit failed", "request_id", rc.id, "error", err.Error())
	}
}

func iperfError(err error) error {
	code := iperf.CodeOf(err)
	switch code {
	case "":
		return err
	case iperf.ErrBusy:
		return apperr.Reasoned(apperr.CodeConflict, code, "an iperf3 test is already running", nil)
	case iperf.ErrNotFound:
		return apperr.Reasoned(apperr.CodeNotFound, code, "iperf3 task not found", nil)
	case iperf.ErrDisabled, iperf.ErrUnavailable:
		return apperr.Reasoned(apperr.CodeUnavailable, code, "iperf3 is not available", nil)
	case iperf.ErrTargetForbidden, iperf.ErrTargetInternal:
		return apperr.Reasoned(apperr.CodeForbidden, code, "target not allowed", nil)
	}
	return apperr.Reasoned(apperr.CodeBadRequest, code, "invalid iperf3 request", nil)
}

func (s *Server) iperfReady(ctx context.Context, rc *requestContext) (*iperf.Runner, iperf.Settings, error) {
	if s.deps.IPerf == nil || s.deps.IPerfSettings == nil {
		return nil, iperf.Settings{}, apperr.Reasoned(apperr.CodeUnavailable, iperf.ErrUnavailable, "iperf3 is not available on this instance", nil)
	}
	set, err := s.deps.IPerfSettings(ctx, rc.ws)
	if err != nil {
		return nil, iperf.Settings{}, err
	}
	return s.deps.IPerf, set, nil
}

// iperfStatus is the page view: settings (servers), the Workspace's active
// or latest task, history and whether another Workspace holds the runner.
type iperfStatus struct {
	Enabled       bool           `json:"enabled"`
	AllowCustom   bool           `json:"allow_custom"`
	AllowInternal bool           `json:"allow_internal"`
	Servers       []iperf.Server `json:"servers"`
	Busy          bool           `json:"busy"`
	BusyElsewhere bool           `json:"busy_elsewhere"`
	Current       *iperf.Task    `json:"current"`
	History       []iperf.Task   `json:"history"`
	Limits        map[string]int `json:"limits"`
}

func (s *Server) iperfView(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	run, set, err := s.iperfReady(r.Context(), rc)
	if err != nil {
		return err
	}
	st := iperfStatus{Enabled: set.Enabled, AllowCustom: set.AllowCustom, AllowInternal: set.AllowInternal, Servers: set.Servers,
		History: run.History(rc.ws), Limits: map[string]int{"max_ports": iperf.MaxPorts, "min_duration": iperf.MinDuration,
			"max_duration": iperf.MaxDuration, "min_parallel": iperf.MinParallel, "max_parallel": iperf.MaxParallel,
			"max_seconds": int(run.Total.Seconds())}}
	if st.Servers == nil {
		st.Servers = []iperf.Server{}
	}
	busy, own := run.Busy(rc.ws)
	st.Busy, st.BusyElsewhere = busy, busy && !own
	if t, ok := run.Status(rc.ws, ""); ok {
		st.Current = &t
	}
	writeJSON(w, http.StatusOK, envelope{Data: st})
	return nil
}

func (s *Server) iperfStart(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	run, set, err := s.iperfReady(r.Context(), rc)
	if err != nil {
		return err
	}
	var req iperf.Request
	if err := decodeJSONLimit(r, w, &req, 4<<10); err != nil {
		return err
	}
	t, err := run.Start(r.Context(), rc.ws, rc.principal.ID, set, req)
	if err != nil {
		s.auditDiag(r.Context(), rc, "diagnostics.iperf.start", "failure", map[string]any{"code": iperf.CodeOf(err)})
		return iperfError(err)
	}
	writeJSON(w, http.StatusAccepted, envelope{Data: t})
	return nil
}

func (s *Server) iperfTask(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	run, _, err := s.iperfReady(r.Context(), rc)
	if err != nil {
		return err
	}
	t, ok := run.Status(rc.ws, r.PathValue("id"))
	if !ok {
		return iperfError(&iperf.Error{Code: iperf.ErrNotFound})
	}
	writeJSON(w, http.StatusOK, envelope{Data: t})
	return nil
}

func (s *Server) iperfStop(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	run, _, err := s.iperfReady(r.Context(), rc)
	if err != nil {
		return err
	}
	t, err := run.Stop(r.Context(), rc.ws, rc.principal.ID, r.PathValue("id"))
	if err != nil {
		return iperfError(err)
	}
	writeJSON(w, http.StatusOK, envelope{Data: t})
	return nil
}

// wanHistory serves the RX/TX history of up to four WAN lines (line=<id>
// repeated; range=5m..24h or start/end RFC 3339, at most 7 d). Line keys
// and the body are redacted for readers without identity values.
func (s *Server) wanHistory(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.WANHistory == nil {
		return apperr.New(apperr.CodeUnavailable, "wan history is not enabled")
	}
	q := r.URL.Query()
	req, err := infra.ParseWANHistory(q["line"], q.Get("range"), q.Get("start"), q.Get("end"), s.now())
	if err != nil {
		return err
	}
	body, err := s.deps.WANHistory(r.Context(), rc.ws, req, rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, envelope{Data: body})
	return nil
}
