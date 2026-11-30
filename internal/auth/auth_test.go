package auth_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/auth"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	_ "modernc.org/sqlite"
)

var ctx = context.Background()

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newService(t *testing.T) (*auth.Service, *clock, func(string)) {
	t.Helper()
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	testutil.Workspace(t, s, "ws-b")
	c := &clock{t: testutil.Clock(0)}
	svc, err := auth.NewService(s, auth.Options{IdleTimeout: 30 * time.Minute, AbsoluteTimeout: 12 * time.Hour,
		KioskMaxTTL: 24 * time.Hour, KioskSessionTTL: time.Hour, MaxFailures: 3, Lockout: 15 * time.Minute,
		PasswordIterations: 1000, Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	tamper := func(stmt string) {
		raw, err := sql.Open("sqlite", s.Path())
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		// The append-only trigger blocks a normal UPDATE.
		if _, err := raw.Exec(stmt); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("audit UPDATE not blocked: %v", err)
		}
		// Bypass the trigger as an attacker with file access would.
		for _, q := range []string{"DROP TRIGGER audit_log_no_update", stmt} {
			if _, err := raw.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	return svc, c, tamper
}

func user(t *testing.T, svc *auth.Service, name string, role auth.Role, ws string) string {
	t.Helper()
	id, err := svc.CreateUser(ctx, "bootstrap", name, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if role != "" {
		if err := svc.Grant(ctx, "bootstrap", id, role, ws); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func TestRBACMatrixDefaultDeny(t *testing.T) {
	admin := auth.Principal{ID: "a", Kind: "user", Bindings: []auth.Binding{{Role: auth.RoleAdmin}}}
	operator := auth.Principal{ID: "o", Kind: "user", Bindings: []auth.Binding{{Role: auth.RoleOperator, Workspace: "ws-a"}}}
	viewer := auth.Principal{ID: "v", Kind: "user", Bindings: []auth.Binding{{Role: auth.RoleViewer, Workspace: "ws-a"}}}
	kiosk := auth.Principal{ID: "k", Kind: "kiosk", Bindings: []auth.Binding{{Role: auth.RoleKiosk, Workspace: "ws-a"}}}
	// A kiosk principal that somehow holds a viewer binding still gets kiosk rights only.
	forged := auth.Principal{ID: "f", Kind: "kiosk", Bindings: []auth.Binding{{Role: auth.RoleViewer, Workspace: "ws-a"}, {Role: auth.RoleAdmin}}}
	anonymous := auth.Principal{}
	cases := []struct {
		p      auth.Principal
		action auth.Action
		ws     string
		want   bool
	}{
		{admin, auth.ActionBackupRestore, "", true},
		{admin, auth.ActionInventoryRead, "ws-b", true},
		{operator, auth.ActionIdentityValuesRead, "ws-a", true},
		{operator, auth.ActionKioskManage, "ws-a", true},
		{operator, auth.ActionInventoryRead, "ws-b", false},
		{operator, auth.ActionAuditRead, "", false},
		{operator, auth.ActionBackupCreate, "ws-a", false},
		{viewer, auth.ActionInventoryRead, "ws-a", true},
		{viewer, auth.ActionSnapshotRead, "ws-a", true},
		{viewer, auth.ActionIdentityValuesRead, "ws-a", false},
		{viewer, auth.ActionReviewRead, "ws-a", false},
		{viewer, auth.ActionConfigWrite, "ws-a", false},
		{viewer, auth.ActionKioskManage, "ws-a", false},
		{kiosk, auth.ActionProjectionRead, "ws-a", true},
		{kiosk, auth.ActionProjectionRead, "ws-b", false},
		{kiosk, auth.ActionInventoryRead, "ws-a", false},
		{kiosk, auth.ActionSnapshotRead, "ws-a", false},
		{forged, auth.ActionInventoryRead, "ws-a", false},
		{forged, auth.ActionAuditRead, "", false},
		{anonymous, auth.ActionProjectionRead, "ws-a", false},
		{viewer, auth.Action("unknown.action"), "ws-a", false},
	}
	for _, c := range cases {
		if got := c.p.Can(c.action, c.ws); got != c.want {
			t.Errorf("%s %s on %q: got %v want %v", c.p.ID, c.action, c.ws, got, c.want)
		}
	}
}

func TestLoginSessionLifecycle(t *testing.T) {
	svc, c, _ := newService(t)
	user(t, svc, "alice", auth.RoleViewer, "ws-a")
	if _, err := svc.Login(ctx, "alice", "wrong password value", "127.0.0.1"); err != auth.ErrInvalidCredentials {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := svc.Login(ctx, "nobody", "correct horse battery", "127.0.0.1"); err != auth.ErrInvalidCredentials {
		t.Fatalf("unknown user must look identical: %v", err)
	}
	session, err := svc.Login(ctx, "ALICE", "correct horse battery", "127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.Authenticate(ctx, session.Token)
	if err != nil || p.Username != "alice" || !p.Can(auth.ActionInventoryRead, "ws-a") {
		t.Fatalf("authenticate: %+v %v", p, err)
	}
	if !svc.CheckCSRF(ctx, p.SessionID, session.CSRF) || svc.CheckCSRF(ctx, p.SessionID, "forged") || svc.CheckCSRF(ctx, p.SessionID, "") {
		t.Fatal("CSRF token check is wrong")
	}
	// Idle timeout.
	c.advance(31 * time.Minute)
	if _, err := svc.Authenticate(ctx, session.Token); !apperr.Is(err, apperr.CodeUnauthenticated) {
		t.Fatalf("idle session accepted: %v", err)
	}
	// Activity keeps a session alive until the absolute limit.
	session, _ = svc.Login(ctx, "alice", "correct horse battery", "127.0.0.2")
	for i := 0; i < 24; i++ { // 24 x 29 min = 11h36m, within 12h
		c.advance(29 * time.Minute)
		if _, err := svc.Authenticate(ctx, session.Token); err != nil {
			t.Fatalf("active session rejected after %d steps: %v", i, err)
		}
	}
	c.advance(29 * time.Minute) // 12h05m > 12h absolute
	if _, err := svc.Authenticate(ctx, session.Token); !apperr.Is(err, apperr.CodeUnauthenticated) {
		t.Fatalf("absolute timeout not enforced: %v", err)
	}
	// Logout revokes.
	session, _ = svc.Login(ctx, "alice", "correct horse battery", "127.0.0.2")
	p, _ = svc.Authenticate(ctx, session.Token)
	if err := svc.Logout(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, session.Token); err == nil {
		t.Fatal("revoked session accepted")
	}
}

func TestGrantAndDisableRevokeExistingSessions(t *testing.T) {
	svc, _, _ := newService(t)
	id := user(t, svc, "bob", auth.RoleViewer, "ws-a")
	session, _ := svc.Login(ctx, "bob", "correct horse battery", "c")
	if err := svc.Grant(ctx, "admin", id, auth.RoleOperator, "ws-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, session.Token); err == nil {
		t.Fatal("session survived a role change")
	}
	session, _ = svc.Login(ctx, "bob", "correct horse battery", "c")
	if err := svc.DisableUser(ctx, "admin", id); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, session.Token); err == nil {
		t.Fatal("disabled user session accepted")
	}
	if _, err := svc.Login(ctx, "bob", "correct horse battery", "c"); err == nil {
		t.Fatal("disabled user logged in")
	}
	if err := svc.Grant(ctx, "admin", id, auth.RoleViewer, ""); err == nil {
		t.Fatal("workspace role without workspace accepted")
	}
	if err := svc.Grant(ctx, "admin", id, auth.RoleAdmin, "ws-a"); err == nil {
		t.Fatal("workspace-scoped admin accepted")
	}
	if _, err := svc.CreateUser(ctx, "admin", "short", "tiny"); err == nil {
		t.Fatal("weak password accepted")
	}
}

func TestLoginLockout(t *testing.T) {
	svc, c, _ := newService(t)
	user(t, svc, "carol", auth.RoleViewer, "ws-a")
	for i := 0; i < 3; i++ {
		svc.Login(ctx, "carol", "wrong password value", "10.0.0.1")
	}
	if _, err := svc.Login(ctx, "carol", "correct horse battery", "10.0.0.9"); !apperr.Is(err, apperr.CodeRateLimited) {
		t.Fatalf("account not locked: %v", err)
	}
	c.advance(16 * time.Minute)
	if _, err := svc.Login(ctx, "carol", "correct horse battery", "10.0.0.9"); err != nil {
		t.Fatalf("lock did not expire: %v", err)
	}
}

func TestKioskCredentialLifecycle(t *testing.T) {
	svc, c, _ := newService(t)
	user(t, svc, "oper", auth.RoleOperator, "ws-a")
	user(t, svc, "viewer", auth.RoleViewer, "ws-a")
	opSession, _ := svc.Login(ctx, "oper", "correct horse battery", "c")
	op, _ := svc.Authenticate(ctx, opSession.Token)
	viewerSession, _ := svc.Login(ctx, "viewer", "correct horse battery", "c")
	viewer, _ := svc.Authenticate(ctx, viewerSession.Token)

	if _, err := svc.IssueKiosk(ctx, viewer, "ws-a", time.Hour); !apperr.Is(err, apperr.CodeForbidden) {
		t.Fatalf("viewer issued kiosk credential: %v", err)
	}
	if _, err := svc.IssueKiosk(ctx, op, "ws-b", time.Hour); !apperr.Is(err, apperr.CodeForbidden) {
		t.Fatalf("operator issued kiosk for another workspace: %v", err)
	}
	if _, err := svc.IssueKiosk(ctx, op, "ws-a", 48*time.Hour); !apperr.Is(err, apperr.CodeBadRequest) {
		t.Fatalf("over-long kiosk ttl accepted: %v", err)
	}
	cred, err := svc.IssueKiosk(ctx, op, "ws-a", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, cred.Token); err == nil {
		t.Fatal("a kiosk credential must not work as a session token")
	}
	kioskSession, err := svc.ExchangeKiosk(ctx, cred.Token, "tv-1")
	if err != nil {
		t.Fatal(err)
	}
	k, err := svc.Authenticate(ctx, kioskSession.Token)
	if err != nil || k.Kind != "kiosk" || !k.Can(auth.ActionProjectionRead, "ws-a") || k.Can(auth.ActionInventoryRead, "ws-a") {
		t.Fatalf("kiosk principal: %+v %v", k, err)
	}
	// Session lifetime never outlives the credential.
	if kioskSession.ExpiresAt.After(cred.ExpiresAt) {
		t.Fatal("kiosk session outlives its credential")
	}
	if err := svc.RevokeKiosk(ctx, op, "ws-b", cred.ID); err == nil {
		t.Fatal("revoked through another workspace path")
	}
	if err := svc.RevokeKiosk(ctx, op, "ws-a", cred.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, kioskSession.Token); err == nil {
		t.Fatal("revoking a kiosk credential must end its sessions")
	}
	if _, err := svc.ExchangeKiosk(ctx, cred.Token, "tv-1"); err == nil {
		t.Fatal("revoked kiosk credential exchanged")
	}
	expiring, _ := svc.IssueKiosk(ctx, op, "ws-a", time.Hour)
	c.advance(61 * time.Minute)
	if _, err := svc.ExchangeKiosk(ctx, expiring.Token, "tv-2"); err == nil {
		t.Fatal("expired kiosk credential exchanged")
	}
}

func TestAuditChainDetectsTamperingAndRedactsSecrets(t *testing.T) {
	svc, _, tamper := newService(t)
	user(t, svc, "dave", auth.RoleViewer, "ws-a")
	svc.Login(ctx, "dave", "wrong password value", "c")
	if err := svc.Audit(ctx, "dave", "ws-a", "test.secret", "obj", "success", map[string]any{"snmp_community": "public", "nested": map[string]any{"password": "x"}, "count": 2}); err != nil {
		t.Fatal(err)
	}
	n, err := svc.VerifyAuditChain(ctx)
	if err != nil || n < 4 {
		t.Fatalf("chain: %d %v", n, err)
	}
	entries, _ := svc.AuditEntries(ctx, 0, 100)
	last := entries[len(entries)-1]
	if last.Detail["snmp_community"] != "[REDACTED]" || last.Detail["nested"].(map[string]any)["password"] != "[REDACTED]" {
		t.Fatalf("secret stored in audit: %+v", last.Detail)
	}
	for _, e := range entries {
		raw := strings.ToLower(e.Action + e.Object)
		if strings.Contains(raw, "correct horse") || strings.Contains(raw, "wrong password") {
			t.Fatal("password text in audit")
		}
	}
	tamper(`UPDATE audit_log SET result='success' WHERE seq=3 AND result='failure'`)
	if _, err := svc.VerifyAuditChain(ctx); !apperr.Is(err, apperr.CodeIntegrity) || !strings.Contains(err.Error(), "seq 3") {
		t.Fatalf("tampering not detected: %v", err)
	}
}
