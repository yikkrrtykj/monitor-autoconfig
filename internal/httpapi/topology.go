package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/topology"
)

// TopologyView is what the API reads from the topology runtime.
type TopologyView interface {
	Get(ws string) (*topology.Published, bool)
	Enabled(ws string) bool
}

// TopologyLog is the change log and replay of the topology recorder.
type TopologyLog interface {
	Changes(ctx context.Context, ws string, after int64) ([]topology.Change, bool, error)
	At(ctx context.Context, ws string, t time.Time) (topology.Graph, int64, error)
}

func topologyRoutes(s *Server) []Route {
	return []Route{
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/topology", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.topologyView},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/topology/nodes/{id}", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.topologyInspect},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/topology/changes", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.topologyChanges},
		{Method: "GET", Path: "/api/v2/workspaces/{ws}/topology/at", Scope: ScopeWorkspace, Action: auth.ActionSnapshotRead, Handler: s.topologyAt},
	}
}

func (s *Server) topologyPublished(rc *requestContext) (*topology.Published, error) {
	if s.deps.Topology == nil || !s.deps.Topology.Enabled(rc.ws) {
		return nil, apperr.New(apperr.CodeUnavailable, "topology is not enabled")
	}
	p, ok := s.deps.Topology.Get(rc.ws)
	if !ok {
		return nil, apperr.New(apperr.CodeUnavailable, "topology view not yet available")
	}
	return p, nil
}

func (s *Server) topologyView(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	p, err := s.topologyPublished(rc)
	if err != nil {
		return err
	}
	writeView(w, p.Body(rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws)), p.Expired(s.now()))
	return nil
}

func (s *Server) topologyInspect(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	p, err := s.topologyPublished(rc)
	if err != nil {
		return err
	}
	body, ok := p.Inspect(r.PathValue("id"), rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws))
	if !ok {
		return apperr.New(apperr.CodeNotFound, "topology node not found")
	}
	writeView(w, body, p.Expired(s.now()))
	return nil
}

// topologyChanges pages the change log (a bounded history read).
func (s *Server) topologyChanges(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.TopologyLog == nil || s.deps.Topology == nil || !s.deps.Topology.Enabled(rc.ws) {
		return apperr.New(apperr.CodeUnavailable, "topology is not enabled")
	}
	var after int64
	if v := r.URL.Query().Get("after_seq"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return apperr.New(apperr.CodeBadRequest, "invalid after_seq")
		}
		after = n
	}
	cs, more, err := s.deps.TopologyLog.Changes(r.Context(), rc.ws, after)
	if err != nil {
		return err
	}
	if cs == nil {
		cs = []topology.Change{}
	}
	payload := map[string]any{"changes": cs, "more": more}
	if !rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		var key []byte
		if p, ok := s.deps.Topology.Get(rc.ws); ok {
			key = p.RedactKey()
		}
		if len(key) == 0 {
			key = make([]byte, 32)
			_, _ = rand.Read(key)
		}
		red, err := infra.Redact(raw, key)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, envelope{Data: json.RawMessage(red)})
		return nil
	}
	writeJSON(w, http.StatusOK, envelope{Data: payload})
	return nil
}

// topologyAt replays the structural graph at a past time (newest
// checkpoint at or before it plus later changes; bounded by retention).
func (s *Server) topologyAt(w http.ResponseWriter, r *http.Request, rc *requestContext) error {
	if s.deps.TopologyLog == nil || s.deps.Topology == nil || !s.deps.Topology.Enabled(rc.ws) {
		return apperr.New(apperr.CodeUnavailable, "topology is not enabled")
	}
	t, err := time.Parse(time.RFC3339, r.URL.Query().Get("time"))
	if err != nil || t.After(s.now()) {
		return apperr.New(apperr.CodeBadRequest, "time must be RFC 3339 and not in the future")
	}
	g, seq, err := s.deps.TopologyLog.At(r.Context(), rc.ws, t)
	if err != nil {
		return err
	}
	body, _, err := g.Encode()
	if err != nil {
		return err
	}
	if !rc.principal.Can(auth.ActionIdentityValuesRead, rc.ws) {
		// Tokens of the current view when there is one (comparable with
		// it); otherwise a throw-away key: never the plain values.
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		if p, ok := s.deps.Topology.Get(rc.ws); ok {
			key = p.RedactKey()
		}
		if body, err = infra.Redact(body, key); err != nil {
			return err
		}
	}
	writeJSON(w, http.StatusOK, envelope{Data: map[string]any{"seq": seq, "graph": json.RawMessage(body)}})
	return nil
}
