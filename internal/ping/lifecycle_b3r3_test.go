package ping

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// B3-R3: a configured non-device target (here a static server) reads live
// samples only inside its current authorization window: samples of a
// previous event before the window opened are never its current RTT, loss
// or trend; the result is unknown until its own samples exist.
func TestB3R3LiveNonDeviceTargetUsesCurrentWindow(t *testing.T) {
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ws-a")
	base := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	now := base
	lbl := map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.41", "instance": "192.0.2.41"}
	// Previous event: samples up to 2 s before the target was configured.
	rd := &promqlFake{series: probes(lbl, base.Add(-time.Minute), base.Add(-2*time.Second), 2*time.Second, always(1), nil, 7)}
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.41", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(Options{Reader: rd, Store: st, ActiveWorkspace: activeWSCheck(st), Now: func() time.Time { return now }})
	rt.Apply([]Config{cfg})
	if err := SyncTargetWindows(context.Background(), st, []Config{cfg}, now); err != nil {
		t.Fatal(err)
	}
	now = base.Add(time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("no view")
	}
	r, _ := v.Target("infra-srv-ping|192.0.2.41")
	if r.State == "up" || r.RTTms != nil || r.Loss != nil {
		t.Fatalf("previous event's samples read as current: %+v", r)
	}
	for _, p := range r.Trend {
		if p.Valid {
			t.Fatalf("previous event's samples in the trend: %+v", r.Trend)
		}
	}
	// Own samples after the window opened.
	rd.mu.Lock()
	rd.series = mergeSeries(rd.series, probes(lbl, base.Add(2*time.Second), base.Add(20*time.Second), 2*time.Second, always(1), nil, 4))
	rd.mu.Unlock()
	now = base.Add(20 * time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v, _ = rt.Get("ws-a")
	if r, _ = v.Target("infra-srv-ping|192.0.2.41"); r.State != "up" || r.RTTms == nil || *r.RTTms != 4 {
		t.Fatalf("own samples: %+v", r)
	}
}

// B3-R3: Apply and the final publication share one commit fence: a
// configuration change (publish stays enabled, only the thresholds
// change) applied while a refresh is inside its final section is never
// overwritten by that refresh's view of the old configuration.
func TestB3R3ApplyDuringFinalSectionNotOverwritten(t *testing.T) {
	st, cs, td, now := r2Setup(t)
	ctx := context.Background()
	if _, err := cs.Create(ctx, &allowGuard{}, "ws-a", CustomChange{Name: ptr("pub"), Group: ptr("Remote"), Kind: ptr(KindIPv4), Address: ptr("1.1.1.1"), Enabled: ptr(true)}, okPolicy); err != nil {
		t.Fatal(err)
	}
	cfg1 := r2Config(t)
	cfg2 := r2Config(t)
	cfg2.LossPct, cfg2.RTTMs = cfg1.LossPct+1, cfg1.RTTMs+10

	var rt *Runtime
	var calls atomic.Int64
	applied := make(chan struct{})
	var atApply string
	active := activeWSCheck(st)
	rt = NewRuntime(Options{Reader: &promqlFake{}, Custom: cs, TargetDir: &td, Now: func() time.Time { return now },
		ActiveWorkspace: func(ctx context.Context, ws string) (bool, error) {
			// The second call is the check inside the final section.
			if calls.Add(1) == 2 {
				go func() {
					rt.Apply([]Config{cfg2})
					atApply = fileText(t, td, "ws-a")
					close(applied)
				}()
				select {
				case <-applied:
				case <-time.After(200 * time.Millisecond):
				}
			}
			return active(ctx, ws)
		}})
	rt.Apply([]Config{cfg1})
	rt.Refresh(ctx, "ws-a")
	<-applied
	if v, ok := rt.Get("ws-a"); ok && (v.RTTMs != cfg2.RTTMs || v.LossPct != cfg2.LossPct) {
		t.Fatalf("view of the replaced configuration published after Apply: rtt %v loss %v", v.RTTMs, v.LossPct)
	}
	// Nothing is written by the old refresh once Apply returned.
	if text := fileText(t, td, "ws-a"); text != atApply {
		t.Fatalf("file rewritten by the refresh of the replaced configuration after Apply:\nat Apply: %q\nnow: %q", atApply, text)
	}
}
