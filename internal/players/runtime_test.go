package players

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/ingest/prom"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/ping"
)

// promRecorder serves no series and records the queries.
type promRecorder struct{ queries []string }

func (p *promRecorder) QueryRawSamples(_ context.Context, q string, _ time.Time) ([]prom.RawSeries, error) {
	p.queries = append(p.queries, q)
	return nil, nil
}

func TestRuntimeDerivesFromPingAndFences(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	pr := &promRecorder{}
	pl := &Runtime{Now: clock}
	pr2 := ping.NewRuntime(ping.Options{Reader: pr, Players: pl, Now: clock})
	pl.Ping = pr2
	pcfg, err := ping.Validate("w1", ping.WorkspaceFile{Players: json.RawMessage(`{"enabled":true,"layout":"match-5v5","static":["1-1=10.10.1.11"],"macs":{"10.10.1.11":"02:00:00:00:00:01"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse(pcfg.Players)
	if err != nil {
		t.Fatal(err)
	}
	pl.Apply(map[string]Config{"w1": cfg})
	pr2.Apply([]ping.Config{pcfg})
	ctx := context.Background()
	pl.Refresh(ctx)
	if _, ok := pl.Get("w1"); ok {
		t.Fatal("published before the Ping view")
	}
	pr2.Refresh(ctx, "w1")
	found := false
	for _, q := range pr.queries {
		found = found || strings.Contains(q, `job="player-ping"`) && strings.Contains(q, `10\\.10\\.1\\.11`)
	}
	if !found {
		t.Fatalf("player-ping target not probed: %v", pr.queries)
	}
	pl.Refresh(ctx)
	p1, ok := pl.Get("w1")
	pv, _ := pr2.Get("w1")
	if !ok || p1.Version != 1 || p1.PingVersion != pv.Version || !p1.ValidUntilTime().Equal(pv.ValidUntilTime()) {
		t.Fatalf("first view: %+v", p1)
	}
	if s := p1.Teams[0].Seats[0]; s.Status != StatusStale || s.Entries[0].PingKey != "player-ping|10.10.1.11" {
		t.Fatalf("seat: %+v", s)
	}
	// Redacted body: no address, no MAC; full body keeps them.
	if red := string(p1.Body(false)); strings.Contains(red, "10.10.1.11") || strings.Contains(red, "02:00:00:00:00:01") {
		t.Fatalf("redacted body leaks identity values: %s", red)
	}
	if !strings.Contains(string(p1.Body(true)), "10.10.1.11") {
		t.Fatal("full body lacks the address")
	}
	// Same Ping version: nothing rebuilt; the validity is not renewed.
	now = now.Add(time.Hour)
	pl.Refresh(ctx)
	if p2, _ := pl.Get("w1"); p2 != p1 || !p2.Expired(now) {
		t.Fatal("view rebuilt or validity extended without a new Ping view")
	}
	// A new configuration removes the old view at once.
	cfg2 := cfg
	cfg2.Static = nil
	pl.Apply(map[string]Config{"w1": cfg2})
	if _, ok := pl.Get("w1"); ok {
		t.Fatal("old view survived a configuration change")
	}
	if len(pl.PingTargets("w1")) != 0 {
		t.Fatal("old targets survived")
	}
	pl.Apply(map[string]Config{})
	if pl.Enabled("w1") || pl.PingTargets("w1") != nil {
		t.Fatal("disabled workspace still served")
	}
}
