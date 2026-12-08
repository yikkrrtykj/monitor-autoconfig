package v1import_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
)

const incidentStore = `[
  {"id": 2, "title": "核心交换机掉线", "severity": "critical", "status": "closed", "scope": "core", "owner": "ops",
   "rootCause": "power", "startedAt": 1764000000, "recoveredAt": 1764000600, "related": {},
   "events": [{"time": 1764000000, "type": "note", "message": "事故创建"}]},
  {"id": 1, "title": "", "severity": "warn", "status": "open", "startedAt": "bad", "events": []}
]`

func TestImportIncidentsIdempotentVersioned(t *testing.T) {
	ctx := context.Background()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ev")
	rep, err := v1import.ImportIncidents(ctx, st, "ev", "cli", []byte(incidentStore), testutil.Clock(0))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Read != 2 || rep.Imported != 2 || len(rep.Issues) != 1 {
		t.Fatalf("first import: %+v", rep)
	}
	rep, err = v1import.ImportIncidents(ctx, st, "ev", "cli", []byte(incidentStore), testutil.Clock(1))
	if err != nil || rep.Unchanged != 2 || rep.Imported != 0 {
		t.Fatalf("re-import: %+v %v", rep, err)
	}
	changed := strings.Replace(incidentStore, `"status": "open"`, `"status": "closed"`, 1)
	rep, err = v1import.ImportIncidents(ctx, st, "ev", "cli", []byte(changed), testutil.Clock(2))
	if err != nil || rep.Versions != 1 || rep.Unchanged != 1 {
		t.Fatalf("changed import: %+v %v", rep, err)
	}
	list, err := v1import.Incidents(ctx, st, "ev", 0)
	if err != nil || len(list) != 3 {
		t.Fatalf("list: %d %v", len(list), err)
	}
	if list[0].V1ID != 2 || list[0].StartedAt == nil || *list[0].StartedAt != "2025-11-24T16:00:00.000000000Z" || list[0].Events != 1 {
		t.Fatalf("converted: %+v", list[0])
	}
	// Imported history never enters V2 alert events and is immutable.
	var n int
	_ = st.Reader().QueryRow(`SELECT count(*) FROM alert_events`).Scan(&n)
	if n != 0 {
		t.Fatal("v1 incidents mixed into alert_events")
	}
	err = st.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(`UPDATE v1_incidents SET title='x'`); return err })
	if err == nil {
		t.Fatal("v1 incident updated")
	}
}

func TestImportIncidentsRejectsInvalidStore(t *testing.T) {
	ctx := context.Background()
	st := testutil.Store(t)
	testutil.Workspace(t, st, "ev")
	for name, raw := range map[string]string{
		"object":    `{"id":1}`,
		"duplicate": `[{"id":1},{"id":1}]`,
		"bad id":    `[{"id":"x"}]`,
		"events":    `[{"id":1,"events":{}}]`,
		"too many":  "[" + strings.TrimSuffix(strings.Repeat(`{"id":1},`, 1001), ",") + "]",
		"big":       `[{"id":1,"title":"` + strings.Repeat("x", 70000) + `"}]`,
	} {
		if _, err := v1import.ImportIncidents(ctx, st, "ev", "cli", []byte(raw), testutil.Clock(0)); !errors.Is(err, v1import.ErrIncidentInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var n int
	_ = st.Reader().QueryRow(`SELECT count(*) FROM v1_incidents`).Scan(&n)
	if n != 0 {
		t.Fatalf("partial import: %d rows", n)
	}
	if _, err := v1import.ImportIncidents(ctx, st, "missing", "cli", []byte(`[]`), testutil.Clock(0)); err == nil {
		t.Fatal("unknown workspace accepted")
	}
}
