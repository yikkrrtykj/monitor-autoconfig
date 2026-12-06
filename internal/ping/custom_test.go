package ping

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
)

type allowGuard struct {
	deny   bool
	audits []string
}

func (g *allowGuard) Authorize(context.Context, *sql.Tx, string) error {
	if g.deny {
		return apperr.New(apperr.CodeForbidden, "forbidden")
	}
	return nil
}

func (g *allowGuard) Audit(_ context.Context, _ *sql.Tx, _, action, _, _ string, _ map[string]any) (int64, error) {
	g.audits = append(g.audits, action)
	return int64(len(g.audits)), nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }

func newCustomStore(t *testing.T) (*CustomStore, *clock) {
	t.Helper()
	ctx := context.Background()
	st, err := storage.Open(ctx, filepath.Join(t.TempDir(), "v2.db"), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		for _, id := range []string{"w1", "w2"} {
			if _, err := tx.Exec(`INSERT INTO workspaces (id, name, mode, status, created_at) VALUES (?, ?, 'live', 'active', '2026-11-30T00:00:00Z')`, id, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	return &CustomStore{Store: st, Now: c.now}, c
}

func sp(s string) *string { return &s }
func bp(b bool) *bool     { return &b }

func code(err error) string {
	var e *apperr.Error
	if errors.As(err, &e) {
		return e.Message
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

var openPolicy = AddressPolicy{}.Check

func TestCustomCRUDRevisionsAndPolicy(t *testing.T) {
	s, _ := newCustomStore(t)
	ctx := context.Background()
	g := &allowGuard{}
	ipT, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("DNS"), Group: sp("Remote"), Kind: sp(KindIPv4), Address: sp("8.8.8.8")}, openPolicy)
	if err != nil || !ValidCustomID(ipT.ID) || ipT.Revision != 1 || !ipT.Enabled {
		t.Fatalf("create: %+v %v", ipT, err)
	}
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("dup"), Group: sp("Remote"), Kind: sp(KindIPv4), Address: sp("8.8.8.8")}, openPolicy); code(err) != "custom_ping_duplicate_target" {
		t.Fatalf("duplicate: %v", err)
	}
	// Same address in another Workspace is independent.
	if _, err := s.Create(ctx, g, "w2", CustomChange{Name: sp("DNS"), Group: sp("Remote"), Kind: sp(KindIPv4), Address: sp("8.8.8.8")}, openPolicy); err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]string{"127.0.0.1": PolicyReserved, "198.18.0.1": PolicyOutsideAllowed, "224.0.0.1": PolicyReserved} {
		if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("x"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp(addr)}, openPolicy); code(err) != want {
			t.Errorf("%s: %v, want %s", addr, err, want)
		}
	}
	taken := AddressPolicy{Taken: map[netip.Addr]string{netip.MustParseAddr("10.1.1.1"): "infra-core-ping"}, Reserved: []netip.Prefix{netip.MustParsePrefix("10.9.0.0/16")}}
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("x"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp("10.1.1.1")}, taken.Check); code(err) != PolicyDuplicate {
		t.Fatalf("taken: %v", err)
	}
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("x"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp("10.9.3.3")}, taken.Check); code(err) != PolicyDuplicate {
		t.Fatalf("player network: %v", err)
	}
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("x"), Group: sp("Bad"), Kind: sp(KindIPv4), Address: sp("1.1.1.1")}, openPolicy); code(err) != "custom_ping_invalid_group" {
		t.Fatalf("group: %v", err)
	}
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("x"), Group: sp("Other"), Kind: sp(KindDNS), Address: sp("a.example.com"), PrivateCIDRs: &[]string{"8.8.8.0/24"}}, openPolicy); code(err) != "custom_ping_private_cidr_outside_rfc1918" {
		t.Fatalf("private cidrs: %v", err)
	}
	dnsT, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("svc"), Group: sp("Server"), Kind: sp(KindDNS), Address: sp("Svc.Example.com"), PrivateCIDRs: &[]string{"10.20.0.0/16"}}, openPolicy)
	if err != nil || dnsT.Address != "svc.example.com" || dnsT.Revision != 2 {
		t.Fatalf("dns create: %+v %v", dnsT, err)
	}
	// Rename: revision moves, endpoint revision does not.
	up, err := s.Update(ctx, g, "w1", dnsT.ID, dnsT.Revision, CustomChange{Name: sp("svc2")}, openPolicy)
	if err != nil || up.Revision != 3 || up.EndpointRevision != dnsT.EndpointRevision {
		t.Fatalf("rename: %+v %v", up, err)
	}
	if _, err := s.Update(ctx, g, "w1", dnsT.ID, dnsT.Revision, CustomChange{Name: sp("late")}, openPolicy); code(err) != "custom_ping_revision_conflict" {
		t.Fatalf("stale revision: %v", err)
	}
	up2, err := s.Update(ctx, g, "w1", dnsT.ID, up.Revision, CustomChange{PrivateCIDRs: &[]string{"10.30.0.0/16"}}, openPolicy)
	if err != nil || up2.EndpointRevision != up2.Revision {
		t.Fatalf("endpoint change: %+v %v", up2, err)
	}
	if _, err := s.Create(ctx, &allowGuard{deny: true}, "w1", CustomChange{Name: sp("x"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp("1.0.0.1")}, openPolicy); code(err) != "forbidden" {
		t.Fatalf("denied guard must abort: %v", err)
	}
	if err := s.Delete(ctx, g, "w1", ipT.ID, ipT.Revision); err != nil {
		t.Fatal(err)
	}
	ts, _, rev, err := s.Load(ctx, "w1")
	if err != nil || len(ts) != 1 || rev != 5 {
		t.Fatalf("load: %d targets rev %d %v", len(ts), rev, err)
	}
	if len(g.audits) != 6 {
		t.Fatalf("every successful write is audited: %v", g.audits)
	}
}

func TestCustomActiveBound(t *testing.T) {
	s, _ := newCustomStore(t)
	ctx := context.Background()
	g := &allowGuard{}
	for i := 0; i < MaxCustomActive; i++ {
		a := netip.AddrFrom4([4]byte{1, 1, byte(i / 250), byte(i%250 + 1)}).String()
		if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("t"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp(a)}, openPolicy); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("t"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp("2.2.2.2")}, openPolicy); code(err) != "custom_ping_target_limit" {
		t.Fatalf("active bound: %v", err)
	}
	// Disabled targets do not count against the active bound.
	if _, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("t"), Group: sp("Other"), Kind: sp(KindIPv4), Address: sp("2.2.2.2"), Enabled: bp(false)}, openPolicy); err != nil {
		t.Fatal(err)
	}
}

func ans(ttl uint32, at time.Time, ips ...string) Answer {
	out := Answer{TTL: ttl, StartedAt: at}
	for _, s := range ips {
		out.IPs = append(out.IPs, netip.MustParseAddr(s))
	}
	return out
}

func dueOne(t *testing.T, s *CustomStore, now time.Time) Ticket {
	t.Helper()
	tk, err := s.Due(context.Background(), "w1", now, 8)
	if err != nil || len(tk) != 1 {
		t.Fatalf("due: %v %v", tk, err)
	}
	return tk[0]
}

func TestDNSGenerationsFenceAndHistory(t *testing.T) {
	s, c := newCustomStore(t)
	ctx := context.Background()
	g := &allowGuard{}
	tg, err := s.Create(ctx, g, "w1", CustomChange{Name: sp("svc"), Group: sp("Server"), Kind: sp(KindDNS), Address: sp("svc.example.com"), PrivateCIDRs: &[]string{"10.20.0.0/16"}}, openPolicy)
	if err != nil {
		t.Fatal(err)
	}
	pol := AddressPolicy{}
	// 1. First answer opens generation 1; the lowest acceptable IP wins,
	// a private answer outside the target's private CIDRs is dropped.
	tk := dueOne(t, s, c.t)
	st, out, err := s.Commit(ctx, tk, ans(100, c.t, "10.99.0.1", "203.0.113.20", "9.9.9.9", "8.8.4.4"), pol)
	if err != nil || out != CommitApplied || st.Status != DNSOK || st.IP != "8.8.4.4" || st.Generation != 1 || len(st.IPs) != 2 {
		t.Fatalf("first: %+v %s %v", st, out, err)
	}
	if st.NextRefreshAt.Sub(c.t) != 80*time.Second {
		t.Fatalf("refresh = ttl*0.8: %v", st.NextRefreshAt.Sub(c.t))
	}
	// Not due before the refresh time.
	if tks, _ := s.Due(ctx, "w1", c.t.Add(time.Minute), 8); len(tks) != 0 {
		t.Fatalf("not due yet: %v", tks)
	}
	// 2. A stale ticket (state changed meanwhile) is dropped.
	c.add(90 * time.Second)
	tk2 := dueOne(t, s, c.t)
	if _, out, _ := s.Commit(ctx, tk2, ans(100, c.t, "8.8.4.4", "203.0.113.20"), pol); out != CommitApplied {
		t.Fatal("refresh")
	}
	if _, out, _ := s.Commit(ctx, tk2, ans(100, c.t, "1.1.1.1"), pol); out != CommitStale {
		t.Fatal("a ticket must commit at most once")
	}
	// 3. Same address set: generation unchanged.
	_, states, _, _ := s.Load(ctx, "w1")
	if states[tg.ID].Generation != 1 {
		t.Fatalf("no new generation for the same address: %+v", states[tg.ID])
	}
	// 4. Previous address still offered -> kept even if not the lowest.
	c.add(90 * time.Second)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(100, c.t, "1.0.0.1", "8.8.4.4"), pol)
	if st.IP != "8.8.4.4" || st.Generation != 1 {
		t.Fatalf("prefer previous: %+v", st)
	}
	// 5. Transient failure while the lease is valid -> DNS_STALE keeps IP.
	c.add(90 * time.Second)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), Answer{Err: DNSErrTimeout, StartedAt: c.t}, pol)
	if st.Status != DNSStale || st.IP != "8.8.4.4" || st.Failures != 1 || st.NextRefreshAt.Sub(c.t) != 30*time.Second || st.Error != DNSErrTimeout {
		t.Fatalf("stale on failure: %+v", st)
	}
	// 6. Failure after expiry -> DNS_ERROR, window closed, backoff grows.
	c.add(200 * time.Second)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), Answer{Err: DNSErrServFail, StartedAt: c.t}, pol)
	if st.Status != DNSError || st.IP != "" || st.Generation != 0 || st.Failures != 2 || st.NextRefreshAt.Sub(c.t) != time.Minute {
		t.Fatalf("error after expiry: %+v", st)
	}
	// 7. Recovery opens a new generation even for the same address.
	c.add(time.Minute)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(100, c.t, "8.8.4.4"), pol)
	if st.Generation != 2 || !st.ActivatedAt.Equal(c.t) {
		t.Fatalf("recovery generation: %+v", st)
	}
	// 8. Policy: every answer is taken / blocked -> POLICY_BLOCKED.
	c.add(90 * time.Second)
	taken := AddressPolicy{Taken: map[netip.Addr]string{netip.MustParseAddr("8.8.4.4"): "infra-core-ping"}}
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(100, c.t, "8.8.4.4", "127.0.0.1"), taken)
	if st.Status != DNSPolicyBlocked || st.IP != "" || st.Generation != 0 {
		t.Fatalf("policy: %+v", st)
	}
	// 9. TTL 0 and an answer already expired are errors.
	c.add(30 * time.Second)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(0, c.t, "8.8.8.8"), pol)
	if st.Error != DNSErrTTLZero {
		t.Fatalf("ttl zero: %+v", st)
	}
	c.add(time.Minute)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(5, c.t.Add(-10*time.Second), "8.8.8.8"), pol)
	if st.Error != DNSErrTTLExpired {
		t.Fatalf("ttl expired (TTL counted from query start): %+v", st)
	}
	// 10. Endpoint change: the in-flight ticket for the old endpoint is
	// dropped; the new endpoint starts a new generation.
	c.add(5 * time.Minute)
	old := dueOne(t, s, c.t)
	ts, _, _, _ := s.Load(ctx, "w1")
	if _, err := s.Update(ctx, g, "w1", tg.ID, ts[0].Revision, CustomChange{Kind: sp(KindDNS), Address: sp("svc2.example.com")}, openPolicy); err != nil {
		t.Fatal(err)
	}
	if _, out, _ := s.Commit(ctx, old, ans(100, c.t, "9.9.9.9"), pol); out != CommitStale {
		t.Fatal("old endpoint answer must be dropped")
	}
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(100, c.t, "9.9.9.9"), pol)
	if st.Generation != 3 || st.Address != "svc2.example.com" {
		t.Fatalf("new endpoint: %+v", st)
	}
	// History: three windows, each closed before the next opens, never
	// overlapping, with sample_not_before = start.
	h, more, err := s.History(ctx, "w1", tg.ID, 0)
	if err != nil || more || len(h) != 3 {
		t.Fatalf("history: %+v %v", h, err)
	}
	for i, sg := range h {
		if sg.SampleNotBefore == nil || *sg.SampleNotBefore != sg.Start {
			t.Fatalf("segment %d: %+v", i, sg)
		}
		if i < 2 && (sg.End == nil || *sg.End > h[i+1].Start) {
			t.Fatalf("segment %d not closed before next: %+v", i, sg)
		}
	}
	// 11. Disable: no longer due; deleting keeps history.
	ts, _, _, _ = s.Load(ctx, "w1")
	if err := s.Delete(ctx, g, "w1", tg.ID, ts[0].Revision); err != nil {
		t.Fatal(err)
	}
	if h, _, _ := s.History(ctx, "w1", tg.ID, 0); len(h) != 3 || h[2].End == nil {
		t.Fatalf("history kept and closed after delete: %+v", h)
	}
}

func TestGenerationNeverReusedAfterRetention(t *testing.T) {
	s, c := newCustomStore(t)
	ctx := context.Background()
	if _, err := s.Create(ctx, &allowGuard{}, "w1", CustomChange{Name: sp("a"), Group: sp("Other"), Kind: sp(KindDNS), Address: sp("a.example.com")}, openPolicy); err != nil {
		t.Fatal(err)
	}
	st, _, _ := s.Commit(ctx, dueOne(t, s, c.t), ans(60, c.t, "1.1.1.1"), AddressPolicy{})
	c.add(time.Minute)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(60, c.t, "1.0.0.1"), AddressPolicy{})
	if st.Generation != 2 {
		t.Fatalf("gen %d", st.Generation)
	}
	// Eight days later: generation 1 is pruned, the next is still 3+.
	c.add(8 * 24 * time.Hour)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(60, c.t, "1.1.1.1"), AddressPolicy{})
	c.add(time.Minute)
	st, _, _ = s.Commit(ctx, dueOne(t, s, c.t), ans(60, c.t, "1.0.0.1"), AddressPolicy{})
	if st.Generation != 4 {
		t.Fatalf("generation reused after pruning: %+v", st)
	}
	var n int
	_ = s.Store.Reader().QueryRow(`SELECT count(*) FROM dns_generations WHERE workspace_id='w1' AND generation=1`).Scan(&n)
	if n != 0 {
		t.Fatal("retention not applied")
	}
}
