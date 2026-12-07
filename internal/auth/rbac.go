// Package auth implements authentication, sessions, kiosk credentials, the
// RBAC matrix and the hash-chained audit log (SECURITY-CONTRACT.md).
package auth

// Role is a granted role. Admin is instance-wide; the others are bound to one
// Workspace.
type Role string

const (
	RoleAdmin    Role = "admin"
	RoleOperator Role = "operator"
	RoleViewer   Role = "viewer"
	RoleKiosk    Role = "kiosk"
)

// Action is an authorisable operation.
type Action string

const (
	ActionWorkspaceRead      Action = "workspace.read"
	ActionInventoryRead      Action = "inventory.read"
	ActionIdentityValuesRead Action = "inventory.identity_values"
	ActionReviewRead         Action = "inventory.reviews.read"
	ActionReviewResolve      Action = "inventory.reviews.resolve"
	ActionMetricsRead        Action = "metrics.read"
	ActionSnapshotRead       Action = "snapshot.read"
	ActionProjectionRead     Action = "projection.bigscreen.read"
	ActionConfigWrite        Action = "workspace.config.write"
	ActionKioskManage        Action = "kiosk.manage"
	ActionAuditRead          Action = "instance.audit.read"
	ActionBackupCreate       Action = "instance.backup.create"
	ActionBackupRestore      Action = "instance.backup.restore"
	ActionUserManage         Action = "instance.users.manage"
	ActionWorkspaceCreate    Action = "instance.workspace.create"
	// ActionWorkspaceManage changes a Workspace's lifecycle state, name and
	// metadata (V2.0-C C1); Admin only.
	ActionWorkspaceManage Action = "instance.workspace.manage"
	// ActionDiagnosticsRun starts operator diagnostics that touch the
	// network on request (DHCP lease reads, iPerf3 tests): Admin and
	// Operator only, never automatic.
	ActionDiagnosticsRun Action = "diagnostics.run"
)

// instanceActions apply to the whole instance and are only granted to Admin.
var instanceActions = map[Action]bool{
	ActionAuditRead: true, ActionBackupCreate: true, ActionBackupRestore: true,
	ActionUserManage: true, ActionWorkspaceCreate: true, ActionWorkspaceManage: true,
}

// Matrix is the role × action table for Workspace-scoped actions. Anything
// not listed is denied.
var Matrix = map[Role]map[Action]bool{
	RoleOperator: {
		ActionWorkspaceRead: true, ActionInventoryRead: true, ActionIdentityValuesRead: true,
		ActionReviewRead: true, ActionSnapshotRead: true, ActionProjectionRead: true,
		ActionConfigWrite: true, ActionKioskManage: true, ActionReviewResolve: true, ActionMetricsRead: true,
		ActionDiagnosticsRun: true,
	},
	RoleViewer: {
		ActionWorkspaceRead: true, ActionInventoryRead: true, ActionSnapshotRead: true,
		ActionProjectionRead: true, ActionMetricsRead: true,
	},
	RoleKiosk: {
		ActionProjectionRead: true,
	},
}

// Binding grants Role on Workspace ("" for Admin).
type Binding struct {
	Role      Role   `json:"role"`
	Workspace string `json:"workspace_id,omitempty"`
}

// Principal is an authenticated subject.
type Principal struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // user or kiosk
	Username  string    `json:"username,omitempty"`
	Bindings  []Binding `json:"bindings"`
	SessionID string    `json:"-"`
	// AuthzVersion is the principal's authorisation version when it was
	// loaded (B0-5); every grant, revoke or disable increments it.
	AuthzVersion int64 `json:"authz_version"`
	// svc is set only by NewServicePrincipal (B1-5): an in-process
	// background identity. It cannot come from a session, a request or
	// JSON, and it is not a role that can be granted.
	svc *serviceScope
}

// IsAdmin reports an instance Admin binding.
func (p Principal) IsAdmin() bool {
	for _, b := range p.Bindings {
		if b.Role == RoleAdmin && b.Workspace == "" {
			return true
		}
	}
	return false
}

// Can reports whether p may perform action on workspace ws ("" for instance
// actions). Default deny. Kiosk principals never hold instance rights.
func (p Principal) Can(action Action, ws string) bool {
	if p.ID == "" {
		return false
	}
	if p.Kind == KindService {
		return p.svc != nil && p.svc.workspace == ws && p.svc.actions[action]
	}
	if p.Kind == "user" && p.IsAdmin() {
		return true
	}
	if instanceActions[action] || ws == "" {
		return false
	}
	for _, b := range p.Bindings {
		if b.Workspace != ws {
			continue
		}
		if p.Kind == "kiosk" && b.Role != RoleKiosk {
			continue
		}
		if Matrix[b.Role][action] {
			return true
		}
	}
	return false
}

// HasWorkspace reports any binding on ws (used to hide unrelated Workspaces).
func (p Principal) HasWorkspace(ws string) bool {
	if p.Kind == "user" && p.IsAdmin() {
		return true
	}
	for _, b := range p.Bindings {
		if b.Workspace == ws {
			return true
		}
	}
	return false
}

// Workspaces returns the bound Workspace ids, or nil for an Admin (all).
func (p Principal) Workspaces() map[string]bool {
	if p.Kind == "user" && p.IsAdmin() {
		return nil
	}
	out := map[string]bool{}
	for _, b := range p.Bindings {
		if b.Workspace != "" {
			out[b.Workspace] = true
		}
	}
	return out
}
