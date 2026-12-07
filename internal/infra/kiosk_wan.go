package infra

import (
	"encoding/json"
	"time"
)

// Kiosk WAN projection (V2.0-D F01; V1 bigscreen WAN panel). It is the
// only WAN data an unauthenticated event screen receives: line name, role,
// RX/TX rate, state and the 15-minute trend. It carries no line key (the
// key holds the firewall address), no address, MAC, device or port, no
// capacity source, no diagnostics. The body is passed through the address
// redaction as well, so an address typed into a line name never reaches
// the screen.

// KioskWANLine is one line on the event screen.
type KioskWANLine struct {
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
	// State: ok, stale (last value, ageing), unknown (no trusted rate).
	State   string   `json:"state"`
	RXBPS   *float64 `json:"rx_bps"`
	TXBPS   *float64 `json:"tx_bps"`
	RXTrend []Point  `json:"rx_trend"`
	TXTrend []Point  `json:"tx_trend"`
}

// KioskWAN is the event screen's WAN panel.
type KioskWAN struct {
	Lines []KioskWANLine `json:"lines"`
	// Total is stated only when every counted line has a rate.
	TotalRXBPS *float64 `json:"total_rx_bps"`
	TotalTXBPS *float64 `json:"total_tx_bps"`
	Complete   bool     `json:"complete"`
	BuiltAt    string   `json:"built_at"`
	ValidUntil string   `json:"valid_until,omitempty"`
}

func kioskState(q string) string {
	switch q {
	case "ok", "ok_inventory_stale":
		return "ok"
	case "stale":
		return "stale"
	}
	return "unknown"
}

// kioskShown reports whether a line is on the event screen: the current
// logical lines (V1 shows every configured line). HA member views,
// historical, duplicate and ambiguous lines never are; an unbound line is
// shown by name with state unknown and no rate or trend.
func kioskShown(l Line) bool {
	return l.State != LineHistorical && l.Observation == ObservationLogical && l.DuplicateOf == "" && !l.Ambiguous
}

// KioskWANOf projects the event-screen WAN lines of s.
func KioskWANOf(s *Snapshot) KioskWAN {
	out := KioskWAN{Lines: []KioskWANLine{}, BuiltAt: s.BuiltAt}
	for _, d := range s.Summary.Domains {
		if d.Domain == "wan" {
			out.ValidUntil = d.ValidUntil
		}
	}
	for _, l := range s.WAN.Lines {
		if !kioskShown(l.Line) {
			continue
		}
		kl := KioskWANLine{Name: l.Name, Role: l.Role, State: kioskState(l.Quality), RXTrend: []Point{}, TXTrend: []Point{}}
		if !l.Counted() {
			kl.State = "unknown"
		}
		if kl.State != "unknown" {
			kl.RXBPS, kl.TXBPS = l.In.BPS, l.Out.BPS
			if l.In.Points != nil {
				kl.RXTrend = l.In.Points
			}
			if l.Out.Points != nil {
				kl.TXTrend = l.Out.Points
			}
		}
		out.Lines = append(out.Lines, kl)
	}
	if s.WAN.Total.Complete {
		out.Complete, out.TotalRXBPS, out.TotalTXBPS = true, s.WAN.Total.InBPS, s.WAN.Total.OutBPS
	}
	return out
}

// KioskWANBody returns the redacted event-screen WAN body of ws with the
// snapshot's version, configuration generation and validity.
func (r *Runtime) KioskWANBody(ws string) (body json.RawMessage, version, gen int64, builtAt, validUntil time.Time, ok bool) {
	full, _, ok := r.GetPair(ws)
	if !ok || full.Snapshot == nil {
		return nil, 0, 0, time.Time{}, time.Time{}, false
	}
	s := full.Snapshot
	k := KioskWANOf(s)
	raw, err := json.Marshal(k)
	if err != nil {
		return nil, 0, 0, time.Time{}, time.Time{}, false
	}
	red, err := Redact(raw, r.redactKey)
	if err != nil {
		return nil, 0, 0, time.Time{}, time.Time{}, false
	}
	return red, s.Sequence, s.ConfigGeneration, parseStamp(s.BuiltAt), parseStamp(k.ValidUntil), true
}
