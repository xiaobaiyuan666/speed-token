package report

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// 认定程序的员工待办：
//
//	cases_to_conclude  运营：卖家已申诉（含要求复测、待登记复测结果的），或已披露且申诉已截止、卖家没申诉的 —— 待出结论
//
// 超管出结论或单管理员模式下出结论即结案，「认定程序结论待复核」（cases_to_review）待办删除。
func (h *handlers) caseTodos(ctx context.Context, now time.Time, view roleView, add func(AdminTodo)) error {
	if !view.ops {
		return nil
	}
	q := h.d.DB
	var n, retest int64
	var oldest *time.Time
	if err := q.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE appeal_retest AND retest_result IS NULL),
		min(COALESCE(appealed_at, appeal_deadline)) FROM seller_cases
		WHERE status IN ($1, $2) AND appeal_deadline <= $3`, enum.CaseAppealed, enum.CaseDisclosed, now).Scan(&n, &retest, &oldest); err != nil {
		return err
	}
	t := AdminTodo{Type: "cases_to_conclude", Count: n, OldestAt: oldest, Target: "/admin/cases?tab=conclude"}
	if retest > 0 {
		t.Breakdown = map[string]int64{"retest": retest}
	}
	add(t)
	return nil
}
