package ping

import (
	"context"
	"testing"
	"time"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/apperr"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/infra"
	"github.com/yikkrrtykj/monitor-autoconfig/internal/testutil"
)

// V2.0-C C5: when the authorization windows of the requested range exceed
// the query budget (own windows or another holder's), the history read is
// refused with an explicit, language-neutral reason instead of silently
// truncating the windows (which could misattribute another holder's
// samples). Within the budget the same data reads normally.
func TestC5HistoryWindowBudgetIsAnExplicitError(t *testing.T) {
	for _, holder := range []string{"ws-a", "ws-b"} {
		t.Run("windows of "+holder, func(t *testing.T) {
			st := testutil.Store(t)
			testutil.Workspace(t, st, "ws-a")
			testutil.Workspace(t, st, "ws-b")
			base := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
			s := time.Second
			// ws-a holds one long window; holder gets budget+1 short ones.
			end := base.Add(time.Duration(HistoryWindowBudget+2) * 4 * s)
			if holder != "ws-a" {
				seedPlayerWindow(t, st, "ws-a", "10.10.1.21", base, nil)
			}
			for i := 0; i <= HistoryWindowBudget; i++ {
				from := base.Add(time.Duration(i) * 4 * s)
				to := from.Add(2 * s)
				seedPlayerWindow(t, st, holder, "10.10.1.21", from, &to)
			}
			l := map[string]string{"job": "player-ping", "instance": "10.10.1.21"}
			rd := &rangeFake{series: probes(l, base, end, s, always(1), nil, 3)}
			h := &Historian{Reader: rd, Attributor: infra.StoreAttributor{Store: st}, Store: st, Retention: MaxHistorySpan,
				Timeout: 5 * time.Second, Now: func() time.Time { return end }}
			h.Init()
			tgt := Result{Target: Target{Key: "player-ping|10.10.1.21", Job: "player-ping", Category: CategoryPlayer, Address: "10.10.1.21", Origin: OriginPlayer, Scope: "ok"}}
			_, err := h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: end},
				func(string) time.Duration { return s })
			if apperr.ReasonOf(err) != "history_window_budget_exceeded" || apperr.As(err).Code != apperr.CodeBadRequest {
				t.Fatalf("over-budget read: %v", err)
			}
			// A range within the budget reads.
			if _, err := h.Read(context.Background(), "ws-a", viewOf(tgt), HistoryRequest{Keys: []string{tgt.Key}, Start: base, End: base.Add(40 * s)},
				func(string) time.Duration { return s }); err != nil {
				t.Fatalf("in-budget read: %v", err)
			}
		})
	}
}
