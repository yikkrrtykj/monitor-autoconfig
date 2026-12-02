package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// Options configures session and lockout policy.
type Options struct {
	IdleTimeout        time.Duration
	AbsoluteTimeout    time.Duration
	KioskMaxTTL        time.Duration
	KioskSessionTTL    time.Duration
	MaxFailures        int
	Lockout            time.Duration
	PasswordIterations int
	Now                func() time.Time
	// Guard tunes source rate limits and hash concurrency (defaults apply).
	Guard GuardOptions
}

// Service is the authentication and authorisation service.
type Service struct {
	store  *storage.Store
	opts   Options
	guard  *guard
	kiosk  *guard
	budget *auditBudget
	dummy  string
	// loginHook is set by tests only (export_test.go) to pause logins at
	// named points: "reserved" after the attempt budget is taken, "checked"
	// after the password check and before the result is recorded.
	loginHook func(stage string)
}

// NewService returns a Service.
func NewService(store *storage.Store, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.PasswordIterations == 0 {
		opts.PasswordIterations = DefaultIterations
	}
	if opts.IdleTimeout <= 0 || opts.AbsoluteTimeout <= 0 || opts.KioskMaxTTL <= 0 || opts.KioskSessionTTL <= 0 ||
		opts.MaxFailures <= 0 || opts.Lockout <= 0 {
		return nil, errors.New("auth options must be positive")
	}
	dummy, err := HashPassword("dummy-password-for-timing", opts.PasswordIterations)
	if err != nil {
		return nil, err
	}
	guardOpts := opts.Guard
	guardOpts.MaxFailures, guardOpts.Lockout = opts.MaxFailures, opts.Lockout
	return &Service{store: store, opts: opts, guard: newGuard(guardOpts), kiosk: newGuard(guardOpts),
		budget: newAuditBudget(opts.Now()), dummy: dummy}, nil
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func stamp(t time.Time) string { return timefmt.Format(t) }

func parse(v string) time.Time {
	t, _ := timefmt.Parse(v)
	return t
}

// NewToken returns a 256-bit URL-safe random token.
func NewToken() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// TokenHash is the stored form of a token.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newID(prefix string) string {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(raw)
}

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)

// CreateUser adds a user principal (no roles).
func (s *Service) CreateUser(ctx context.Context, actor, username, password string) (string, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if !usernamePattern.MatchString(username) {
		return "", apperr.New(apperr.CodeBadRequest, "username must be 3-64 characters [a-z0-9._-]")
	}
	if err := ValidatePassword(password); err != nil {
		return "", apperr.Wrap(apperr.CodeBadRequest, err.Error(), err)
	}
	hash, err := HashPassword(password, s.opts.PasswordIterations)
	if err != nil {
		return "", err
	}
	id := newID("usr")
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id, kind, username, password_hash, created_at) VALUES (?, 'user', ?, ?, ?)`,
			id, username, hash, stamp(s.now())); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return apperr.New(apperr.CodeConflict, "username already exists")
			}
			return err
		}
		return appendAudit(ctx, tx, s.now(), actor, "", "user.create", id, "success", map[string]any{"username": username})
	})
	return id, err
}

// Grant binds role (on ws, or instance-wide for Admin).
func (s *Service) Grant(ctx context.Context, actor, principalID string, role Role, ws string) error {
	if role == RoleAdmin && ws != "" || role != RoleAdmin && ws == "" {
		return apperr.New(apperr.CodeBadRequest, "admin is instance-wide; other roles need a workspace")
	}
	if role == RoleKiosk {
		return apperr.New(apperr.CodeBadRequest, "kiosk roles are issued with kiosk credentials")
	}
	if role != RoleAdmin && role != RoleOperator && role != RoleViewer {
		return apperr.New(apperr.CodeBadRequest, "unknown role")
	}
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		var kind string
		if err := tx.QueryRowContext(ctx, `SELECT kind FROM principals WHERE id=?`, principalID).Scan(&kind); err != nil {
			return apperr.New(apperr.CodeNotFound, "principal not found")
		}
		if kind != "user" {
			return apperr.New(apperr.CodeBadRequest, "roles can only be granted to users")
		}
		var wsValue any
		if ws != "" {
			wsValue = ws
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO role_bindings (principal_id, role, workspace_id, created_at) VALUES (?, ?, ?, ?)`,
			principalID, string(role), wsValue, stamp(s.now())); err != nil {
			if strings.Contains(err.Error(), "FOREIGN KEY") {
				return apperr.New(apperr.CodeNotFound, "workspace not found")
			}
			return err
		}
		// Changed rights take effect immediately: existing sessions end and
		// the authorisation version moves (B0-5).
		if err := s.rightsChanged(ctx, tx, principalID); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), actor, ws, "role.grant", principalID, "success", map[string]any{"role": string(role)})
	})
}

// DisableUser disables a principal and revokes its sessions.
func (s *Service) DisableUser(ctx context.Context, actor, principalID string) error {
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE principals SET disabled=1 WHERE id=?`, principalID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return apperr.New(apperr.CodeNotFound, "principal not found")
		}
		if err := s.rightsChanged(ctx, tx, principalID); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), actor, "", "user.disable", principalID, "success", nil)
	})
}

// Session is a newly issued session; Token and CSRF are shown only once.
type Session struct {
	Token     string
	CSRF      string
	ExpiresAt time.Time
	Principal Principal
}

func (s *Service) issueSession(ctx context.Context, tx *sql.Tx, principalID string, absolute time.Duration) (Session, error) {
	now := s.now()
	token, csrf := NewToken(), NewToken()
	expires := now.Add(absolute)
	idle := now.Add(s.opts.IdleTimeout)
	if idle.After(expires) {
		idle = expires
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions (id_hash, principal_id, csrf_hash, created_at, last_seen_at, idle_expires_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, TokenHash(token), principalID, TokenHash(csrf), stamp(now), stamp(now), stamp(idle), stamp(expires))
	return Session{Token: token, CSRF: csrf, ExpiresAt: expires}, err
}

// ErrInvalidCredentials is the single error for any failed login.
var ErrInvalidCredentials = apperr.New(apperr.CodeUnauthenticated, "invalid credentials")

// ErrLoginRateLimited is returned for a throttled or locked attempt.
var ErrLoginRateLimited = apperr.New(apperr.CodeRateLimited, "too many login attempts; try later")

// Login checks a password and issues a session (F-02). Cheap checks run
// first: name format, the client token bucket, the account lock, then a
// bounded hashing slot. A failure locks only that account name; the client
// limit throttles without long lockouts. Unknown and known names behave the
// same. Only critical events are individual audit rows (F-03).
func (s *Service) Login(ctx context.Context, username, password, client string) (Session, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	now := s.now()
	if !usernamePattern.MatchString(username) || len(password) > 1024 {
		s.guard.allowClient(ClientKey(client), now)
		s.summarize("session.login", "failure", "invalid_input", client, fingerprint(username))
		return Session{}, ErrInvalidCredentials
	}
	if !s.guard.allowClient(ClientKey(client), now) {
		s.summarize("session.login", "denied", "client_rate_limited", client, "")
		return Session{}, ErrLoginRateLimited
	}
	var id, hash string
	var disabled int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id, password_hash, disabled FROM principals WHERE kind='user' AND username=?`, username).
		Scan(&id, &hash, &disabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Session{}, err
	}
	known := id != ""
	// R-06: take one attempt from the account's budget before any hashing.
	// Failures already recorded plus attempts in flight never exceed
	// MaxFailures, whatever the hash concurrency.
	switch reason := s.guard.reserve(username, known, now); reason {
	case reserveOK:
	default:
		s.summarize("session.login", "denied", reason, client, fingerprint(username))
		return Session{}, ErrLoginRateLimited
	}
	if s.loginHook != nil {
		s.loginHook("reserved")
	}
	release, ok := s.guard.acquireHash(ctx)
	if !ok {
		s.guard.cancel(username, known)
		s.summarize("session.login", "denied", "hash_busy", client, "")
		return Session{}, ErrLoginRateLimited
	}
	var valid bool
	if known {
		valid = CheckPassword(hash, password)
	} else {
		CheckPassword(s.dummy, password)
	}
	if s.loginHook != nil {
		s.loginHook("checked")
	}
	success := valid && disabled == 0
	// The result is recorded and the reservation returned atomically; the
	// hash slot is freed afterwards.
	lockedNow := s.guard.finish(username, known, success, s.now())
	release()
	if !success {
		if known {
			detail := map[string]any{"client": ClientKey(client)}
			if err := s.Audit(ctx, id, "", "session.login", id, "failure", detail); err != nil {
				return Session{}, err
			}
			if lockedNow {
				if err := s.Audit(ctx, id, "", "session.lockout", id, "denied", detail); err != nil {
					return Session{}, err
				}
			}
		} else {
			s.summarize("session.login", "failure", "unknown_account", client, fingerprint(username))
		}
		return Session{}, ErrInvalidCredentials
	}
	var session Session
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		var err error
		session, err = s.issueSession(ctx, tx, id, s.opts.AbsoluteTimeout)
		if err != nil {
			return err
		}
		return appendAudit(ctx, tx, now, id, "", "session.login", id, "success", map[string]any{"client": ClientKey(client)})
	})
	if err != nil {
		return Session{}, err
	}
	session.Principal, err = s.loadPrincipal(ctx, id)
	return session, err
}

// Authenticate resolves a session token. Expired, idle, revoked and disabled
// sessions are rejected. Activity extends the idle window (bounded writes).
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	if token == "" || len(token) > 256 {
		return Principal{}, apperr.New(apperr.CodeUnauthenticated, "authentication required")
	}
	hash := TokenHash(token)
	s.store.Note("auth.session_read")
	// Session, principal, authorisation version and role bindings are read
	// in one snapshot (B0-R03): a grant, revoke or disable commits all of
	// them together, so the result is never a mix of before and after.
	p := Principal{Bindings: []Binding{}, SessionID: hash}
	var lastSeen, idle, expires string
	var revoked, username sql.NullString
	var disabled int
	found := false
	err := s.store.Read(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT s.principal_id, s.last_seen_at, s.idle_expires_at, s.expires_at, s.revoked_at,
			p.disabled, p.kind, p.username, p.authz_version FROM sessions s JOIN principals p ON p.id=s.principal_id WHERE s.id_hash=?`, hash).
			Scan(&p.ID, &lastSeen, &idle, &expires, &revoked, &disabled, &p.Kind, &username, &p.AuthzVersion)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		rows, err := tx.QueryContext(ctx, `SELECT role, ifnull(workspace_id, '') FROM role_bindings WHERE principal_id=? ORDER BY role, workspace_id`, p.ID)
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
		return rows.Err()
	})
	if err != nil {
		return Principal{}, err
	}
	if !found {
		return Principal{}, apperr.New(apperr.CodeUnauthenticated, "authentication required")
	}
	p.Username = username.String
	now := s.now()
	if revoked.Valid || disabled != 0 || !now.Before(parse(expires)) || !now.Before(parse(idle)) {
		return Principal{}, apperr.New(apperr.CodeUnauthenticated, "session expired or revoked")
	}
	if now.Sub(parse(lastSeen)) > time.Minute {
		nextIdle := now.Add(s.opts.IdleTimeout)
		if nextIdle.After(parse(expires)) {
			nextIdle = parse(expires)
		}
		s.store.Note("auth.session_touch_write")
		if err := s.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET last_seen_at=?, idle_expires_at=? WHERE id_hash=? AND revoked_at IS NULL`,
				stamp(now), stamp(nextIdle), hash)
			return err
		}); err != nil {
			return Principal{}, err
		}
	}
	return p, nil
}

// CheckCSRF compares a request token with the session's CSRF token.
func (s *Service) CheckCSRF(ctx context.Context, sessionHash, csrf string) bool {
	var stored string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT csrf_hash FROM sessions WHERE id_hash=?`, sessionHash).Scan(&stored); err != nil {
		return false
	}
	return csrf != "" && subtle.ConstantTimeCompare([]byte(stored), []byte(TokenHash(csrf))) == 1
}

// Logout revokes the session.
func (s *Service) Logout(ctx context.Context, p Principal) error {
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE id_hash=? AND revoked_at IS NULL`, stamp(s.now()), p.SessionID); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), p.ID, "", "session.logout", p.ID, "success", nil)
	})
}

func (s *Service) loadPrincipal(ctx context.Context, id string) (Principal, error) {
	p := Principal{ID: id, Bindings: []Binding{}}
	var username sql.NullString
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT kind, username, authz_version FROM principals WHERE id=?`, id).Scan(&p.Kind, &username, &p.AuthzVersion); err != nil {
		return Principal{}, err
	}
	p.Username = username.String
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT role, ifnull(workspace_id, '') FROM role_bindings WHERE principal_id=? ORDER BY role, workspace_id`, id)
	if err != nil {
		return Principal{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var b Binding
		if err := rows.Scan(&b.Role, &b.Workspace); err != nil {
			return Principal{}, err
		}
		p.Bindings = append(p.Bindings, b)
	}
	return p, rows.Err()
}

// KioskCredential is a newly issued kiosk token (shown only once).
type KioskCredential struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	Workspace string    `json:"workspace_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// IssueKiosk creates a kiosk credential bound to one Workspace and the
// bigscreen projection. The actor must hold kiosk.manage on ws.
func (s *Service) IssueKiosk(ctx context.Context, actor Principal, ws string, ttl time.Duration) (KioskCredential, error) {
	if !actor.Can(ActionKioskManage, ws) {
		return KioskCredential{}, apperr.New(apperr.CodeForbidden, "not allowed to manage kiosk credentials")
	}
	if ttl <= 0 || ttl > s.opts.KioskMaxTTL {
		return KioskCredential{}, apperr.New(apperr.CodeBadRequest, "kiosk ttl must be positive and within the configured maximum")
	}
	now := s.now()
	cred := KioskCredential{ID: newID("kio"), Token: NewToken(), Workspace: ws, ExpiresAt: now.Add(ttl)}
	principal := newID("kpr")
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO principals (id, kind, created_at) VALUES (?, 'kiosk', ?)`, principal, stamp(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO role_bindings (principal_id, role, workspace_id, created_at) VALUES (?, 'kiosk', ?, ?)`,
			principal, ws, stamp(now)); err != nil {
			if strings.Contains(err.Error(), "FOREIGN KEY") {
				return apperr.New(apperr.CodeNotFound, "workspace not found")
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO kiosk_tokens (id, principal_id, token_hash, workspace_id, projection, issued_by, issued_at, expires_at)
			VALUES (?, ?, ?, ?, 'bigscreen', ?, ?, ?)`, cred.ID, principal, TokenHash(cred.Token), ws, actor.ID, stamp(now), stamp(cred.ExpiresAt)); err != nil {
			return err
		}
		return appendAudit(ctx, tx, now, actor.ID, ws, "kiosk.issue", cred.ID, "success", map[string]any{"expires_at": stamp(cred.ExpiresAt)})
	})
	return cred, err
}

// RevokeKiosk revokes a kiosk credential and every session made from it.
func (s *Service) RevokeKiosk(ctx context.Context, actor Principal, workspaceID, id string) error {
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		var ws, principal string
		err := tx.QueryRowContext(ctx, `SELECT workspace_id, principal_id FROM kiosk_tokens WHERE id=?`, id).Scan(&ws, &principal)
		// The credential must belong to the Workspace named in the request.
		if errors.Is(err, sql.ErrNoRows) || err == nil && (ws != workspaceID || !actor.Can(ActionKioskManage, ws)) {
			return apperr.New(apperr.CodeNotFound, "kiosk credential not found")
		}
		if err != nil {
			return err
		}
		now := stamp(s.now())
		for _, q := range []string{
			`UPDATE kiosk_tokens SET revoked_at=? WHERE id=? AND revoked_at IS NULL`,
		} {
			if _, err := tx.ExecContext(ctx, q, now, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE principals SET disabled=1 WHERE id=?`, principal); err != nil {
			return err
		}
		if err := s.rightsChanged(ctx, tx, principal); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), actor.ID, ws, "kiosk.revoke", id, "success", nil)
	})
}

// ExchangeKiosk trades a kiosk credential (sent in a request body, never a
// URL) for a short session limited to the bigscreen projection. Kiosk
// failures use their own client limiter and never affect user logins.
func (s *Service) ExchangeKiosk(ctx context.Context, token, client string) (Session, error) {
	now := s.now()
	if !s.kiosk.allowClient(ClientKey(client), now) {
		s.summarize("kiosk.exchange", "denied", "client_rate_limited", client, "")
		return Session{}, apperr.New(apperr.CodeRateLimited, "too many kiosk attempts; try later")
	}
	if len(token) == 0 || len(token) > 256 {
		s.summarize("kiosk.exchange", "failure", "invalid_input", client, "")
		return Session{}, apperr.New(apperr.CodeUnauthenticated, "invalid or expired kiosk credential")
	}
	var id, principal, ws, expires string
	var revoked sql.NullString
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id, principal_id, workspace_id, expires_at, revoked_at FROM kiosk_tokens WHERE token_hash=?`,
		TokenHash(token)).Scan(&id, &principal, &ws, &expires, &revoked)
	if err != nil || revoked.Valid || !now.Before(parse(expires)) {
		s.summarize("kiosk.exchange", "failure", "invalid_credential", client, "")
		return Session{}, apperr.New(apperr.CodeUnauthenticated, "invalid or expired kiosk credential")
	}
	ttl := s.opts.KioskSessionTTL
	if remaining := parse(expires).Sub(now); remaining < ttl {
		ttl = remaining
	}
	var session Session
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		var err error
		session, err = s.issueSession(ctx, tx, principal, ttl)
		if err != nil {
			return err
		}
		return appendAudit(ctx, tx, now, principal, ws, "kiosk.exchange", id, "success", map[string]any{"client": ClientKey(client)})
	})
	if err != nil {
		return Session{}, err
	}
	session.Principal, err = s.loadPrincipal(ctx, principal)
	return session, err
}

// GuardSizes reports the bounded login-protection tables (tests, health).
func (s *Service) GuardSizes() (accounts, unknown, clients int) { return s.guard.sizes() }
