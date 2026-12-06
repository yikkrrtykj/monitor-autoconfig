package ping

import (
	"context"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B3-R2-4: valid_until follows the real sample time and the target's fresh
// age, not the computation time.
func TestB3R2ValidUntilFollowsSampleTime(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	last := now.Add(-8 * time.Second)
	rd := &promqlFake{series: probes(map[string]string{"job": "infra-srv-ping", "target_ip": "192.0.2.40", "instance": "192.0.2.40"},
		now.Add(-time.Minute), last, 2*time.Second, always(1), nil, 4)}
	cfg, err := Validate("ws-a", WorkspaceFile{Targets: []TargetFile{{Job: "infra-srv-ping", Address: "192.0.2.40", Name: "srv"}}})
	if err != nil {
		t.Fatal(err)
	}
	clk := now
	rt := NewRuntime(Options{Reader: rd, Now: func() time.Time { return clk }})
	rt.Apply([]Config{cfg})
	rt.Refresh(context.Background(), "ws-a")
	v, ok := rt.Get("ws-a")
	if !ok {
		t.Fatal("no view")
	}
	r, _ := v.Target("infra-srv-ping|192.0.2.40")
	if r.State != "up" {
		t.Fatalf("target: %+v", r)
	}
	fresh := last.Add(infra.FreshAge(infra.JobInterval("infra-srv-ping", cfg.Intervals)))
	if v.ValidUntilTime().After(fresh) {
		t.Fatalf("view valid until %s beyond the sample's fresh age %s", v.ValidUntil, timefmt.Format(fresh))
	}
	if r.ValidUntil == nil || *r.ValidUntil != timefmt.Format(fresh) {
		t.Fatalf("target valid_until %v, want %s", r.ValidUntil, timefmt.Format(fresh))
	}
	// A new snapshot without new samples never renews the old sample.
	clk = now.Add(1 * time.Second)
	rt.Refresh(context.Background(), "ws-a")
	v2, _ := rt.Get("ws-a")
	if v2.Version == v.Version || v2.ValidUntilTime().After(fresh) {
		t.Fatalf("rebuilt view renewed the old sample: %s (version %d -> %d)", v2.ValidUntil, v.Version, v2.Version)
	}
}
