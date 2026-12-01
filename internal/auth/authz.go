package auth

import (
	"context"
	"database/sql"
	"errors"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
)

// B0-5: role revocation and authorisation versions.
//
// Every change of a principal's rights (grant, revoke, disable, kiosk
// revocation) in one transaction: increments principals.authz_version,
// revokes every session of the principal and is audited. Requests are
// authorised against the current database state; work that outlives the
// authorisation check (a shared Prometheus query, a decision transaction)
// re-checks the version or re-authorises inside its own transaction, so a
// revocation is never undone by in-flight work.

// rightsChanged ends the principal's sessions and moves its version.
func (s *Service) rightsChanged(ctx context.Context, tx *sql.Tx, principalID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE principal_id=? AND revoked_at IS NULL`, stamp(s.now()), principalID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE principals SET authz_version = authz_version + 1 WHERE id=?`, principalID)
	return err
}

// Revoke removes a role binding (on ws, or Admin with ws ""). The binding
// must exist; the principal's sessions end and its version moves.
func (s *Service) Revoke(ctx context.Context, actor, principalID string, role Role, ws string) error {
	if role == RoleAdmin && ws != "" || role != RoleAdmin && ws == "" {
		return apperr.New(apperr.CodeBadRequest, "admin is instance-wide; other roles need a workspace")
	}
	if role != RoleAdmin && role != RoleOperator && role != RoleViewer {
		return apperr.New(apperr.CodeBadRequest, "only admin, operator and viewer roles are revoked here; kiosk credentials have their own revocation")
	}
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM role_bindings WHERE principal_id=? AND role=? AND ifnull(workspace_id, '')=?`, principalID, string(role), ws)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return apperr.New(apperr.CodeNotFound, "role binding not found")
		}
		if err := s.rightsChanged(ctx, tx, principalID); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), actor, ws, "role.revoke", principalID, "success", map[string]any{"role": string(role)})
	})
}

// PrincipalVersion returns the current authorisation version of a
// principal and whether it may act at all (exists, enabled).
func (s *Service) PrincipalVersion(ctx context.Context, principalID string) (int64, bool, error) {
	var version int64
	var disabled int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT authz_version, disabled FROM principals WHERE id=?`, principalID).Scan(&version, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return version, err == nil && disabled == 0, err
}

// StillAuthorized reports whether p's rights are unchanged since p was
// loaded (same version, still enabled). Callers use it after waiting on
// shared work started under p's authorisation.
func (s *Service) StillAuthorized(ctx context.Context, p Principal) (bool, error) {
	version, enabled, err := s.PrincipalVersion(ctx, p.ID)
	if err != nil {
		return false, err
	}
	return enabled && version == p.AuthzVersion, nil
}

// UserByName returns an enabled user's id.
func (s *Service) UserByName(ctx context.Context, username string) (string, error) {
	var id string
	var disabled int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id, disabled FROM principals WHERE kind='user' AND username=?`, username).Scan(&id, &disabled)
	if errors.Is(err, sql.ErrNoRows) || err == nil && disabled != 0 {
		return "", apperr.New(apperr.CodeNotFound, "user not found or disabled")
	}
	return id, err
}

// TxGuard authorises and audits work done inside another package's write
// transaction: the check reads the principal's current rights in that same
// transaction, so a revocation committed before it is always seen.
type TxGuard struct {
	s           *Service
	principalID string
	action      Action
}

// Guard returns a TxGuard for principalID performing action.
func (s *Service) Guard(principalID string, action Action) TxGuard {
	return TxGuard{s: s, principalID: principalID, action: action}
}

// Actor is the principal id recorded as the actor.
func (g TxGuard) Actor() string { return g.principalID }

// Authorize checks the action on ws against the rights in tx.
func (g TxGuard) Authorize(ctx context.Context, tx *sql.Tx, ws string) error {
	p := Principal{ID: g.principalID, Bindings: []Binding{}}
	var disabled int
	err := tx.QueryRowContext(ctx, `SELECT kind, disabled, authz_version FROM principals WHERE id=?`, g.principalID).Scan(&p.Kind, &disabled, &p.AuthzVersion)
	if errors.Is(err, sql.ErrNoRows) || err == nil && disabled != 0 {
		return apperr.New(apperr.CodeForbidden, "not allowed")
	}
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT role, ifnull(workspace_id, '') FROM role_bindings WHERE principal_id=?`, g.principalID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b Binding
		if err := rows.Scan(&b.Role, &b.Workspace); err != nil {
			return err
		}
		p.Bindings = append(p.Bindings, b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !p.Can(g.action, ws) {
		return apperr.New(apperr.CodeForbidden, "not allowed")
	}
	return nil
}

// Audit appends an audit entry in tx and returns its sequence number.
func (g TxGuard) Audit(ctx context.Context, tx *sql.Tx, ws, action, object, result string, detail map[string]any) (int64, error) {
	return appendAuditSeq(ctx, tx, g.s.now(), g.principalID, ws, action, object, result, detail)
}
