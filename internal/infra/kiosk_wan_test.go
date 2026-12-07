package infra

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestKioskWANProjection: the event screen gets the current logical lines
// (an unbound one by name only, state unknown), with name, role, rates,
// state and trend; no key, address, device,
// port, capacity or diagnostics, and an address in a name is redacted.
func TestKioskWANProjection(t *testing.T) {
	r50, r10 := 50e6, 10e6
	pts := []Point{{T: "2026-12-07T10:00:00.000000000Z", BPS: &r50}}
	mk := func(name, obs, state, quality string) WANLine {
		return WANLine{Line: Line{ID: "wan:192.0.2.1#1", Name: name, MetricTarget: "192.0.2.1", MetricIfIndex: 1, DeviceID: "fw", PortID: "fw-p1",
			WANIP: "203.0.113.7", Gateway: "203.0.113.1", Observation: obs, State: state, Role: "primary"},
			In: Direction{BPS: &r50, Points: pts}, Out: Direction{BPS: &r10, Points: pts}, Quality: quality, Binding: BindingBound}
	}
	total := r50
	s := &Snapshot{BuiltAt: "2026-12-07T10:00:01.000000000Z",
		Summary: Summary{Domains: []DomainHealth{{Domain: "wan", ValidUntil: "2026-12-07T10:00:31.000000000Z"}}},
		WAN: WANResult{Lines: []WANLine{
			mk("电信", ObservationLogical, LineCurrent, "ok"),
			mk("member view", ObservationMember, LineCurrent, "ok"),
			mk("old", ObservationLogical, LineHistorical, "historical"),
			mk("联通 via 198.51.100.9", ObservationLogical, LineCurrent, "source_error"),
			mk("移动", ObservationLogical, LineUnbound, "ok"),
		}, Total: WANTotal{Complete: true, InBPS: &total, OutBPS: &r10}}}
	k := KioskWANOf(s)
	if len(k.Lines) != 3 || k.Lines[0].Name != "电信" || k.Lines[0].State != "ok" || *k.Lines[0].RXBPS != 50e6 || *k.Lines[0].TXBPS != 10e6 ||
		len(k.Lines[0].RXTrend) != 1 || k.ValidUntil != "2026-12-07T10:00:31.000000000Z" || !k.Complete || *k.TotalRXBPS != 50e6 {
		t.Fatalf("projection: %+v", k)
	}
	if k.Lines[1].State != "unknown" || k.Lines[1].RXBPS != nil {
		t.Fatalf("an untrusted rate is shown: %+v", k.Lines[1])
	}
	if u := k.Lines[2]; u.Name != "移动" || u.State != "unknown" || u.RXBPS != nil || u.TXBPS != nil || len(u.RXTrend) != 0 || len(u.TXTrend) != 0 {
		t.Fatalf("an unbound line carries data: %+v", u)
	}
	raw, _ := json.Marshal(k)
	red, err := Redact(raw, []byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"192.0.2.1", "203.0.113", "198.51.100.9", "wan:", "fw-p1", "device", "port", "capacity", "metric", "gateway", "binding"} {
		if strings.Contains(string(red), leak) {
			t.Fatalf("kiosk body carries %q: %s", leak, red)
		}
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(red, &keys)
	var lines []map[string]json.RawMessage
	_ = json.Unmarshal(keys["lines"], &lines)
	for k := range lines[0] {
		switch k {
		case "name", "role", "state", "rx_bps", "tx_bps", "rx_trend", "tx_trend":
		default:
			t.Fatalf("unexpected line field %s", k)
		}
	}
}
