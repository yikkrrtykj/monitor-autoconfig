package auth

import (
	"context"
	"database/sql"
	"errors"
)

// KindService is the principal kind of in-process background tasks.
const KindService = "service"

// serviceActions are the only actions a service principal may hold:
// background collection reads metrics through the same query base as
// users, nothing else.
var serviceActions = map[Action]bool{ActionMetricsRead: true}

type serviceScope struct {
	workspace string
	actions   map[Action]bool
}

// NewServicePrincipal returns the trusted identity of a background task
// scoped to one Workspace (B1-5, SECURITY-CONTRACT). It is not a user, has
// no session and no grantable role; Can allows only the listed actions on
// that Workspace, and StillAuthorized holds only while the Workspace is
// active. Its ID keeps its cache entries and flights apart from every
// user's.
func NewServicePrincipal(name, workspace string, actions ...Action) (Principal, error) {
	if name == "" || workspace == "" || len(actions) == 0 {
		return Principal{}, errors.New("service principal needs a name, a Workspace and actions")
	}
	scope := &serviceScope{workspace: workspace, actions: map[Action]bool{}}
	for _, a := range actions {
		if !serviceActions[a] {
			return Principal{}, errors.New("action not allowed for a service principal: " + string(a))
		}
		scope.actions[a] = true
	}
	return Principal{ID: "service:" + name + ":" + workspace, Kind: KindService, svc: scope}, nil
}

// serviceStillAuthorized: a service principal is authorised while its
// Workspace exists and is active.
func (s *Service) serviceStillAuthorized(ctx context.Context, p Principal) (bool, error) {
	if p.svc == nil {
		return false, nil
	}
	var status string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, p.svc.workspace).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && status == "active", err
}
