package intake_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/intake"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

var ctx = context.Background()

func env(minute int, quality string, itfs ...identity.Interface) intake.Envelope {
	return intake.Envelope{Workspace: "ws-a", Collector: "collector-1", Quality: quality, Observation: identity.Observation{
		ObservedAt: testutil.Clock(minute), Source: "snmp", ManagementAddress: "192.0.2.120", Hostname: "edge-120",
		Vendor: "cisco", SysObjectID: "1.3.6.1.4.1.9.1.1", Serial: "SER0000120", BootEpoch: "b1", Kind: "switch", Role: "access",
		Interfaces: itfs, CompleteInterfaces: true}}
}

func itf(i int, name string) identity.Interface {
	return identity.Interface{IfIndex: i, Name: name, Type: 6}
}

func count(t *testing.T, s *storage.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.Reader().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setup(t *testing.T) (*intake.Service, *storage.Store, *time.Time) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	now := testutil.Clock(30)
	clock := func() time.Time { return now }
	return intake.New(inventory.New(s).WithClock(clock), intake.DefaultPolicy(), clock), s, &now
}

func TestEnvelopeIsCheckedBeforeAnythingIsApplied(t *testing.T) {
	svc, s, _ := setup(t)
	cases := map[string]func(e *intake.Envelope){
		"unknown source":  func(e *intake.Envelope) { e.Observation.Source = "user-upload" },
		"no workspace":    func(e *intake.Envelope) { e.Workspace = "" },
		"bad collector":   func(e *intake.Envelope) { e.Collector = "Collector One" },
		"bad quality":     func(e *intake.Envelope) { e.Quality = "great" },
		"future":          func(e *intake.Envelope) { e.Observation.ObservedAt = testutil.Clock(40) },
		"too old":         func(e *intake.Envelope) { e.Observation.ObservedAt = testutil.Clock(30 - 25*60) },
		"no boot epoch":   func(e *intake.Envelope) { e.Observation.BootEpoch = "" },
		"oversized":       func(e *intake.Envelope) { e.Observation.Hostname = strings.Repeat("x", 300) },
		"too many ifaces": func(e *intake.Envelope) { e.Observation.Interfaces = make([]identity.Interface, 4097) },
		"bad component":   func(e *intake.Envelope) { e.Observation.Components = []identity.Component{{Class: "psu", Slot: "1"}} },
		"dangling iface": func(e *intake.Envelope) {
			e.Observation.Interfaces = []identity.Interface{{IfIndex: 1, Name: "Gi1/0/1", Component: "module:9"}}
		},
		"other workspace": func(e *intake.Envelope) { e.Workspace = "ws-missing" },
	}
	for name, mutate := range cases {
		e := env(10, intake.QualityComplete, itf(1, "Gi1/0/1"))
		mutate(&e)
		if _, err := svc.Submit(ctx, e); err == nil {
			t.Errorf("%s: accepted", name)
		} else if code := apperr.As(err).Code; code != apperr.CodeBadRequest && code != apperr.CodeNotFound {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM device_observations`); n != 0 {
		t.Fatalf("refused deliveries were logged: %d", n)
	}
}

func TestDuplicateDeliveryAppliesOnce(t *testing.T) {
	svc, s, _ := setup(t)
	e := env(10, intake.QualityComplete, itf(1, "Gi1/0/1"), itf(2, "Gi1/0/2"))
	first, err := svc.Submit(ctx, e)
	if err != nil || first.Ingest.Disposition != inventory.DispositionCreated {
		t.Fatalf("first: %+v %v", first, err)
	}
	events := count(t, s, `SELECT count(*) FROM inventory_events`)
	again, err := svc.Submit(ctx, e)
	if err != nil || again.Ingest.Disposition != inventory.DispositionDuplicate || again.Ingest.ObservationSeq != first.Ingest.ObservationSeq ||
		again.Fingerprint != first.Fingerprint {
		t.Fatalf("duplicate: %+v %v", again, err)
	}
	if count(t, s, `SELECT count(*) FROM device_observations`) != 1 || count(t, s, `SELECT count(*) FROM inventory_events`) != events {
		t.Fatal("a duplicate delivery changed state")
	}
	if count(t, s, `SELECT count(*) FROM device_observations WHERE collector='collector-1' AND quality='complete' AND fingerprint=?`, first.Fingerprint) != 1 {
		t.Fatal("intake metadata not stored")
	}
}

// An incomplete run never marks ports absent; a late delivery is logged as
// late; intake cannot bypass the inventory rules.
func TestQualityAndLateRulesStillApply(t *testing.T) {
	svc, s, _ := setup(t)
	if _, err := svc.Submit(ctx, env(10, intake.QualityComplete, itf(1, "Gi1/0/1"), itf(2, "Gi1/0/2"))); err != nil {
		t.Fatal(err)
	}
	r, err := svc.Submit(ctx, env(12, intake.QualityTimeout, itf(1, "Gi1/0/1")))
	if err != nil || r.Ingest.PortsAbsent != 0 || count(t, s, `SELECT count(*) FROM ports WHERE state='absent'`) != 0 {
		t.Fatalf("timed-out run marked ports absent: %+v %v", r, err)
	}
	r, err = svc.Submit(ctx, env(11, intake.QualityComplete, itf(1, "Gi1/0/1")))
	if err != nil || r.Ingest.Disposition != inventory.DispositionLate || count(t, s, `SELECT count(*) FROM ports WHERE state='absent'`) != 0 {
		t.Fatalf("late complete run: %+v %v", r, err)
	}
	// Weak-only evidence at an address held by a verified device is isolated.
	weak := env(15, intake.QualityComplete, itf(9, "Gi1/0/9"))
	weak.Observation.Serial, weak.Observation.Vendor = "", ""
	r, err = svc.Submit(ctx, weak)
	if err != nil || r.Ingest.Disposition != inventory.DispositionIsolated || count(t, s, `SELECT count(*) FROM ports WHERE name_key='gigabitethernet1/0/9'`) != 0 {
		t.Fatalf("weak evidence reached stable ports: %+v %v", r, err)
	}
}

func TestSizeBound(t *testing.T) {
	s := testutil.Store(t)
	testutil.Workspace(t, s, "ws-a")
	policy := intake.DefaultPolicy()
	policy.MaxBytes = 2048
	clock := func() time.Time { return testutil.Clock(30) }
	svc := intake.New(inventory.New(s), policy, clock)
	var itfs []identity.Interface
	for i := 1; i <= 64; i++ {
		itfs = append(itfs, itf(i, "GigabitEthernet1/0/"+strings.Repeat("9", 3)))
	}
	_, err := svc.Submit(ctx, env(10, intake.QualityComplete, itfs...))
	if err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("oversized observation: %v", err)
	}
}
