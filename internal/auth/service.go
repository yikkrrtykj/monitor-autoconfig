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
	"sync"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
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
}

// Service is the authentication and authorisation service.
type Service struct {
	store   *storage.Store
	opts    Options
	limiter *limiter
	dummy   string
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
	return &Service{store: store, opts: opts, limiter: newLimiter(opts.MaxFailures, opts.Lockout), dummy: dummy}, nil
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parse(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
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
		// Changed rights take effect immediately: existing sessions end.
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE principal_id=? AND revoked_at IS NULL`, stamp(s.now()), principalID); err != nil {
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
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE principal_id=? AND revoked_at IS NULL`, stamp(s.now()), principalID); err != nil {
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

// Login checks a password and issues a session. Unknown users and wrong
// passwords take the same path and time; repeated failures lock the account
// name and client address.
func (s *Service) Login(ctx context.Context, username, password, client string) (Session, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	now := s.now()
	keys := []string{"user:" + username, "client:" + client}
	if s.limiter.locked(keys, now) {
		_ = s.Audit(ctx, username, "", "session.login", "user:"+username, "denied", map[string]any{"reason": "locked", "client": client})
		return Session{}, apperr.New(apperr.CodeRateLimited, "too many failed logins; try later")
	}
	var id, hash string
	var disabled int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id, password_hash, disabled FROM principals WHERE kind='user' AND username=?`, username).
		Scan(&id, &hash, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		CheckPassword(s.dummy, password)
	} else if err != nil {
		return Session{}, err
	}
	if id == "" || disabled != 0 || !CheckPassword(hash, password) {
		s.limiter.fail(keys, now)
		_ = s.Audit(ctx, username, "", "session.login", "user:"+username, "failure", map[string]any{"client": client})
		return Session{}, ErrInvalidCredentials
	}
	s.limiter.reset(keys)
	var session Session
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		var err error
		session, err = s.issueSession(ctx, tx, id, s.opts.AbsoluteTimeout)
		if err != nil {
			return err
		}
		return appendAudit(ctx, tx, now, id, "", "session.login", id, "success", map[string]any{"client": client})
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
	var principalID, lastSeen, idle, expires string
	var revoked sql.NullString
	var disabled int
	err := s.store.Reader().QueryRowContext(ctx, `SELECT s.principal_id, s.last_seen_at, s.idle_expires_at, s.expires_at, s.revoked_at, p.disabled
		FROM sessions s JOIN principals p ON p.id=s.principal_id WHERE s.id_hash=?`, hash).
		Scan(&principalID, &lastSeen, &idle, &expires, &revoked, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, apperr.New(apperr.CodeUnauthenticated, "authentication required")
	}
	if err != nil {
		return Principal{}, err
	}
	now := s.now()
	if revoked.Valid || disabled != 0 || !now.Before(parse(expires)) || !now.Before(parse(idle)) {
		return Principal{}, apperr.New(apperr.CodeUnauthenticated, "session expired or revoked")
	}
	if now.Sub(parse(lastSeen)) > time.Minute {
		nextIdle := now.Add(s.opts.IdleTimeout)
		if nextIdle.After(parse(expires)) {
			nextIdle = parse(expires)
		}
		if err := s.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET last_seen_at=?, idle_expires_at=? WHERE id_hash=? AND revoked_at IS NULL`,
				stamp(now), stamp(nextIdle), hash)
			return err
		}); err != nil {
			return Principal{}, err
		}
	}
	p, err := s.loadPrincipal(ctx, principalID)
	p.SessionID = hash
	return p, err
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
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT kind, username FROM principals WHERE id=?`, id).Scan(&p.Kind, &username); err != nil {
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
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE principal_id=? AND revoked_at IS NULL`, now, principal); err != nil {
			return err
		}
		return appendAudit(ctx, tx, s.now(), actor.ID, ws, "kiosk.revoke", id, "success", nil)
	})
}

// ExchangeKiosk trades a kiosk credential (sent in a request body, never a
// URL) for a short session limited to the bigscreen projection.
func (s *Service) ExchangeKiosk(ctx context.Context, token, client string) (Session, error) {
	now := s.now()
	keys := []string{"client:" + client}
	if s.limiter.locked(keys, now) {
		return Session{}, apperr.New(apperr.CodeRateLimited, "too many failed attempts; try later")
	}
	var id, principal, ws, expires string
	var revoked sql.NullString
	err := s.store.Reader().QueryRowContext(ctx, `SELECT id, principal_id, workspace_id, expires_at, revoked_at FROM kiosk_tokens WHERE token_hash=?`,
		TokenHash(token)).Scan(&id, &principal, &ws, &expires, &revoked)
	if err != nil || revoked.Valid || !now.Before(parse(expires)) {
		s.limiter.fail(keys, now)
		_ = s.Audit(ctx, "kiosk", "", "kiosk.exchange", "kiosk", "failure", map[string]any{"client": client})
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
		return appendAudit(ctx, tx, now, principal, ws, "kiosk.exchange", id, "success", map[string]any{"client": client})
	})
	if err != nil {
		return Session{}, err
	}
	session.Principal, err = s.loadPrincipal(ctx, principal)
	return session, err
}

// limiter tracks failures per key with a bounded table.
type limiter struct {
	mu      sync.Mutex
	max     int
	lockout time.Duration
	entries map[string]*limitEntry
}

type limitEntry struct {
	failures int
	until    time.Time
	last     time.Time
}

const maxLimiterEntries = 10_000

func newLimiter(max int, lockout time.Duration) *limiter {
	return &limiter{max: max, lockout: lockout, entries: map[string]*limitEntry{}}
}

func (l *limiter) locked(keys []string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range keys {
		if e := l.entries[key]; e != nil && now.Before(e.until) {
			return true
		}
	}
	return false
}

func (l *limiter) fail(keys []string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) >= maxLimiterEntries {
		for key, e := range l.entries {
			if now.Sub(e.last) > l.lockout {
				delete(l.entries, key)
			}
		}
	}
	for _, key := range keys {
		e := l.entries[key]
		if e == nil {
			if len(l.entries) >= maxLimiterEntries {
				continue // table full of recent failures: existing locks still apply
			}
			e = &limitEntry{}
			l.entries[key] = e
		}
		if now.Sub(e.last) > l.lockout {
			e.failures = 0
		}
		e.failures++
		e.last = now
		if e.failures >= l.max {
			e.until = now.Add(l.lockout)
			e.failures = 0
		}
	}
}

func (l *limiter) reset(keys []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, key := range keys {
		delete(l.entries, key)
	}
}
