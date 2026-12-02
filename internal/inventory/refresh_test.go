package inventory_test

import (
	"database/sql"
	"testing"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/identity"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/inventory"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/storage"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/timefmt"
)

// B1-R03: the low-write refresh path for unchanged observations.

func ingestFP(t *testing.T, repo *inventory.Repository, ws string, obs identity.Observation, fp string) inventory.IngestResult {
	t.Helper()
	res, err := repo.IngestWith(ctx, ws, obs, inventory.IngestMeta{Quality: "complete", ContentFingerprint: fp, RequireActive: true})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func refreshReq(obs identity.Observation, device string, seq int64, fp string, minute int) inventory.RefreshRequest {
	return inventory.RefreshRequest{Source: obs.Source, Address: obs.ManagementAddress, DeviceID: device, BaseSeq: seq,
		ContentFingerprint: fp, BootEpoch: obs.BootEpoch, Quality: "complete", ObservedAt: testutil.Clock(minute)}
}

func mustRefresh(t *testing.T, repo *inventory.Repository, ws string, req inventory.RefreshRequest) inventory.RefreshResult {
	t.Helper()
	out, err := repo.RefreshObservation(ctx, ws, req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func liveOf(t *testing.T, repo *inventory.Repository, ws, id string) inventory.LiveView {
	t.Helper()
	d := device(t, repo, ws, id)
	if d.Live == nil {
		t.Fatal("no live view")
	}
	return *d.Live
}

func revisionOf(t *testing.T, s *storage.Store, ws string) int64 {
	t.Helper()
	var n int64
	if err := s.Reader().QueryRowContext(ctx, `SELECT ifnull((SELECT revision FROM workspace_state WHERE workspace_id=?), 0)`, ws).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The four times stay distinct: last success moves on refresh; the full
// observation, the content change and the identity confirmation do not.
func TestRefreshKeepsTheFourTimesApart(t *testing.T) {
	repo, s := setup(t)
	obs := core(0, "192.0.2.70", "SER0000070", "core-70", itf(1, "Gi1/0/1", 6))
	r := ingestFP(t, repo, "ws-a", obs, "fp-1")
	id := r.Decision.DeviceID
	rows := func() int {
		var n int
		if err := s.Reader().QueryRow(`SELECT count(*) FROM device_observations WHERE workspace_id='ws-a'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before, rev := rows(), revisionOf(t, s, "ws-a")
	for m := 1; m <= 5; m++ {
		if out := mustRefresh(t, repo, "ws-a", refreshReq(obs, id, r.ObservationSeq, "fp-1", m)); out.Status != inventory.RefreshApplied {
			t.Fatalf("minute %d: %+v", m, out)
		}
	}
	lv := liveOf(t, repo, "ws-a", id)
	c0, c5 := timefmt.Format(testutil.Clock(0)), timefmt.Format(testutil.Clock(5))
	if lv.LastSuccessAt != c5 || lv.ObservedAt != c0 || lv.ContentChangedAt != c0 || lv.IdentityConfirmedAt != c0 || lv.RefreshCount != 5 || lv.Quality != "complete" {
		t.Fatalf("times: %+v", lv)
	}
	if d := device(t, repo, "ws-a", id); d.LastSeenAt == nil || *d.LastSeenAt != c5 {
		t.Fatalf("device last seen %v", d.LastSeenAt)
	}
	if rows() != before || revisionOf(t, s, "ws-a") != rev {
		t.Fatal("refresh wrote the observation log or bumped the state revision")
	}
	// Late (equal or earlier) refreshes change nothing and never roll back.
	for _, m := range []int{5, 3} {
		if out := mustRefresh(t, repo, "ws-a", refreshReq(obs, id, r.ObservationSeq, "fp-1", m)); out.Status != inventory.RefreshLate {
			t.Fatalf("late refresh at %d: %+v", m, out)
		}
	}
	if lv2 := liveOf(t, repo, "ws-a", id); lv2.LastSuccessAt != c5 || lv2.RefreshCount != 5 {
		t.Fatalf("late refresh rolled back: %+v", lv2)
	}
	// A full observation with the same content keeps content_changed_at and
	// restarts the refresh count; different content moves it.
	same := core(6, "192.0.2.70", "SER0000070", "core-70", itf(1, "Gi1/0/1", 6))
	ingestFP(t, repo, "ws-a", same, "fp-1")
	if lv := liveOf(t, repo, "ws-a", id); lv.ContentChangedAt != c0 || lv.RefreshCount != 0 || lv.LastSuccessAt != timefmt.Format(testutil.Clock(6)) {
		t.Fatalf("same content full observation: %+v", lv)
	}
	// The old base is superseded.
	if out := mustRefresh(t, repo, "ws-a", refreshReq(obs, id, r.ObservationSeq, "fp-1", 7)); out.Status != inventory.RefreshStale || out.Reason != "base_superseded" {
		t.Fatalf("superseded base: %+v", out)
	}
	changed := core(8, "192.0.2.70", "SER0000070", "core-70-renamed", itf(1, "Gi1/0/1", 6))
	ingestFP(t, repo, "ws-a", changed, "fp-2")
	if lv := liveOf(t, repo, "ws-a", id); lv.ContentChangedAt != timefmt.Format(testutil.Clock(8)) {
		t.Fatalf("content change not recorded: %+v", lv)
	}
	// Restart: a new repository over the same database reads the same times.
	if lv := liveOf(t, inventory.New(s), "ws-a", id); lv.ContentChangedAt != timefmt.Format(testutil.Clock(8)) || lv.RefreshCount != 0 {
		t.Fatalf("after restart: %+v", lv)
	}
}

// Every continuity check that fails sends the caller to the full path.
func TestRefreshRefusesWhatItCannotProve(t *testing.T) {
	repo, s := setup(t)
	obs := core(0, "192.0.2.71", "SER0000071", "core-71", itf(1, "Gi1/0/1", 6))
	r := ingestFP(t, repo, "ws-a", obs, "fp-1")
	id := r.Decision.DeviceID
	base := refreshReq(obs, id, r.ObservationSeq, "fp-1", 1)
	cases := map[string]func(q *inventory.RefreshRequest){
		"content_changed":    func(q *inventory.RefreshRequest) { q.ContentFingerprint = "fp-x" },
		"content_changed ":   func(q *inventory.RefreshRequest) { q.Quality = "partial" },
		"boot_epoch_changed": func(q *inventory.RefreshRequest) { q.BootEpoch = "boot-2" },
		"base_mismatch":      func(q *inventory.RefreshRequest) { q.Source = "snmp" },
		"base_mismatch ":     func(q *inventory.RefreshRequest) { q.Address = "192.0.2.99" },
		"base_superseded":    func(q *inventory.RefreshRequest) { q.BaseSeq = r.ObservationSeq + 100 },
		"device_or_live_view_missing": func(q *inventory.RefreshRequest) {
			q.DeviceID = "dev-missing"
		},
	}
	for want, mutate := range cases {
		q := base
		mutate(&q)
		out := mustRefresh(t, repo, "ws-a", q)
		if out.Status != inventory.RefreshStale || out.Reason != trim(want) {
			t.Fatalf("%s: %+v", want, out)
		}
	}
	// Another Workspace never sees this device.
	if out := mustRefresh(t, repo, "ws-b", base); out.Status != inventory.RefreshStale {
		t.Fatalf("cross workspace refresh: %+v", out)
	}
	// Bad requests.
	_, err := repo.RefreshObservation(ctx, "ws-a", inventory.RefreshRequest{DeviceID: id})
	wantCode(t, err, apperr.CodeBadRequest, "empty refresh")
	// Deactivated Workspace: refused inside the transaction.
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE workspaces SET status='inactive' WHERE id='ws-a'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = repo.RefreshObservation(ctx, "ws-a", base)
	wantCode(t, err, apperr.CodeConflict, "inactive workspace refresh")
	_, err = repo.IngestWith(ctx, "ws-a", core(2, "192.0.2.71", "SER0000071", "core-71"), inventory.IngestMeta{RequireActive: true})
	wantCode(t, err, apperr.CodeConflict, "inactive workspace intake")
	if lv := liveOf(t, repo, "ws-a", id); lv.RefreshCount != 0 {
		t.Fatalf("refused refresh wrote: %+v", lv)
	}
}

func trim(s string) string {
	for len(s) > 0 && s[len(s)-1] == ' ' {
		s = s[:len(s)-1]
	}
	return s
}

// A human decision, a conflict mark, a replacement or another source after
// the base observation invalidates the memo: the refresh is stale and an
// unconfirmed (provisional) device is never upgraded by refreshing.
func TestRefreshRevalidatesAfterDecisionsAndOtherSources(t *testing.T) {
	t.Run("confirm same", func(t *testing.T) {
		e := newReviewEnv(t)
		weak := weakObs(0, "192.0.2.72", "edge-72")
		w := ingestFP(t, e.repo, "ws-a", weak, "fp-w")
		p := w.Decision.DeviceID
		strong := core(5, "192.0.2.72", "SER0000072", "edge-72", itf(7, "Gi1/0/7", 6))
		r := ingest(t, e.repo, "ws-a", strong)
		if _, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionSame, ExpectedRevision: 1,
			TargetDeviceID: p, RequestKey: "req-refresh-same"}); err != nil {
			t.Fatal(err)
		}
		if out := mustRefresh(t, e.repo, "ws-a", refreshReq(weak, p, w.ObservationSeq, "fp-w", 6)); out.Status != inventory.RefreshStale {
			t.Fatalf("refresh after confirm: %+v", out)
		} else {
			t.Logf("confirm: %+v", out)
		}
	})
	t.Run("replacement", func(t *testing.T) {
		e := newReviewEnv(t)
		weak := weakObs(0, "192.0.2.73", "edge-73")
		w := ingestFP(t, e.repo, "ws-a", weak, "fp-w")
		p := w.Decision.DeviceID
		r := ingest(t, e.repo, "ws-a", core(5, "192.0.2.73", "SER0000073", "edge-73", itf(7, "Gi1/0/7", 6)))
		out, err := e.resolve(e.operator, "ws-a", r.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionReplacement, ExpectedRevision: 1,
			TargetDeviceID: p, RequestKey: "req-refresh-repl"})
		if err != nil || out.DeviceID == p {
			t.Fatalf("replacement: %+v %v", out, err)
		}
		res := mustRefresh(t, e.repo, "ws-a", refreshReq(weak, p, w.ObservationSeq, "fp-w", 6))
		if res.Status != inventory.RefreshStale {
			t.Fatalf("replaced device refreshed: %+v", res)
		}
		if lv := liveOf(t, e.repo, "ws-a", p); lv.RefreshCount != 0 {
			t.Fatalf("replaced device live view moved: %+v", lv)
		}
	})
	t.Run("conflict mark then rejection", func(t *testing.T) {
		e := newReviewEnv(t)
		obs := func(minute int, serial string) identity.Observation {
			return identity.Observation{ObservedAt: testutil.Clock(minute), Source: "fixture", ManagementAddress: "192.0.2.74",
				Vendor: "cisco", Serial: serial, ChassisID: "02:00:00:00:00:74", ChassisVerified: true, ChassisIDSubtype: identity.ChassisSubtypeMAC,
				BootEpoch: "b", Kind: "switch", Role: "core"}
		}
		base := obs(0, "FOC7474A1AA")
		a := ingestFP(t, e.repo, "ws-a", base, "fp-a")
		id := a.Decision.DeviceID
		// Same chassis, different serial: isolated, A marked conflict; A's
		// live view is unchanged, so only the identity guard can refuse.
		swap := ingest(t, e.repo, "ws-a", obs(2, "FOC9999Z9ZZ"))
		if swap.Disposition != inventory.DispositionIsolated || e.state(id) != "conflict" {
			t.Fatalf("swap: %+v state=%s", swap, e.state(id))
		}
		if out := mustRefresh(t, e.repo, "ws-a", refreshReq(base, id, a.ObservationSeq, "fp-a", 3)); out.Reason != "identity_conflict" {
			t.Fatalf("refresh of a device in conflict: %+v", out)
		}
		if _, err := e.resolve(e.operator, "ws-a", swap.ReviewID, inventory.ResolveRequest{Decision: inventory.DecisionRejected, ExpectedRevision: 1,
			RequestKey: "req-refresh-reject"}); err != nil {
			t.Fatal(err)
		}
		if e.state(id) != "verified" {
			t.Fatalf("rejection did not clear the conflict: %s", e.state(id))
		}
		// The human decision followed the base: the memo is revalidated
		// through the full path, never silently refreshed.
		if out := mustRefresh(t, e.repo, "ws-a", refreshReq(base, id, a.ObservationSeq, "fp-a", 4)); out.Reason != "device_changed" {
			t.Fatalf("refresh after a human decision: %+v", out)
		}
		if lv := liveOf(t, e.repo, "ws-a", id); lv.RefreshCount != 0 {
			t.Fatalf("refused refreshes wrote: %+v", lv)
		}
	})
	t.Run("another source", func(t *testing.T) {
		repo, _ := setup(t)
		obs := core(0, "192.0.2.75", "SER0000075", "core-75", itf(1, "Gi1/0/1", 6))
		r := ingestFP(t, repo, "ws-a", obs, "fp-1")
		other := obs
		other.Source = "snmp"
		other.ObservedAt = testutil.Clock(2)
		ingestFP(t, repo, "ws-a", other, "fp-other")
		if out := mustRefresh(t, repo, "ws-a", refreshReq(obs, r.Decision.DeviceID, r.ObservationSeq, "fp-1", 3)); out.Status != inventory.RefreshStale || out.Reason != "base_superseded" {
			t.Fatalf("refresh over another source: %+v", out)
		}
	})
	t.Run("address moved", func(t *testing.T) {
		repo, _ := setup(t)
		a := core(0, "192.0.2.76", "SER0000076", "core-76", itf(1, "Gi1/0/1", 6))
		ra := ingestFP(t, repo, "ws-a", a, "fp-a")
		// Device A moves away; a different device B takes the address.
		moved := core(2, "192.0.2.77", "SER0000076", "core-76", itf(1, "Gi1/0/1", 6))
		ingestFP(t, repo, "ws-a", moved, "fp-a2")
		ingestFP(t, repo, "ws-a", core(3, "192.0.2.76", "SER0000099", "core-99", itf(1, "Gi1/0/1", 6)), "fp-b")
		out := mustRefresh(t, repo, "ws-a", refreshReq(a, ra.Decision.DeviceID, ra.ObservationSeq, "fp-a", 4))
		if out.Status != inventory.RefreshStale {
			t.Fatalf("refresh after address reuse: %+v", out)
		}
	})
}
