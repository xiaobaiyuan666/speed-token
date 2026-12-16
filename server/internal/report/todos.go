package report

import (
	"net/http"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/httpx"
)

// 员工待办的轻量接口、处理时限、发起记录与员工通知。

// todoLimit 是一类待办的处理时限：hours 按自然小时，workdays 按工作日（只跳周末，同争议口径）。
type todoLimit struct {
	hours    int
	workdays int
}

// todoLimits 是方案的处理时限（上架 24 小时、退款 1 个工作日、结算 3 个工作日、争议初筛 1 个工作日）。
// 风控 L3 的 4 小时只算 L3 那部分（riskL3Limit，在 adminTodos 里单独算）；四眼复核类按「第二人 1 个工作日」；
// 其余类型没有时限，顶栏归「其他」。
var todoLimits = map[string]todoLimit{
	"listing_reviews":    {hours: 24},
	"refund_reviews":     {workdays: 1},
	"settlement_reviews": {workdays: 3},
	"settlement_payouts": {workdays: 3},
	"settlement_failed":  {workdays: 3},
	"disputes":           {workdays: 1}, // 待受理；待裁决按 dispute_decide_days，在 adminTodos 里单独算
	// 需要第二人处理的复核 / 审批——经办已经做完，第二人 1 个工作日内处理（与退款、争议初筛同口径）
	"adjustment_reviews":      {workdays: 1},
	"offline_recharge_review": {workdays: 1},
	"po_review":               {workdays: 1},
	"po_approve":              {workdays: 1},
	"po_payments_review":      {workdays: 1},
	"po_top_ups":              {workdays: 1},
	"po_sale_prices":          {workdays: 1},
	"po_deductions_approve":   {workdays: 1},
	"po_deductions_review":    {workdays: 1},
	"po_deductions_appealed":  {workdays: 1},
	"supplier_apps_review":    {workdays: 1},
	// 用户「联系平台」留言 1 个工作日内回复（与退款、争议初筛同口径）
	"contact_requests": {workdays: 1},
	// 自营挂牌暂停 24 小时内要有人处理（重新验真、解除暂停或下架）
	"selfop_paused": {hours: 24},
}

// riskL3Limit：风控 L3（暂停结算、拦截 Key；暂停挂牌不单独计时）要在 4 小时内有人工结论（02 第 12 节「L3 及以上必须有人工复核结论」）。
const riskL3Limit = 4 * time.Hour

func (l todoLimit) due(from time.Time) time.Time {
	if l.workdays > 0 {
		return market.AddWorkdays(from, l.workdays)
	}
	return from.Add(time.Duration(l.hours) * time.Hour)
}

// markDue 给有时限的待办算到期时间：已过 → overdue；剩余不到时限的四分之一 → due_soon。
func markDue(items []AdminTodo, now time.Time) {
	for i := range items {
		t := &items[i]
		var due, from time.Time
		switch l, ok := todoLimits[t.Type]; {
		case t.DueAt != nil && t.dueFrom != nil: // 来源处已按各状态的时限算好
			due, from = *t.DueAt, *t.dueFrom
		case ok && t.OldestAt != nil:
			due, from = l.due(*t.OldestAt), *t.OldestAt
			t.DueAt = &due
		default:
			continue
		}
		total := due.Sub(from)
		switch left := due.Sub(now); {
		case left <= 0:
			t.Overdue = true
		case left*4 <= total:
			t.DueSoon = true
		}
	}
}

// GET /api/admin/todos：只返回待办（顶栏、工作台、侧栏角标、采购页每 60 秒和切换路由时刷新，不再拉整个大盘），按角色过滤同运营总览。
// items 是「待我处理」（排除我自己发起 / 经办、要别人复核的），waiting 是「我发起、等别人」；
// 超管可带 ?role=ops|finance 按某个角色的视角看（工作台角色切换）。待办 10 秒短缓存，?fresh=1 不读缓存（todos_cache.go）。
func (h *handlers) adminTodosOnly(w http.ResponseWriter, r *http.Request) error {
	view, me, err := staffTodoView(r)
	if err != nil {
		return err
	}
	items, err := h.cachedAdminTodos(r.Context(), h.now(), view, me, r.URL.Query().Get("fresh") == "1")
	if err != nil {
		return err
	}
	waiting, err := h.waitingTodos(r.Context(), me)
	if err != nil {
		return err
	}
	var total, overdue, soon int64
	for _, t := range items {
		total += t.Count
		if t.Overdue {
			overdue++
		} else if t.DueSoon {
			soon++
		}
	}
	httpx.OK(w, map[string]any{"items": items, "total": total, "overdue_types": overdue, "due_soon_types": soon, "waiting": waiting})
	return nil
}
