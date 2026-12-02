package snmp

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
)

// The real-agent tests run against isolated third-party agents started by
// tools/v2/snmp_isolated.sh on loopback: snmpsim (serving the synthetic
// fixtures; the community selects the fixture) and net-snmp snmpd (serving
// its own host MIB). They never contact a field device.

func realSession(t *testing.T, addr, community string) *Session {
	t.Helper()
	s, err := Dial(context.Background(), netip.MustParseAddrPort(addr), Credentials{Version: "2c", Community: community}, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func comparable(r Report) Report {
	r.Started, r.Finished, r.Usage = time.Time{}, time.Time{}, Usage{}
	return r
}

// TestRealSNMPSim reads every fixture from snmpsim and from the in-process
// agent: two independent agent implementations must give the same report.
func TestRealSNMPSim(t *testing.T) {
	addr := os.Getenv("MONITOR_V2_SNMPSIM_ADDR")
	if addr == "" {
		t.Skip("isolated snmpsim not provided")
	}
	for _, name := range []string{"synthetic-cisco-stack", "synthetic-cisco-access", "synthetic-hillstone"} {
		t.Run(name, func(t *testing.T) {
			real := collect(t, realSession(t, addr, name), allCaps())
			local := collect(t, dial(t, agent(t, fixture(t, name+".snmprec")), fastLimits()), allCaps())
			if !reflect.DeepEqual(comparable(real), comparable(local)) {
				a, _ := json.Marshal(comparable(real))
				b, _ := json.Marshal(comparable(local))
				t.Fatalf("snmpsim and the in-process agent disagree:\nsnmpsim: %s\nlocal:   %s", a, b)
			}
			if !real.SystemOK || real.Usage.Requests == 0 {
				t.Fatalf("no data from snmpsim: %+v", real)
			}
			if name == "synthetic-cisco-stack" {
				// B1-R05: hardware placement from a real agent's ENTITY alias
				// mapping and containment tree.
				got, gaps := placement(t, real)
				want := map[int]string{10101: "stack_member:1", 10102: "stack_member:1", 10103: "stack_member:1", 20101: "stack_member:2", 20102: "stack_member:2"}
				if !reflect.DeepEqual(got, want) || len(real.EntityAliases) != 5 || real.EntityAliasStatus != SectionComplete {
					t.Fatalf("B1-R05 placement from snmpsim: %v gaps %v aliases %+v (%s)", got, gaps, real.EntityAliases, real.EntityAliasStatus)
				}
				t.Logf("B1-R05 placement from snmpsim: %v", got)
			}
			t.Logf("%s: sections=%v requests=%d bytes=%d", name, real.Sections, real.Usage.Requests, real.Usage.BytesReceived)
		})
	}
	s := realSession(t, addr, "no-such-fixture")
	lim := DefaultLimits()
	lim.RequestTimeout = 500 * time.Millisecond
	s.lim = lim
	s.g.Timeout = lim.RequestTimeout
	r := collect(t, s, allCaps())
	if r.SystemOK || r.Error != ErrTimeout {
		t.Fatalf("unknown community must time out: %+v", r)
	}
}

// TestRealSnmpd talks to net-snmp's snmpd: real IF-MIB, and sections the
// host agent does not implement must come back unsupported, not empty.
func TestRealSnmpd(t *testing.T) {
	addr, community := os.Getenv("MONITOR_V2_SNMPD_ADDR"), os.Getenv("MONITOR_V2_SNMPD_COMMUNITY")
	if addr == "" || community == "" {
		t.Skip("isolated snmpd not provided")
	}
	r := collect(t, realSession(t, addr, community), allCaps())
	if !r.SystemOK || r.System.SysObjectID == "" || r.System.IfNumber <= 0 {
		t.Fatalf("snmpd system: %+v", r)
	}
	if r.Sections[CapIfMIB].Status != SectionComplete || len(r.Interfaces) != r.System.IfNumber {
		t.Fatalf("snmpd IF-MIB: %+v rows=%d ifNumber=%d", r.Sections[CapIfMIB], len(r.Interfaces), r.System.IfNumber)
	}
	for _, c := range []string{CapStackWise, CapCDP, CapLLDP} {
		if r.Sections[c].Status != SectionUnsupported {
			t.Fatalf("%s on snmpd: %+v", c, r.Sections[c])
		}
	}
	conv := Convert("ws1", "snmp-b1", TargetMeta{Address: "127.0.0.1", Kind: "server", Role: "server"}, r, NewEpochTracker(4))
	if conv.Envelope.Observation.Validate() != nil || !conv.Envelope.Observation.CompleteInterfaces {
		t.Fatalf("snmpd conversion: %+v", conv)
	}
	if conv.Quality != intake.QualityComplete && conv.Quality != intake.QualityPartial {
		t.Fatalf("quality %s", conv.Quality)
	}
	t.Logf("snmpd: sections=%v interfaces=%d requests=%d bytes=%d quality=%s", r.Sections, len(r.Interfaces), r.Usage.Requests, r.Usage.BytesReceived, conv.Quality)
}
