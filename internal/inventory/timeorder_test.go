package inventory_test

import (
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// R-08: whole seconds, fractions of different precision, equal instants
// and out-of-order arrival keep last_seen_at and the live view together.
func TestFractionalSecondsKeepLastSeenAndLiveViewTogether(t *testing.T) {
	repo, _ := setup(t)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	obs := func(at time.Time, boot string) identity.Observation {
		return identity.Observation{ObservedAt: at, Source: "s", ManagementAddress: "192.0.2.9", Hostname: "p", BootEpoch: boot,
			Kind: "switch", Role: "access", Interfaces: []identity.Interface{itf(1, "Gi1/0/1", 6)}}
	}
	id := ingest(t, repo, "ws-a", obs(base, "b0")).Decision.DeviceID
	steps := []struct {
		at   time.Time
		boot string
		late bool
	}{
		{base.Add(500 * time.Millisecond), "b1", false},  // 10:00:00.5 after 10:00:00
		{base.Add(500 * time.Millisecond), "b2", false},  // equal instant: accepted (>=)
		{base.Add(time.Second), "b3", false},             // whole second after a fraction
		{base.Add(1000000001), "b4", false},              // one nanosecond later
		{base.Add(750 * time.Millisecond), "late", true}, // out of order
		{base.Add(1000000001), "b5", false},              // equal again
		{base.Add(2*time.Second + 120*time.Millisecond), "b6", false},
		{base.Add(2*time.Second + 12*time.Millisecond), "late", true}, // fewer digits, earlier
	}
	want := "b0"
	wantAt := base
	for i, s := range steps {
		res := ingest(t, repo, "ws-a", obs(s.at, s.boot))
		if s.late != (res.Disposition == inventory.DispositionLate) {
			t.Fatalf("step %d: disposition %s, late=%v", i, res.Disposition, s.late)
		}
		if !s.late {
			want, wantAt = s.boot, s.at
		}
		d := device(t, repo, "ws-a", id)
		if d.LastSeenAt == nil || *d.LastSeenAt != timefmt.Format(wantAt) || d.Live.ObservedAt != *d.LastSeenAt || d.Live.BootEpoch != want {
			t.Fatalf("step %d: last_seen %v, live %s/%s; want %s/%s", i, *d.LastSeenAt, d.Live.ObservedAt, d.Live.BootEpoch, timefmt.Format(wantAt), want)
		}
	}
}

// Link expiry within the same second: expires at a whole second, checked
// half a second later, must expire.
func TestLinkExpiryWithinTheSameSecond(t *testing.T) {
	repo, _ := setup(t)
	a := ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.1", "02:00:00:00:00:0a", "Gi1/0/1"))
	ingest(t, repo, "ws-a", chassisObs(0, "192.0.2.2", "02:00:00:00:00:0b", "Gi1/0/24"))
	seen := testutil.Clock(1)
	if _, err := repo.IngestLink(ctx, "ws-a", inventory.LinkObservation{ObservedAt: seen, Source: "lldp", LocalDeviceID: a.Decision.DeviceID,
		LocalPort: "Gi1/0/1", RemoteChassisID: "02:00:00:00:00:0b", RemotePort: "Gi1/0/24", HoldTime: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if n, _ := repo.ExpireLinks(ctx, "ws-a", seen.Add(time.Minute-time.Nanosecond)); n != 0 {
		t.Fatal("expired before its time")
	}
	if n, err := repo.ExpireLinks(ctx, "ws-a", seen.Add(time.Minute+500*time.Millisecond)); err != nil || n != 1 {
		t.Fatalf("a link expired half a second ago must expire: %d %v", n, err)
	}
}
