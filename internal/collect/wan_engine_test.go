package collect

import (
	"context"
	"database/sql"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/snmp/snmptest"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

type wanSink struct {
	mu      sync.Mutex
	want    string
	reports []infra.WANReport
	// atSubmit, when set, observes the database at the moment of the
	// hand-over (B2-R03 ordering).
	atSubmit func(rep infra.WANReport) string
	seen     []string
}

var sinkState string

func (s *wanSink) WantsWAN(ws, target string) bool { return ws == "ws-a" && target == s.want }
func (s *wanSink) SubmitWAN(ws string, rep infra.WANReport) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports = append(s.reports, rep)
	if s.atSubmit != nil {
		s.seen = append(s.seen, s.atSubmit(rep))
	}
	return true
}
func (s *wanSink) last() (infra.WANReport, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.reports) == 0 {
		return infra.WANReport{}, 0
	}
	return s.reports[len(s.reports)-1], len(s.reports)
}

// The B1 collector reads the WAN tables of a real UDP agent (synthetic
// Hillstone fixture, fixtures/v2/b2-infra) and the engine hands the
// evidence to the infra runtime inside the commit window; V1-equivalent
// discovery finds the two public lines and not the inside interface.
func TestEngineWANDiscoveryEndToEnd(t *testing.T) {
	store := testutil.Store(t)
	testutil.Workspace(t, store, "ws-a")
	e, _, _ := newEngine(t, store, 2*time.Second)
	f, err := os.Open(filepath.Join("..", "..", "fixtures", "v2", "b2-infra", "synthetic-hillstone-wan.snmprec"))
	if err != nil {
		t.Fatal(err)
	}
	table, err := snmptest.ParseSnmprec(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := snmptest.Listen("127.0.0.5:0", community, table)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agent.Close() })
	ap := netip.MustParseAddrPort(agent.Addr().String())
	sink := &wanSink{want: ap.Addr().String()}
	// B2-R03: at the hand-over the run's identity intake has committed: the
	// device holding the address is already in the database, so a first
	// discovery carries it.
	sink.atSubmit = func(rep infra.WANReport) string {
		var dev string
		_ = store.Read(context.Background(), func(tx *sql.Tx) error {
			var st string
			err := tx.QueryRow(`SELECT m.device_id, d.identity_state FROM management_addresses m JOIN devices d ON d.workspace_id=m.workspace_id AND d.id=m.device_id WHERE m.workspace_id='ws-a' AND m.address=? AND m.valid_to IS NULL`, rep.Target).Scan(&dev, &st)
			sinkState = st
			return err
		})
		return dev
	}
	e.d.WAN = sink
	caps, _ := snmp.ParseCapabilities([]string{"ifmib", "wan"})
	tg := Target{Address: ap.Addr(), Port: ap.Port(), Kind: "firewall", Role: "firewall", Credential: snmp.Credentials{Version: "2c", Community: community},
		CredentialName: "c", Capabilities: caps, InventoryPeriod: 150 * time.Millisecond, FDBPeriod: time.Hour}
	if err := e.Apply(context.Background(), Plan{Workspaces: []Workspace{{ID: "ws-a", Targets: []Target{tg}}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "wan report", func() bool { _, n := sink.last(); return n > 0 })
	sink.mu.Lock()
	first, firstSeen := sink.reports[0], sink.seen[0]
	sink.mu.Unlock()
	if firstSeen == "" || first.DeviceID != firstSeen && first.DeviceID != "" {
		t.Fatalf("first discovery handed over before its identity intake: db %q report %+v", firstSeen, first.DeviceID)
	}
	if first.Confirmed != (first.DeviceID != "") || !first.Confirmed && first.Reason == "" {
		t.Fatalf("confirmation without a device or no reason: %+v %s", first.Confirmed, first.Reason)
	}
	t.Logf("first discovery: confirmed=%v reason=%q identity=%s", first.Confirmed, first.Reason, sinkState)
	// Once the identity is verified, a later run is confirmed and carries
	// the device the database shows.
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE devices SET identity_state='verified' WHERE workspace_id='ws-a' AND id=?`, firstSeen)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "confirmed wan report", func() bool { r, _ := sink.last(); return r.Confirmed })
	if r, _ := sink.last(); r.DeviceID != firstSeen || r.Reason != "" {
		t.Fatalf("confirmed report %q %q", r.DeviceID, r.Reason)
	}
	rep, _ := sink.last()
	if !rep.Complete || rep.Error != "" || len(rep.Evidence.Addresses) != 3 || len(rep.Evidence.Routes) != 2 {
		t.Fatalf("report %+v", rep)
	}
	lines := infra.DiscoverWAN(rep.Interfaces, rep.Evidence, infra.DefaultWANKeywords, infra.ManualMetadata{}, rep.Target)
	if len(lines) != 2 || lines[0].Gateway == "" || lines[1].Gateway == "" {
		t.Fatalf("lines %+v", lines)
	}
	if st := e.Status(); st.Counters["wan_reports"] == 0 {
		t.Fatalf("counters %+v", st.Counters)
	}
}
