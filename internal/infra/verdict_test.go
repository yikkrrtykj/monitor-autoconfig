package infra

import (
	"context"
	"testing"
	"time"
)

// verdictOf refreshes the runtime fixture after mutate and returns the
// read-time view at read.
func verdictOf(t *testing.T, mutate func(cfg *Config, s []Series, at *autoAttributor) []Series, read time.Time) View {
	t.Helper()
	cfg := runtimeConfig()
	at := &autoAttributor{ifIndex: map[string]int{"ob-1": 12}}
	s := mutate(&cfg, fixtureSeries(), at)
	clock := end
	rt := NewRuntime(Options{Reader: &fakeReader{series: s}, Store: &memStore{inv: map[string]Inventory{}}, Attributor: at,
		Now: func() time.Time { return clock }})
	rt.Apply(Plan{Workspaces: []Config{cfg}})
	rt.SubmitWAN("ws", wanReport("192.0.2.1", end.Add(-time.Minute)))
	if err := rt.Refresh(context.Background(), "ws"); err != nil {
		t.Fatal(err)
	}
	clock = read
	v, ok := rt.Get("ws", true)
	if !ok {
		t.Fatal("nothing published")
	}
	return v
}

func without(s []Series, drop func(Series) bool) []Series {
	var out []Series
	for _, x := range s {
		if !drop(x) {
			out = append(out, x)
		}
	}
	return out
}

func job(name, metric string) func(Series) bool {
	return func(s Series) bool {
		return s.Labels["job"] == name && (metric == "" || s.Labels["__name__"] == metric)
	}
}

// B2-R04/R06: the false All Good counterexample matrix. Only the complete,
// healthy, fresh fixture is all good; every missing or contrary fact
// withholds it, and health and confidence stay independent.
func TestVerdictFalseAllGoodMatrix(t *testing.T) {
	if v := verdictOf(t, func(c *Config, s []Series, a *autoAttributor) []Series { return s }, end); !v.AllGood || v.State != Healthy || v.Confidence != ConfidenceComplete {
		t.Fatalf("complete healthy fixture: %s %v %s %+v", v.State, v.AllGood, v.Confidence, v.Snapshot.Summary.Domains)
	}
	cases := []struct {
		name      string
		mutate    func(c *Config, s []Series, a *autoAttributor) []Series
		read      time.Time
		state     string
		confident string // expected confidence ("" = not complete)
	}{
		{"vip_down", func(c *Config, s []Series, a *autoAttributor) []Series {
			s = without(s, job("infra-fw-ping", ""))
			return append(s, icmp("infra-fw-ping", "192.0.2.1", end.Add(-2*time.Minute), end, 2*time.Second, always(0), nil, 3)...)
		}, end, Down, ""},
		{"standby_unknown", func(c *Config, s []Series, a *autoAttributor) []Series {
			return without(s, func(x Series) bool { return x.Labels["job"] == HAJob && x.Labels["target_ip"] == "192.0.2.12" })
		}, end, "", ""},
		{"dual_active_is_degraded_not_down", func(c *Config, s []Series, a *autoAttributor) []Series {
			s = without(s, job(HAJob, ""))
			return append(s, haSeries("192.0.2.11", 4, end), haSeries("192.0.2.12", 4, end))
		}, end, Degraded, ""},
		{"unbound_key_line", func(c *Config, s []Series, a *autoAttributor) []Series {
			a.states = map[string]string{"wan:192.0.2.1#1": BindingUnbound}
			return s
		}, end, "", ""},
		{"thresholds_unconfigured", func(c *Config, s []Series, a *autoAttributor) []Series {
			c.ICMP = ICMPConfig{}
			return s
		}, end, Healthy, ""},
		{"wan_continuity_unverified", func(c *Config, s []Series, a *autoAttributor) []Series {
			return without(s, job(WANUptimeJob, ""))
		}, end, Healthy, ""},
		{"newest_gateway_scrape_failed", func(c *Config, s []Series, a *autoAttributor) []Series {
			s = without(s, job("infra-core-ping", ""))
			return append(s, icmp("infra-core-ping", "192.0.2.50", end.Add(-2*time.Minute), end, 2*time.Second, always(1),
				func(at time.Time) bool { return at.Before(end) }, 3)...)
		}, end, "", ""},
		{"read_after_validity", func(c *Config, s []Series, a *autoAttributor) []Series { return s }, end.Add(5 * time.Minute), Unknown, ConfidenceNone},
		{"one_domain_expired", func(c *Config, s []Series, a *autoAttributor) []Series { return s }, end.Add(20 * time.Second), Unknown, ConfidencePartial},
		{"all_domains_expired_at_1m", func(c *Config, s []Series, a *autoAttributor) []Series { return s }, end.Add(time.Minute), Unknown, ConfidenceNone},
		{"wan_source_error", func(c *Config, s []Series, a *autoAttributor) []Series {
			return without(s, job(WANJob, ""))
		}, end, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := verdictOf(t, c.mutate, c.read)
			if v.AllGood {
				t.Fatalf("all good with %s: %+v", c.name, v.Snapshot.Summary.Domains)
			}
			if c.state != "" && v.State != c.state {
				t.Fatalf("state %s, want %s (%+v)", v.State, c.state, v.Snapshot.Summary.Domains)
			}
			if v.State == Healthy && v.Confidence == ConfidenceComplete {
				t.Fatal("healthy + complete without all good")
			}
			if c.confident != "" && v.Confidence != c.confident {
				t.Fatalf("confidence %s, want %s", v.Confidence, c.confident)
			}
			if c.confident == "" && v.Confidence == ConfidenceComplete && c.state == Healthy {
				t.Fatalf("confidence complete with %s", c.name)
			}
		})
	}
}

// B2-R04: APs never enter the infrastructure denominator.
func TestVerdictAPsOutsideInfraDenominator(t *testing.T) {
	v := verdictOf(t, func(c *Config, s []Series, a *autoAttributor) []Series {
		return append(s, icmp(APPingJob, "192.0.2.200", end.Add(-5*time.Minute), end, 5*time.Second, always(0), nil, 3)...)
	}, end)
	if v.Snapshot.Summary.InfraTotal != 3 || v.Snapshot.Summary.InfraDown != 0 {
		t.Fatalf("infra denominator %+v", v.Snapshot.Summary)
	}
}
