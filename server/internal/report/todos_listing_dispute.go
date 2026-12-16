package report

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/enum"
)

// （listing-dispute 组）新增的员工待办：需复核暂停、争议裁决超期（超管）；免审抽查 由系统出结论，不再是待办。
func (h *handlers) listingDisputeTodos(ctx context.Context, now time.Time, view roleView, add func(AdminTodo)) error {
	if !view.ops {
		return nil
	}
	q := h.d.DB
	var n int64
	var oldest *time.Time
	// 免审抽查由系统按抽检结果出结论（review.listing_followups），不再是员工待办。
	// 计量、对账暂停只能运营复核解除；指纹、附加量暂停由系统自动重测，只有系统判了例外（listing_auto_retests.human_reason）才进待办
	// （条件同 review.PausedNeedHumanSQL）；OldestAt = 暂停最久的那个（显示已暂停时长）
	if err := q.QueryRow(ctx, `SELECT count(*), min(COALESCE(l.paused_at, l.status_changed_at)) FROM listings l WHERE l.status = $1
		AND (l.pause_reason = ANY($2) OR (l.pause_reason = ANY($3) AND EXISTS (SELECT 1 FROM listing_auto_retests t WHERE t.listing_id = l.id AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason AND (t.human_reason IS NOT NULL OR t.next_at IS NULL))))`,
		enum.ListingPaused, []string{enum.PauseMetering, enum.PauseReconcile}, []string{enum.PauseFingerprint, enum.PauseOverhead}).Scan(&n, &oldest); err != nil {
		return err
	}
	add(AdminTodo{Type: "paused_reviews", Count: n, OldestAt: oldest, Target: "/admin/reviews?tab=paused-review"})
	// 超管：运营超过 dispute_decide_days 个工作日未裁决、已升级的争议。单管理员模式下裁决人就是超管本人，
	// 「升级给超管」没有意义（单子本来就在「争议」待办里、超期标红），不再单列待办；escalated_at 照记，供审计与「超期」标记
	if view.money && !approval.SingleAdmin(ctx, q) {
		if err := q.QueryRow(ctx, `SELECT count(*), min(escalated_at) FROM disputes WHERE escalated_at IS NOT NULL AND status IN ($1, $2)`,
			enum.DisputeOpen, enum.DisputeArbitrating).Scan(&n, &oldest); err != nil {
			return err
		}
		add(AdminTodo{Type: "disputes_escalated", Count: n, OldestAt: oldest, Target: "/admin/disputes?tab=escalated", DueAt: oldest, dueFrom: oldest})
	}
	return nil
}
