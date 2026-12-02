package infra

import (
	"strings"
	"testing"
	"time"
)

func bcSeries(domain, metric, target string, labels map[string]string, samples []Sample) Series {
	j := bcJobs[domain]
	l := map[string]string{"__name__": metric, "job": j.job, j.label: target}
	for k, v := range labels {
		l[k] = v
	}
	return Series{Labels: l, Samples: samples}
}

func constant(v float64, from, to time.Time) []Sample {
	return gen(from, to, 10*time.Second, func(time.Time) (float64, bool) { return v, true })
}

// port returns the series of one interface: counters at m Mbit/s, oper up,
// a fixed discontinuity time, plus up=1 of the target.
func port(domain, target, ifName string, ifIndex string, m float64, from, to time.Time) []Series {
	lb := map[string]string{"ifName": ifName, "ifIndex": ifIndex, "ifDescr": ifName}
	return []Series{
		bcSeries(domain, "ifHCInOctets", target, lb, mbpsCounter(m, from, to)),
		bcSeries(domain, "ifHCOutOctets", target, lb, mbpsCounter(m/2, from, to)),
		bcSeries(domain, "ifOperStatus", target, lb, constant(1, from, to)),
		bcSeries(domain, "ifCounterDiscontinuityTime", target, lb, constant(0, from, to)),
	}
}

func upSeries(domain, target string, from, to time.Time) Series {
	return bcSeries(domain, "up", target, nil, constant(1, from, to))
}

var (
	obItems = tunnelItems([]Tunnel{{ID: "ob-1", TunnelFile: TunnelFile{Name: "OB A", Service: "obs", Target: "192.0.2.1", Interface: "tunnel1", ConfiguredISP: "电信"}}})
	vItems  = vlanItems([]VLAN{{ID: "vlan-20", Interface: "Vlan20", VLANFile: VLANFile{Name: "选手", Purpose: "player", Target: "192.0.2.5", VLAN: 20}}})
)

func TestBCNormalAndFiveFactsStayApart(t *testing.T) {
	from := end.Add(-20 * time.Minute)
	s := append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, end), upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	r := ComputeBC(DomainRemoteOB, obItems, s, "", 10*time.Second, end, end)
	c := r.Items[0]
	if r.State != "ready" || c.InterfaceStatus != "up" || c.TrafficPresence != "present" || !near(c.RX.BPS, 8e6) || !near(c.TX.BPS, 4e6) {
		t.Fatalf("normal: %+v", c)
	}
	if c.SAStatus != "unverified" || c.EgressISP != "unknown" || c.ConfiguredISP != "电信" || c.Kind != "tunnel_interface" || c.IfIndex != 12 {
		t.Fatalf("five facts: %+v", c)
	}
	if r.MaxAgeSecs != 40 {
		t.Fatalf("max age %d", r.MaxAgeSecs)
	}
	// Genuine zero traffic on an up interface is 0, not unknown.
	s = append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 0, from, end), upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	c = ComputeBC(DomainRemoteOB, obItems, s, "", 10*time.Second, end, end).Items[0]
	if c.TrafficPresence != "zero" || c.RX.BPS == nil || *c.RX.BPS != 0 {
		t.Fatalf("genuine zero: %+v", c)
	}
}

func TestBCVLANRequiresDiscontinuityAndIsSVI(t *testing.T) {
	from := end.Add(-20 * time.Minute)
	s := append(port(DomainBusinessVLAN, "192.0.2.5", "Vl20", "120", 100, from, end), upSeries(DomainBusinessVLAN, "192.0.2.5", from, end))
	r := ComputeBC(DomainBusinessVLAN, vItems, s, "", 30*time.Second, end, end)
	c := r.Items[0]
	if c.Kind != "svi_l3" || c.Purpose != "player" || !near(c.RX.BPS, 100e6) || r.MaxAgeSecs != 95 {
		t.Fatalf("svi: %+v", c)
	}
	// Without the discontinuity metric the VLAN rate is not trusted.
	var noDisc []Series
	for _, x := range s {
		if x.Labels["__name__"] != "ifCounterDiscontinuityTime" {
			noDisc = append(noDisc, x)
		}
	}
	c = ComputeBC(DomainBusinessVLAN, vItems, noDisc, "", 30*time.Second, end, end).Items[0]
	if c.RX.BPS != nil || c.TrafficValidity == "valid" {
		t.Fatalf("no discontinuity: %+v", c)
	}
	// A trunk / physical port with the same counters but another name is
	// never the SVI.
	trunk := append(port(DomainBusinessVLAN, "192.0.2.5", "TenGigabitEthernet1/0/1", "3", 900, from, end), upSeries(DomainBusinessVLAN, "192.0.2.5", from, end))
	c = ComputeBC(DomainBusinessVLAN, vItems, trunk, "", 30*time.Second, end, end).Items[0]
	if c.Reason != "interface_not_found" || c.RX.BPS != nil {
		t.Fatalf("trunk taken as SVI: %+v", c)
	}
}

func TestBCResetRekeyRebootAndStale(t *testing.T) {
	from := end.Add(-20 * time.Minute)
	resetAt := end.Add(-5 * time.Minute)
	s := append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, end), upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	// Rekey or tunnel rebuild resetting the counter, discontinuity time
	// changes: no spike, no repaired value.
	s[0].Samples = gen(from, end, 10*time.Second, func(at time.Time) (float64, bool) {
		if at.Before(resetAt) {
			return 5e12 + at.Sub(t0).Seconds()*1e6, true
		}
		return at.Sub(resetAt).Seconds() * 1e6, true
	})
	s[3].Samples = gen(from, end, 10*time.Second, func(at time.Time) (float64, bool) {
		if at.Before(resetAt) {
			return 100, true
		}
		return 200, true
	})
	c := ComputeBC(DomainRemoteOB, obItems, s, "", 10*time.Second, end, end).Items[0]
	for _, p := range c.RX.Points {
		if p.BPS != nil && !near(p.BPS, 8e6) {
			t.Fatalf("spike at %s: %v", p.T, *p.BPS)
		}
	}
	if c.RX.Steps["reboot"] != 1 || !near(c.RX.BPS, 8e6) {
		t.Fatalf("reboot: %+v", c.RX)
	}
	// Stale: the newest sample is older than 40 s.
	c = ComputeBC(DomainRemoteOB, obItems, s, "", 10*time.Second, end, end.Add(50*time.Second)).Items[0]
	if c.TrafficValidity != "stale" || c.RX.BPS != nil || c.InterfaceStatus != "unknown" {
		t.Fatalf("stale: %+v", c)
	}
	// Scrape down at the newest sample: not traffic, not interface down.
	s2 := append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, end), bcSeries(DomainRemoteOB, "up", "192.0.2.1", nil,
		gen(from, end, 10*time.Second, func(at time.Time) (float64, bool) {
			if at.Equal(end) {
				return 0, true
			}
			return 1, true
		})))
	c = ComputeBC(DomainRemoteOB, obItems, s2, "", 10*time.Second, end, end).Items[0]
	if c.RX.BPS != nil || c.InterfaceStatus != "unknown" {
		t.Fatalf("scrape down: %+v", c)
	}
	// Interface oper down: status down, no rate.
	s3 := append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, end), upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	s3[2].Samples = constant(2, from, end)
	c = ComputeBC(DomainRemoteOB, obItems, s3, "", 10*time.Second, end, end).Items[0]
	if c.InterfaceStatus != "down" || c.RX.BPS != nil || c.TrafficPresence != "unknown" {
		t.Fatalf("oper down: %+v", c)
	}
}

func TestBCIfIndexChangeReuseAndAmbiguity(t *testing.T) {
	from := end.Add(-20 * time.Minute)
	change := end.Add(-6 * time.Minute)
	// ifIndex renumbered after a reboot: the old series ended before the
	// new one started; only the new ifIndex counts.
	s := append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, change.Add(-10*time.Second)),
		port(DomainRemoteOB, "192.0.2.1", "tunnel1", "40", 16, change, end)...)
	s = append(s, upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	c := ComputeBC(DomainRemoteOB, obItems, s, "", 10*time.Second, end, end).Items[0]
	if c.IfIndex != 40 || c.Reason != "ifindex_changed" || !near(c.RX.BPS, 16e6) {
		t.Fatalf("ifindex change: %+v", c)
	}
	for _, p := range c.RX.Points {
		if parseStamp(p.T).Before(change) && p.BPS != nil {
			t.Fatalf("old ifIndex traffic attributed: %s", p.T)
		}
	}
	// Two live interfaces with one name: ambiguous, never summed or picked.
	s = append(port(DomainRemoteOB, "192.0.2.1", "tunnel1", "12", 8, from, end), port(DomainRemoteOB, "192.0.2.1", "tunnel1", "40", 16, from, end)...)
	s = append(s, upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	c = ComputeBC(DomainRemoteOB, obItems, s, "", 10*time.Second, end, end).Items[0]
	if c.Reason != "interface_name_ambiguous" || c.RX.BPS != nil {
		t.Fatalf("ambiguous: %+v", c)
	}
	// ifIndex reused by another interface: the name no longer matches, so
	// its counters never feed the tunnel (ifName authoritative over an old
	// ifDescr).
	reused := port(DomainRemoteOB, "192.0.2.1", "GigabitEthernet0/1", "12", 500, from, end)
	for i := range reused {
		reused[i].Labels["ifDescr"] = "tunnel1"
	}
	reused = append(reused, upSeries(DomainRemoteOB, "192.0.2.1", from, end))
	c = ComputeBC(DomainRemoteOB, obItems, reused, "", 10*time.Second, end, end).Items[0]
	if c.Reason != "interface_not_found" {
		t.Fatalf("reused ifIndex: %+v", c)
	}
}

func TestBCSourceErrorUnconfiguredAndQueries(t *testing.T) {
	r := ComputeBC(DomainRemoteOB, obItems, nil, "timeout", 10*time.Second, end, end)
	if r.State != "error" || r.Items[0].RX.BPS != nil || r.Items[0].Reason != "source_error" || len(r.Items[0].RX.Points) != 31 {
		t.Fatalf("source error: %+v", r)
	}
	if r := ComputeBC(DomainBusinessVLAN, nil, nil, "", 30*time.Second, end, end); r.State != "unconfigured" {
		t.Fatalf("unconfigured: %+v", r)
	}
	qs := BCQueries(DomainBusinessVLAN, vItems)
	if len(qs) != 3 || !strings.Contains(qs[0].PromQL, `job="infra-switch-ifmib"`) || !strings.Contains(qs[0].PromQL, `target_ip=~"192\\.0\\.2\\.5"`) ||
		!strings.Contains(qs[1].PromQL, `ifName=""`) || !strings.Contains(qs[2].PromQL, `__name__=~"up"`) {
		t.Fatalf("queries %+v", qs)
	}
	if qs := BCQueries(DomainRemoteOB, obItems); !strings.Contains(qs[0].PromQL, `instance=~`) {
		t.Fatalf("ob queries %+v", qs)
	}
}
