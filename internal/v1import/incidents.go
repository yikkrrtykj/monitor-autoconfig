package v1import

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// V1 incident store bounds (platform_api/incidents.py).
const (
	MaxIncidentFileBytes = 16 << 20
	MaxIncidents         = 1000
	MaxIncidentEvents    = 200
	MaxIncidentBytes     = 64 << 10
)

// IncidentReport is the result of an incident import.
type IncidentReport struct {
	SourceSHA256 string   `json:"source_sha256"`
	Read         int      `json:"read"`
	Imported     int      `json:"imported"`
	Unchanged    int      `json:"unchanged"`
	Versions     int      `json:"new_versions"`
	Issues       []string `json:"issues"`
}

// Incident is one imported V1 incident version.
type Incident struct {
	V1ID        int64           `json:"v1_id"`
	Version     string          `json:"version"`
	Title       string          `json:"title"`
	Severity    string          `json:"severity"`
	Status      string          `json:"status"`
	StartedAt   *string         `json:"started_at"`
	RecoveredAt *string         `json:"recovered_at"`
	Events      int             `json:"events"`
	Body        json.RawMessage `json:"body"`
	ImportedAt  string          `json:"imported_at"`
}

// ErrIncidentInput is returned for a store that V1 itself would refuse.
var ErrIncidentInput = errors.New("v1 incident store invalid")

// ImportIncidents reads the V1 incident store (raw bytes, read-only) into
// ws. The whole file is validated first; nothing is written when any
// incident is invalid. Existing rows are never changed.
func ImportIncidents(ctx context.Context, store *storage.Store, ws, actor string, raw []byte, now time.Time) (IncidentReport, error) {
	sum := sha256.Sum256(raw)
	rep := IncidentReport{SourceSHA256: hex.EncodeToString(sum[:]), Issues: []string{}}
	if len(raw) > MaxIncidentFileBytes {
		return rep, fmt.Errorf("%w: file exceeds %d bytes", ErrIncidentInput, MaxIncidentFileBytes)
	}
	if !utf8.Valid(raw) {
		return rep, fmt.Errorf("%w: not UTF-8", ErrIncidentInput)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return rep, fmt.Errorf("%w: not a JSON array", ErrIncidentInput)
	}
	if len(items) > MaxIncidents {
		return rep, fmt.Errorf("%w: more than %d incidents", ErrIncidentInput, MaxIncidents)
	}
	type row struct {
		id                  int64
		sha, title, sev, st string
		started, recovered  *string
		body                []byte
		events              int
	}
	rows := make([]row, 0, len(items))
	seen := map[int64]bool{}
	for i, it := range items {
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(it))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil || m == nil {
			return rep, fmt.Errorf("%w: incident %d is not an object", ErrIncidentInput, i+1)
		}
		id, ok := intOf(m["id"])
		if !ok || id < 0 {
			return rep, fmt.Errorf("%w: incident %d has an invalid id", ErrIncidentInput, i+1)
		}
		if seen[id] {
			return rep, fmt.Errorf("%w: duplicate incident id %d", ErrIncidentInput, id)
		}
		seen[id] = true
		events := 0
		if ev, present := m["events"]; present {
			list, ok := ev.([]any)
			if !ok {
				return rep, fmt.Errorf("%w: incident %d events are not a list", ErrIncidentInput, id)
			}
			events = len(list)
		}
		body, err := json.Marshal(m)
		if err != nil {
			return rep, err
		}
		if events > MaxIncidentEvents || len(body) > MaxIncidentBytes {
			return rep, fmt.Errorf("%w: incident %d exceeds the V1 bounds", ErrIncidentInput, id)
		}
		h := sha256.Sum256(body)
		r := row{id: id, sha: hex.EncodeToString(h[:]), body: body, events: events,
			title: clip(strOf(m["title"]), 1024), sev: clip(strOf(m["severity"]), 64), st: clip(strOf(m["status"]), 64)}
		if r.title == "" {
			r.title = "untitled"
		}
		var issue string
		r.started, issue = timeOf(m["startedAt"], id, "startedAt")
		if issue != "" {
			rep.Issues = append(rep.Issues, issue)
		}
		r.recovered, issue = timeOf(m["recoveredAt"], id, "recoveredAt")
		if issue != "" {
			rep.Issues = append(rep.Issues, issue)
		}
		rows = append(rows, r)
	}
	rep.Read = len(rows)
	err := store.Write(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM workspaces WHERE id=?`, ws).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("workspace %q not found", ws)
		}
		at := timefmt.Format(now)
		for _, r := range rows {
			var same, versions int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE item_sha256=?), count(*) FROM v1_incidents WHERE workspace_id=? AND v1_id=?`,
				r.sha, ws, r.id).Scan(&same, &versions); err != nil {
				return err
			}
			if same > 0 {
				rep.Unchanged++
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO v1_incidents (workspace_id, v1_id, item_sha256, title, severity, status, started_at, recovered_at, body, events, source_sha256, imported_at, imported_by)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, ws, r.id, r.sha, r.title, r.sev, r.st, r.started, r.recovered, string(r.body), r.events, rep.SourceSHA256, at, actor); err != nil {
				return err
			}
			if versions > 0 {
				rep.Versions++
			} else {
				rep.Imported++
			}
		}
		return nil
	})
	return rep, err
}

// Incidents lists the imported V1 incidents of ws, newest start first.
func Incidents(ctx context.Context, store *storage.Store, ws string, limit int) ([]Incident, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	out := []Incident{}
	err := store.Read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT v1_id, item_sha256, title, severity, status, started_at, recovered_at, events, body, imported_at
			FROM v1_incidents WHERE workspace_id=? ORDER BY started_at DESC, v1_id DESC, imported_at DESC LIMIT ?`, ws, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var in Incident
			var body string
			if err := rows.Scan(&in.V1ID, &in.Version, &in.Title, &in.Severity, &in.Status, &in.StartedAt, &in.RecoveredAt, &in.Events, &body, &in.ImportedAt); err != nil {
				return err
			}
			in.Body = json.RawMessage(body)
			out = append(out, in)
		}
		return rows.Err()
	})
	return out, err
}

func intOf(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
	case string:
		if i, err := strconv.ParseInt(x, 10, 64); err == nil {
			return i, true
		}
	case nil:
		return 0, true
	}
	return 0, false
}

func strOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// timeOf converts a V1 epoch-seconds value (or an RFC 3339 string) to the
// V2 representation; anything else is kept only in the body.
func timeOf(v any, id int64, field string) (*string, string) {
	switch x := v.(type) {
	case nil:
		return nil, ""
	case json.Number:
		f, err := x.Float64()
		if err == nil && f > 0 && f < 1e11 && !math.IsNaN(f) {
			s := timefmt.Format(time.Unix(int64(f), 0))
			return &s, ""
		}
	case string:
		if x == "" {
			return nil, ""
		}
		if t, err := time.Parse(time.RFC3339, x); err == nil {
			s := timefmt.Format(t)
			return &s, ""
		}
	}
	return nil, fmt.Sprintf("incident %d: %s not a time, kept in body only", id, field)
}
