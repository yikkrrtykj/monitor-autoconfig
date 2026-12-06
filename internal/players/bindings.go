package players

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

type bindingKey struct {
	team    int
	seat    int
	network string
}

type bindingRow struct {
	deviceID      string
	portID        string
	portName      string
	mac           string
	ip            string
	source        string
	evidenceLevel string
	bootEpoch     string
	validFrom     string
}

func dbEvidenceLevel(pos string) string {
	switch pos {
	case PositionConfirmed:
		return inventory.FDBConfirmed
	case PositionSuspected:
		return inventory.FDBSuspected
	case PositionDeclared:
		return "declared"
	default:
		return inventory.FDBUnknown
	}
}

func syncSeatBindings(ctx context.Context, st *storage.Store, ws string, view View, ports map[SeatKey]SeatPort, meta map[SeatKey]SeatPortMeta, now time.Time) error {
	if st == nil {
		return nil
	}
	want := map[bindingKey]bindingRow{}
	keep := map[bindingKey]bool{}
	collectSeats := func(seats []Seat) {
		for _, s := range seats {
			sk := SeatKey{Team: s.Team, Seat: s.Seat}
			m := meta[sk]
			sp, hasPort := ports[sk]
			for _, e := range s.Entries {
				if !e.Probed {
					continue
				}
				src := e.Source
				switch src {
				case "static", "arp_fdb", "wireless_scan":
				default:
					src = "static"
				}
				bk := bindingKey{team: e.Team, seat: e.Seat, network: e.Network}
				if e.keepBinding {
					// A replaced port: the confirmed binding stays as is.
					keep[bk] = true
					continue
				}
				row := bindingRow{
					deviceID:      m.DeviceID,
					portID:        m.PortID,
					portName:      m.PortName,
					mac:           e.MAC,
					ip:            e.Address,
					source:        src,
					evidenceLevel: dbEvidenceLevel(e.Position),
					bootEpoch:     m.BootEpoch,
				}
				if e.boundPort != "" {
					// The stable identity that actually confirmed the seat.
					row.deviceID, row.portID = e.boundDevice, e.boundPort
				}
				if row.portName == "" && hasPort && sp.IfIndex > 0 {
					row.portName = "ifIndex:" + strconv.Itoa(sp.IfIndex)
				}
				want[bk] = row
			}
		}
	}
	for _, t := range view.Teams {
		collectSeats(t.Seats)
	}
	collectSeats(view.Extra)

	return st.Write(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM workspaces WHERE id=?`, ws).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "active") {
			return apperr.New(apperr.CodeConflict, "workspace_inactive")
		}
		if err != nil {
			return err
		}

		cur := map[bindingKey]bindingRow{}
		rows, err := tx.QueryContext(ctx, `SELECT team, seat, network, device_id, port_id, port_name, mac, ip, source, evidence_level, boot_epoch, valid_from
			FROM player_seat_bindings WHERE workspace_id=? AND valid_to IS NULL`, ws)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k bindingKey
			var r bindingRow
			if err := rows.Scan(&k.team, &k.seat, &k.network, &r.deviceID, &r.portID, &r.portName, &r.mac, &r.ip, &r.source, &r.evidenceLevel, &r.bootEpoch, &r.validFrom); err != nil {
				rows.Close()
				return err
			}
			cur[k] = r
		}
		if err := rows.Close(); err != nil {
			return err
		}

		nowTS := timefmt.Format(now.UTC())
		for k, old := range cur {
			if keep[k] {
				continue
			}
			nw, ok := want[k]
			if ok && old.deviceID == nw.deviceID && old.portID == nw.portID && old.portName == nw.portName &&
				old.mac == nw.mac && old.ip == nw.ip && old.source == nw.source &&
				old.evidenceLevel == nw.evidenceLevel && old.bootEpoch == nw.bootEpoch {
				continue
			}
			validTo := nowTS
			if validTo < old.validFrom {
				validTo = old.validFrom
			}
			if _, err := tx.ExecContext(ctx, `UPDATE player_seat_bindings SET valid_to=?
				WHERE workspace_id=? AND team=? AND seat=? AND network=? AND valid_from=? AND valid_to IS NULL`,
				validTo, ws, k.team, k.seat, k.network, old.validFrom); err != nil {
				return err
			}
		}

		for k, nw := range want {
			old, ok := cur[k]
			if ok && old.deviceID == nw.deviceID && old.portID == nw.portID && old.portName == nw.portName &&
				old.mac == nw.mac && old.ip == nw.ip && old.source == nw.source &&
				old.evidenceLevel == nw.evidenceLevel && old.bootEpoch == nw.bootEpoch {
				continue
			}
			vf := nowTS
			if ok && vf <= old.validFrom {
				if parsed, perr := timefmt.Parse(old.validFrom); perr == nil {
					vf = timefmt.Format(parsed.Add(time.Nanosecond))
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO player_seat_bindings
				(workspace_id, team, seat, network, device_id, port_id, port_name, mac, ip, source, evidence_level, boot_epoch, bound_at, valid_from, valid_to)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
				ws, k.team, k.seat, k.network, nw.deviceID, nw.portID, nw.portName, nw.mac, nw.ip, nw.source, nw.evidenceLevel, nw.bootEpoch, nowTS, vf); err != nil {
				return err
			}
		}
		return nil
	})
}

// loadPins returns the confirmed wired seat bindings in force with a stable
// port identity: a later confirmation on another identity is a port
// replacement, never a silent rebind.
func loadPins(ctx context.Context, st *storage.Store, ws string) (map[SeatKey]SeatPortMeta, error) {
	rows, err := st.Reader().QueryContext(ctx, `SELECT team, seat, device_id, port_id, port_name, boot_epoch FROM player_seat_bindings
		WHERE workspace_id=? AND network=? AND valid_to IS NULL AND evidence_level=? AND port_id<>''`, ws, NetworkWired, inventory.FDBConfirmed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[SeatKey]SeatPortMeta{}
	for rows.Next() {
		var k SeatKey
		var m SeatPortMeta
		if err := rows.Scan(&k.Team, &k.Seat, &m.DeviceID, &m.PortID, &m.PortName, &m.BootEpoch); err != nil {
			return nil, err
		}
		out[k] = m
	}
	return out, rows.Err()
}
