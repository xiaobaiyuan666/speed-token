package report

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
)

// 只读本人挂牌最近一条。复查已正常的保留七天供卖家核对，不暴露处理人、备注或原始证据。
func sellerStreamWarnings(ctx context.Context, q db.Querier, uid int64, lids []int64, now time.Time) (map[int64]*riskcore.StreamEvidence, error) {
	out := map[int64]*riskcore.StreamEvidence{}
	if len(lids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON(e.subject_id) e.subject_id,e.evidence,e.status,e.auto_rule
 FROM risk_events e JOIN listings l ON l.id=e.subject_id
 WHERE e.rule_code=$1 AND e.subject_type=$2 AND e.action=$3 AND e.subject_id=ANY($4) AND l.seller_id=$5
 ORDER BY e.subject_id,e.created_at DESC,e.id DESC`, riskcore.RuleStreamDelivery, enum.SubjectListing, enum.RiskAlert, lids, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var ev riskcore.StreamEvidence
		var status int16
		var rule *string
		if err := rows.Scan(&id, &ev, &status, &rule); err != nil {
			return nil, err
		}
		if ev.ListingID != ids.Format(ids.Listing, id) || ev.Until.IsZero() {
			continue
		}
		if status != enum.RiskPending && (rule == nil || ev.Recheck == nil || ev.Recheck.Phase != "recovered" || ev.Recheck.Until.Before(now.Add(-7*24*time.Hour))) {
			continue
		}
		out[id] = &ev
	}
	return out, rows.Err()
}
