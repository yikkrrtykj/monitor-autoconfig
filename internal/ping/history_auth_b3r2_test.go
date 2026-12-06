package ping

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// hookRange runs hook once, at the first Prometheus history read.
type hookRange struct {
	inner RangeReader
	once  sync.Once
	hook  func()
}

func (h *hookRange) QueryRawSamples(ctx context.Context, q string, at time.Time) ([]prom.RawSeries, error) {
	h.once.Do(h.hook)
	return h.inner.QueryRawSamples(ctx, q, at)
}

func (h *hookRange) QueryRange(ctx context.Context, q string, s, e time.Time, step time.Duration) ([]prom.RawSeries, error) {
	h.once.Do(h.hook)
	return h.inner.QueryRange(ctx, q, s, e, step)
}

// seedPlayerWindow persists a player probe authorization window (B3-R3:
// the probe window, not the physical seat binding, authorizes history).
func seedPlayerWindow(t *testing.T, st *storage.Store, ws string, ip string, from time.Time, to *time.Time) {
	t.Helper()
	var vTo sql.NullString
	if to != nil {
		vTo = sql.NullString{String: timefmt.Format(*to), Valid: true}
	}
	if err := st.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO ping_target_windows (workspace_id, target_key, address, valid_from, valid_to)
			VALUES (?, ?, ?, ?, ?)`, ws, "player-ping|"+ip, ip, timefmt.Format(from), vTo)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func segMaxRTT(t *testing.T, res HistoryResult) []float64 {
	t.Helper()
	var out []float64
	for _, s := range res.Series[0].Segments {
		if s.Stats.RTTMaxMs != nil {
			out = append(out, *s.Stats.RTTMaxMs)
		}
	}
	return out
}

// B3-R2-3 / B3-R3: a player target's history covers only its probe windows,
// never the whole range because of its current address.
func TestB3R2PlayerHistoryLimitedToBindingWindows(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	aTo := base.Add(20 * m)
	seedPlayerWindow(t, st, "ws-a", "10.10.1.21", base.Add(10*m), &aTo)
	seedPlayerWindow(t, st, "ws-b", "10.10.1.21", aTo, nil)
	l := map[string]string{"job": "player-ping", "instance": "10.10.1.21"}
	rd := &rangeFake{series: mergeSeries(
		probes(l, base.Add(m), base.Add(9*m), m, always(1), nil, 50),
		probes(l, base.Add(11*m), base.Add(19*m), m, always(1), nil, 3),
		probes(l, aTo, base.Add(29*m), m, always(1), nil, 99))}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	tgt := Result{Target: Target{Key: "player-ping|10.10.1.21", Job: "player-ping", Category: CategoryPlayer, Address: "10.10.1.21", Origin: OriginPlayer, Scope: "ok"}}
	res, err := h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: qnow},
		func(string) time.Duration { return m })
	if err != nil {
		t.Fatal(err)
	}
	rtts := segMaxRTT(t, res)
	if len(rtts) == 0 {
		t.Fatal("binding window history missing")
	}
	for _, v := range rtts {
		if v != 3 {
			t.Fatalf("samples outside the probe window (another event or holder) read: %v", rtts)
		}
	}
	if len(res.Series[0].Unattributed) == 0 {
		t.Fatal("unprovable ranges not reported as unattributed")
	}
}

// B3-R2-3: a configured non-device target without a persisted
// authorization window has no history to read.
func TestB3R2ConfiguredTargetWithoutWindowUnattributed(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	l := map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.40", "instance": "192.0.2.40"}
	rd := &rangeFake{series: probes(l, base.Add(m), base.Add(29*m), m, always(1), nil, 7)}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	tgt := Result{Target: Target{Key: "infra-srv-ping|192.0.2.40", Job: "infra-srv-ping", Category: CategoryServer, Address: "192.0.2.40", Origin: OriginConfigured, Scope: "ok"}}
	res, err := h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: qnow},
		func(string) time.Duration { return m })
	if err != nil {
		t.Fatal(err)
	}
	if rtts := segMaxRTT(t, res); len(rtts) != 0 {
		t.Fatalf("history read without an authorization window: %v", rtts)
	}
}

// B3-R2-3: a device binding ending exactly at the requested end excludes
// the next holder's sample at that instant.
func TestB3R2DeviceHistoryExclusiveEndAtRequestEnd(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	testutil.Workspace(t, st, "ws-b")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	end := base.Add(10 * m)
	seedDeviceB0(t, st, "ws-a", "dev-x", "router", "core", "verified", "active", "198.51.100.70", base, &end)
	// The next holder is not a B0 device: only the exclusive end of the
	// binding keeps its sample out.
	seedPlayerWindow(t, st, "ws-b", "198.51.100.70", end, nil)
	l := map[string]string{"job": "infra-core-ping", "target_ip": "198.51.100.70", "instance": "198.51.100.70"}
	rd := &rangeFake{series: mergeSeries(
		probes(l, base.Add(m), base.Add(9*m), m, always(1), nil, 3),
		probes(l, end, end, m, always(1), nil, 99))}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	res, err := h.Read(context.Background(), "ws-a", nil, HistoryRequest{Keys: []string{"device:dev-x:infra-core-ping"}, Start: base, End: end},
		func(string) time.Duration { return m })
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range segMaxRTT(t, res) {
		if v != 3 {
			t.Fatalf("next holder's sample at the binding end read: %v", segMaxRTT(t, res))
		}
	}
}

// B3-R2-3: the actual windows are recomputed after the Prometheus read: a
// binding closed during the read fails the read instead of returning data
// of a window that no longer holds.
func TestB3R2HistoryWindowsRevalidatedAfterRead(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	seedPlayerWindow(t, st, "ws-a", "10.10.1.22", base, nil)
	l := map[string]string{"job": "player-ping", "instance": "10.10.1.22"}
	inner := &rangeFake{series: probes(l, base.Add(m), base.Add(29*m), m, always(1), nil, 3)}
	rd := &hookRange{inner: inner, hook: func() {
		if err := st.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE ping_target_windows SET valid_to=? WHERE workspace_id='ws-a' AND valid_to IS NULL`, timefmt.Format(base.Add(5*m)))
			return err
		}); err != nil {
			t.Error(err)
		}
	}}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	tgt := Result{Target: Target{Key: "player-ping|10.10.1.22", Job: "player-ping", Category: CategoryPlayer, Address: "10.10.1.22", Origin: OriginPlayer, Scope: "ok"}}
	_, err := h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: qnow},
		func(string) time.Duration { return m })
	if apperr.As(err).Code != apperr.CodeConflict {
		t.Fatalf("history returned although its window changed during the read: %v", err)
	}
}

// B3-R2-3: configured target windows open on apply and close on removal;
// history reads exactly the window, with the rest unattributed.
func TestB3R2ConfiguredTargetWindowsSyncAndHistory(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.41", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := Validate("ws-a", WorkspaceFile{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, step := range []struct {
		at  time.Time
		cfg Config
	}{{base.Add(10 * m), cfg}, {base.Add(12 * m), cfg}, {base.Add(20 * m), empty}} {
		if err := SyncTargetWindows(ctx, st, []Config{step.cfg}, step.at); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := st.Reader().QueryRow(`SELECT count(*) FROM ping_target_windows WHERE workspace_id='ws-a' AND valid_to IS NOT NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("windows: %d %v", n, err)
	}
	l := map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.41", "instance": "192.0.2.41"}
	rd := &rangeFake{series: mergeSeries(
		probes(l, base.Add(m), base.Add(9*m), m, always(1), nil, 50),
		probes(l, base.Add(10*m), base.Add(19*m), m, always(1), nil, 4),
		probes(l, base.Add(20*m), base.Add(29*m), m, always(1), nil, 60))}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	tgt := Result{Target: Target{Key: "infra-srv-ping|192.0.2.41", Job: "infra-srv-ping", Category: CategoryServer, Address: "192.0.2.41", Origin: OriginConfigured, Scope: "ok"}}
	res, err := h.Read(ctx, "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: qnow}, func(string) time.Duration { return m })
	if err != nil {
		t.Fatal(err)
	}
	rtts := segMaxRTT(t, res)
	if len(rtts) != 1 || rtts[0] != 4 {
		t.Fatalf("history outside the configured window: %v", rtts)
	}
	if u := res.Series[0].Unattributed; len(u) != 2 || u[0].To != timefmt.Format(base.Add(10*m)) || u[1].From != timefmt.Format(base.Add(20*m)) {
		t.Fatalf("unattributed ranges: %+v", u)
	}
	// CSV carries the same contract: the unproven ranges are listed, empty.
	var b strings.Builder
	if err := WriteCSV(&b, res); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(b.String(), ",unattributed,"); n != 2 {
		t.Fatalf("CSV unattributed rows: %d\n%s", n, b.String())
	}
}

// B3-R2-3: a Singleflight waiter revalidates the windows itself: a window
// changed during the shared read fails the leader and the waiter alike.
func TestB3R2SingleflightWaiterRevalidates(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	m := time.Minute
	seedPlayerWindow(t, st, "ws-a", "10.10.1.23", base, nil)
	l := map[string]string{"job": "player-ping", "instance": "10.10.1.23"}
	inner := &rangeFake{series: probes(l, base.Add(m), base.Add(29*m), m, always(1), nil, 3)}
	started, release := make(chan struct{}), make(chan struct{})
	rd := &hookRange{inner: inner, hook: func() {
		close(started)
		<-release
		if err := st.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE ping_target_windows SET valid_to=? WHERE workspace_id='ws-a' AND valid_to IS NULL`, timefmt.Format(base.Add(5*m)))
			return err
		}); err != nil {
			t.Error(err)
		}
	}}
	qnow := base.Add(30 * m)
	h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
		Timeout: 5 * time.Second, Now: func() time.Time { return qnow }}
	h.Init()
	tgt := Result{Target: Target{Key: "player-ping|10.10.1.23", Job: "player-ping", Category: CategoryPlayer, Address: "10.10.1.23", Origin: OriginPlayer, Scope: "ok"}}
	read := func() error {
		_, err := h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: qnow},
			func(string) time.Duration { return m })
		return err
	}
	errs := make(chan error, 2)
	go func() { errs <- read() }()
	<-started
	go func() { errs <- read() }()
	for i := 0; i < 500 && h.Stats().FlightsMerged == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	if h.Stats().FlightsMerged == 0 {
		t.Fatal("second read did not join the flight")
	}
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errs; apperr.As(err).Code != apperr.CodeConflict {
			t.Fatalf("read %d returned data of a changed window: %v", i, err)
		}
	}
}
