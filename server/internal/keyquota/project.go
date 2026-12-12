package keyquota

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
)

// 项目周期预算：与 Key 周期额度同一套周期起止（PeriodBounds）与「已用」口径，
// 只是把求和范围从一把 Key 换成一个项目。
//
// 口径：已用 = 本周期内记在这个项目名下的已入账费用：usage_records.project_id = 项目（计量时从 Key 抄下的请求当时归属）、
// billing_state = 1、request_time 落在 [起点, now]，同样排除已全额退回的自买兜底记录（notSelfRefunded）。
// 不按「项目当前的 Key」去求和：Key 中途换了项目，换之前的花费仍算在原项目（与用量按项目分组、导出一致，页面与网关看到同一个数）。
// 走 usage_records_project_idx (project_id, request_time) WHERE project_id IS NOT NULL。

// ProjectUsedBetween 返回项目在 [start, now] 内已入账的费用（微元）。
func ProjectUsedBetween(ctx context.Context, q db.Querier, projectID int64, start, now time.Time) (int64, error) {
	var used int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(r.buyer_cost), 0)::bigint FROM usage_records r
		WHERE r.project_id = $1 AND r.request_time >= $2 AND r.request_time <= $3 AND r.billing_state = 1`+notSelfRefunded, projectID, start, now).Scan(&used)
	return used, err
}

// ProjectPeriodUsage 读项目的预算设置并算出当前周期的已用费用。项目不存在返回 db 的 no rows 错误。
func ProjectPeriodUsage(ctx context.Context, q db.Querier, projectID int64, now time.Time) (Usage, error) {
	var u Usage
	if err := q.QueryRow(ctx, `SELECT budget_period, budget_limit_micros FROM projects WHERE id = $1`, projectID).Scan(&u.Period, &u.LimitMicros); err != nil {
		return u, err
	}
	if u.Period == PeriodNone {
		return u, nil
	}
	u.Start, u.End = PeriodBounds(u.Period, now)
	used, err := ProjectUsedBetween(ctx, q, projectID, u.Start, now)
	u.UsedMicros = used
	return u, err
}
