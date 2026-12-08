package wsconfig

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/yikkrrtykj/monitor-autoconfig/internal/v1import"
)

// importReviewTx adds the import review checks (v1import.ReviewGaps) to
// the pre-flight of the latest V1 import run's linked import draft: a
// converted section or critical target removed from the draft fails it; a
// critical V1 value without a V2 target is listed as a review item (warn),
// so the persisted pre-flight bound to the Apply records it. Other drafts
// are unaffected; the import draft itself stays editable.
func importReviewTx(ctx context.Context, tx *sql.Tx, ws, draftID string, cand Aggregate, res *Result) error {
	var linked sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT json_extract(report, '$.review.draft_id') FROM import_runs WHERE workspace_id=? ORDER BY created_at DESC, id DESC LIMIT 1`, ws).Scan(&linked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !linked.Valid || linked.String != draftID {
		return nil
	}
	_, plan, err := v1import.LatestPlanTx(ctx, tx, ws)
	if err != nil {
		return err
	}
	body, err := json.Marshal(cand)
	if err != nil {
		return err
	}
	missing, review := v1import.ReviewGaps(plan.Conversion, body)
	for _, p := range missing {
		res.Checks = append(res.Checks, Check{ID: "import.review", Status: CheckFail, Reason: v1import.ReasonImportConversionMissing, Params: map[string]any{"path": p}})
		res.Errors++
	}
	for _, s := range review {
		res.Checks = append(res.Checks, Check{ID: "import.review", Status: CheckWarn, Reason: v1import.ReasonImportCriticalReview, Params: map[string]any{"source": s}})
		res.Warnings++
	}
	res.OK = res.Errors == 0
	return nil
}
