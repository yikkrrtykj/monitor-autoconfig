package players

import (
	"context"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

// B3-R2-4: a players view built from an expired Ping view never reports
// the seat as currently healthy.
func TestB3R2PlayersFromExpiredPingNotHealthy(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	pr := &fakePromPing{byIP: map[string]float64{"10.10.1.11": 0.004}}
	pl := &Runtime{Now: clock}
	prt := ping.NewRuntime(ping.Options{Reader: pr, Players: pl, Now: clock})
	pl.Ping = prt
	pcfg, cfg := parsePlayers(t, "w1", `{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"],"wired_cidrs":["10.10.0.0/16"]}`)
	pl.Apply(map[string]Config{"w1": cfg})
	prt.Apply([]ping.Config{pcfg})
	ctx := context.Background()
	pl.Refresh(ctx)
	prt.Refresh(ctx, "w1")
	pv, ok := prt.Get("w1")
	if !ok {
		t.Fatal("no ping view")
	}
	// The players runtime builds only after the Ping view expired.
	now = pv.ValidUntilTime().Add(time.Second)
	pl.Refresh(ctx)
	p, ok := pl.Get("w1")
	if !ok {
		t.Fatal("no players view")
	}
	if s := p.Teams[0].Seats[0]; s.Status == StatusOnline || s.Status == StatusDiscoveredUnconfirmed || s.Status == StatusLatency {
		t.Fatalf("seat healthy from an expired Ping view: %+v", s)
	}
	if e := p.Teams[0].Seats[0].Entries[0]; len(e.Reasons) == 0 || e.Reasons[len(e.Reasons)-1] != "ping_expired" {
		t.Fatalf("expired Ping not reported: %+v", e)
	}
}
