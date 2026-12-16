package report

import (
	"context"
	"net/http"
	"sort"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 卖家统一待办（草图 6.3）。
// 原来卖家概览的待办由前端分 4～6 次请求拼（争议、采购单、扣款、采购对账单），失败静默丢；现在一个接口返回全部：
//   todos     需要你处理（每条带数量、截止时间、直达链接；只有一条时链接直接打开那一条），按紧急程度排序
//   handling  系统正在帮你处理（无需操作）：连接失败的挂牌系统将自动重测、对账单已自动锁定
//   banners   三类紧急状态，内容区顶部常驻横幅：有挂牌被系统暂停、有逾期欠款、卖出能力冻结
// 顶栏「待办 N」下拉、侧栏「收到的争议」角标、我的挂牌的「怎么办」都读它。

// SellerBanner 是卖家中心顶部的常驻横幅。
type SellerBanner struct {
	Type         string     `json:"type"` // paused_by_system / arrears / po_overdue / sell_frozen
	Count        int64      `json:"count,omitempty"`
	AmountMicros *int64     `json:"amount_micros,omitempty"`
	DueAt        *time.Time `json:"due_at,omitempty"`
	Target       string     `json:"target"`
	Note         string     `json:"note,omitempty"`
}

// SellerHandling 是「系统正在帮你处理」的一条。
type SellerHandling struct {
	Type      string     `json:"type"` // auto_retest / statement_auto_locked
	Count     int64      `json:"count"`
	NextAt    *time.Time `json:"next_at,omitempty"` // 自动重测：最近一次的时间
	Target    string     `json:"target"`
	ListingID string     `json:"listing_id,omitempty"` // 只有一个时，给「立即重测」用
}

// 自动重测还包括满足自动复核条件的指纹和附加量暂停。
// upstream_auth（Key 失效或欠费）不自动重测，要卖家换 Key。
var autoRetestReasons = []string{enum.PauseUnavailable, enum.PauseAddress, enum.PauseIdle, enum.PauseLowSuccess, enum.PauseFingerprint, enum.PauseOverhead}

// NextAutoRetest 按固定的退避策略（暂停后 30 分钟、2 小时、6 小时、24 小时各一次，之后每天一次）算下一次自动重测的时间。
func NextAutoRetest(pausedAt, now time.Time) time.Time {
	for _, d := range []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour, 24 * time.Hour} {
		if t := pausedAt.Add(d); t.After(now) {
			return t
		}
	}
	days := int(now.Sub(pausedAt)/(24*time.Hour)) + 1
	return pausedAt.Add(time.Duration(days) * 24 * time.Hour)
}

// todoRank：需要你处理的排序（越小越靠前）。已经在扣钱或马上要过期的在前。
func todoRank(t Todo) int {
	if t.Level == "danger" {
		return 0
	}
	if t.DaysLeft != nil && *t.DaysLeft <= 3 {
		return 1
	}
	if t.DueAt != nil {
		return 2
	}
	return 3
}

// GET /api/console/sell/todos
func (h *handlers) sellerTodosAPI(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	out, err := h.sellerTodos(r.Context(), uid, h.now())
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// SellerTodos 是 /sell/todos 的响应。
type SellerTodos struct {
	Todos           []Todo           `json:"todos"`
	Total           int64            `json:"total"`
	Handling        []SellerHandling `json:"handling"`
	Banners         []SellerBanner   `json:"banners"`
	IsSupplier      bool             `json:"is_supplier"`
	DisputesToReply int64            `json:"disputes_to_reply"`
	// RetestAt：系统暂停、会自动重测的挂牌 → 下一次自动重测时间（我的挂牌「怎么办」用；开关没开时为空）
	RetestAt map[string]time.Time `json:"retest_at"`
	// PauseMaxDays：暂停满多少天自动下架（设置项 pause_max_days，与 asset.pause_timeout 同口径，默认 30）
	PauseMaxDays int64 `json:"pause_max_days"`
}

func (h *handlers) sellerTodos(ctx context.Context, uid int64, now time.Time) (*SellerTodos, error) {
	q := h.d.DB
	out := &SellerTodos{Todos: []Todo{}, Handling: []SellerHandling{}, Banners: []SellerBanner{}, RetestAt: map[string]time.Time{}, PauseMaxDays: 30}
	if v, err := h.d.Settings.Int64(ctx, "pause_max_days"); err == nil && v > 0 {
		out.PauseMaxDays = v
	}
	add := func(t Todo) {
		if t.Count > 0 {
			out.Todos = append(out.Todos, t)
		}
	}
	var canSell, frozen bool
	var frozenReason *string
	if err := q.QueryRow(ctx, `SELECT u.can_sell, COALESCE(sp.status = $2, false), u.sell_frozen_reason
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id WHERE u.id = $1`, uid, enum.SellerFrozen).Scan(&canSell, &frozen, &frozenReason); err != nil {
		if db.IsNoRows(err) {
			return nil, httpx.E(httpx.CodeUnauthorized, "账号不可用")
		}
		return nil, err
	}
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM supplier_profiles WHERE user_id = $1)
		OR EXISTS (SELECT 1 FROM purchase_orders WHERE supplier_id = $1 AND status > $2)`, uid, enum.PODraft).Scan(&out.IsSupplier); err != nil {
		return nil, err
	}
	if err := h.kycExpiringTodo(ctx, uid, now, add); err != nil {
		return nil, err
	}
	if !canSell && !frozen {
		return out, nil
	}
	if frozen {
		b := SellerBanner{Type: "sell_frozen", Target: "/sell/profile?tab=status"}
		if frozenReason != nil {
			b.Note = *frozenReason
		}
		out.Banners = append(out.Banners, b)
	}
	if err := h.sellerBaseTodos(ctx, uid, now, add); err != nil {
		return nil, err
	}
	if err := h.sellerExtraTodos(ctx, uid, now, add, out); err != nil {
		return nil, err
	}
	if err := h.sellerB3Todos(ctx, uid, now, add); err != nil { // 高于新限价、自动调价需确认
		return nil, err
	}
	if err := h.sellerBanners(ctx, uid, now, out); err != nil {
		return nil, err
	}
	if err := h.sellerHandling(ctx, uid, now, out); err != nil {
		return nil, err
	}
	sort.SliceStable(out.Todos, func(i, j int) bool { return todoRank(out.Todos[i]) < todoRank(out.Todos[j]) })
	for _, t := range out.Todos {
		out.Total += t.Count
	}
	return out, nil
}

// sellerExtraTodos：原来前端自己拼的（争议、平台采购）与方案补的（补充资料、可申请结算、账户问题、供应商退回、发票驳回、申诉结论），
// 以及认定程序待申诉。
func (h *handlers) sellerExtraTodos(ctx context.Context, uid int64, now time.Time, add func(Todo), out *SellerTodos) error {
	q := h.d.DB
	var n, one int64
	var due *time.Time
	var ref *string
	// 争议待你回应（回应期内、还没回应的）：只有一笔时直达那一笔
	if err := q.QueryRow(ctx, `SELECT count(*), min(seller_reply_deadline), COALESCE(min(id), 0), min(dispute_no) FROM disputes
		WHERE seller_id = $1 AND status = $2 AND seller_reply IS NULL AND seller_reply_deadline > $3`, uid, enum.DisputeSellerReply, now).
		Scan(&n, &due, &one, &ref); err != nil {
		return err
	}
	out.DisputesToReply = n
	t := Todo{Type: "disputes_to_reply", Count: n, Target: "/sell/disputes?status=seller_reply", Level: "warn"}
	if due != nil {
		t.DueAt, t.DaysLeft = due, daysLeft(now, *due)
	}
	if n == 1 {
		t.Target += "&id=" + ids.Format(ids.Dispute, one)
		if ref != nil {
			t.Ref = *ref
		}
	}
	add(t)
	// 平台采购单待确认（7 天内不确认自动取消）
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(min(id), 0) FROM purchase_orders WHERE supplier_id = $1 AND status = $2`,
		uid, enum.POSupplierConfirming).Scan(&n, &one); err != nil {
		return err
	}
	t = Todo{Type: "po_to_confirm", Count: n, Target: "/sell/purchase-orders?tab=pending"}
	if n == 1 {
		t.Target = "/sell/purchase-orders/" + ids.Format(ids.PurchaseOrder, one)
	}
	add(t)
	// 平台采购扣款在申辩期内
	if err := q.QueryRow(ctx, `SELECT count(*), min(appeal_deadline), COALESCE(min(id), 0) FROM po_deductions
		WHERE supplier_id = $1 AND status = $2 AND (appeal_deadline IS NULL OR appeal_deadline > $3)`, uid, enum.PODedNotified, now).Scan(&n, &due, &one); err != nil {
		return err
	}
	t = Todo{Type: "po_deductions_appeal", Count: n, Target: "/sell/po-deductions?tab=notified"}
	if due != nil {
		t.DueAt, t.DaysLeft = due, daysLeft(now, *due)
	}
	if n == 1 {
		t.Target = "/sell/po-deductions/" + ids.Format(ids.PODeduction, one)
	}
	add(t)
	// 采购对账单待确认（逾期视为确认）
	if err := q.QueryRow(ctx, `SELECT count(*), min(confirm_deadline), COALESCE(min(id), 0) FROM po_statements
		WHERE supplier_id = $1 AND status = $2 AND confirm_deadline > $3`, uid, enum.POStmtPendingConfirm, now).Scan(&n, &due, &one); err != nil {
		return err
	}
	t = Todo{Type: "po_statements_confirm", Count: n, Target: "/sell/po-statements?tab=pending_confirm"}
	if due != nil {
		t.DueAt, t.DaysLeft = due, daysLeft(now, *due)
	}
	if n == 1 {
		t.Target = "/sell/po-statements/" + ids.Format(ids.POStatement, one)
	}
	add(t)
	// 采购对账单待开票（等的是供应商开票，所以放在卖家待办；系统每 3 天站内信提醒一次，确认超过 30 天仍没开票的才回到员工待办）
	if err := q.QueryRow(ctx, `SELECT count(*), min(COALESCE(confirmed_at, created_at)), COALESCE(min(id), 0) FROM po_statements
		WHERE supplier_id = $1 AND status = $2 AND net_payable > 0`, uid, enum.POStmtConfirmed).Scan(&n, &due, &one); err != nil {
		return err
	}
	t = Todo{Type: "po_statements_to_invoice", Count: n, Target: "/sell/po-statements?tab=to_invoice"}
	if n == 1 {
		t.Target = "/sell/po-statements/" + ids.Format(ids.POStatement, one)
	}
	add(t)
	// 追偿款未结清（开放市场收入相应暂挂）
	var amt int64
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(to_receivable - recovered), 0)::bigint, COALESCE(min(id), 0) FROM po_deductions
		WHERE supplier_id = $1 AND status = $2 AND recovered < to_receivable`, uid, enum.PODedEffective).Scan(&n, &amt, &one); err != nil {
		return err
	}
	t = Todo{Type: "po_recovery_open", Count: n, Target: "/sell/po-deductions?tab=effective", AmountMicros: &amt}
	if n == 1 {
		t.Target = "/sell/po-deductions/" + ids.Format(ids.PODeduction, one)
	}
	add(t)
	// 补充资料：挂牌审核要求补充（草稿 + need_more）、实名审核要求补充
	if err := q.QueryRow(ctx, `SELECT count(DISTINCT r.listing_id) FROM listing_reviews r JOIN listings l ON l.id = r.listing_id
		WHERE l.seller_id = $1 AND r.status = $2`, uid, enum.ReviewNeedMore).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "listings_need_more", Count: n, Target: "/sell/listings?tab=attention"})
	if err := q.QueryRow(ctx, `SELECT count(*) FROM identity_verifications WHERE user_id = $1 AND status = $2`, uid, enum.KYCNeedMore).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "kyc_need_more", Count: n, Target: "/account?tab=kyc"})
	// 可申请结算：已锁定、还没放进进行中的结算申请的对账单
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(s.payable_amount), 0)::bigint FROM statements s
		WHERE s.seller_id = $1 AND s.status = $2 AND s.payable_amount > 0
		  AND NOT EXISTS (SELECT 1 FROM settlement_requests r WHERE r.seller_id = s.seller_id AND s.id = ANY (r.statement_ids) AND r.status NOT IN ($3, $4))`,
		uid, enum.StatementLocked, enum.SettleRejected, enum.SettleCanceled).Scan(&n, &amt); err != nil {
		return err
	}
	a := amt
	add(Todo{Type: "settle_available", Count: n, Target: "/sell/statements?tab=statements", AmountMicros: &a})
	// 账户问题：收款账户核验失败
	if err := q.QueryRow(ctx, `SELECT count(*) FROM payout_accounts WHERE user_id = $1 AND status = $2`, uid, enum.PayoutFailed).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "payout_account_failed", Count: n, Target: "/sell/profile?tab=payout", Level: "warn"})
	// 企业卖家开通后还没有收款账户：提前加，让核验和冷却期在第一张对账单出来前走完（「开通引导提示先添加收款账户」）
	if err := q.QueryRow(ctx, `SELECT count(*) FROM users u WHERE u.id = $1 AND u.can_sell AND u.kyc_type = $2
		AND NOT EXISTS (SELECT 1 FROM payout_accounts p WHERE p.user_id = u.id AND p.status IN ($3, $4))`,
		uid, enum.KYCEnterprise, enum.PayoutPending, enum.PayoutVerified).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "payout_account_missing", Count: n, Target: "/sell/profile?tab=payout"})
	// 供应商申请被退回补充
	if err := q.QueryRow(ctx, `SELECT count(*) FROM supplier_applications WHERE user_id = $1 AND status = $2`, uid, enum.SupplierAppReturned).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "supplier_app_returned", Count: n, Target: "/sell/supplier"})
	// 采购发票被驳回（同一张采购对账单之后没有再传、也没被确认的）
	if err := q.QueryRow(ctx, `SELECT count(*) FROM po_supplier_invoices x WHERE x.supplier_id = $1 AND x.status = $2
		AND NOT EXISTS (SELECT 1 FROM po_supplier_invoices y WHERE y.statement_id = x.statement_id AND y.created_at > x.created_at)
		AND NOT EXISTS (SELECT 1 FROM po_statements s WHERE s.id = x.statement_id AND s.status <> $3)`,
		uid, enum.POInvRejected, enum.POStmtConfirmed).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "po_invoice_rejected", Count: n, Target: "/sell/po-statements?tab=all"})
	// 申诉有结论（7 天内）
	if err := q.QueryRow(ctx, `SELECT count(*) FROM trust_appeals WHERE seller_id = $1 AND status IN (2, 3) AND decided_at >= $2`,
		uid, now.Add(-7*24*time.Hour)).Scan(&n); err != nil {
		return err
	}
	add(Todo{Type: "trust_appeal_decided", Count: n, Target: "/sell/grade?tab=appeals"})
	// 认定程序待申诉：证据包已披露、还没申诉、申诉截止前
	if err := q.QueryRow(ctx, `SELECT count(*), min(appeal_deadline) FROM seller_cases WHERE seller_id = $1 AND status = $2 AND appeal_deadline > $3`,
		uid, enum.CaseDisclosed, now).Scan(&n, &due); err != nil {
		return err
	}
	t = Todo{Type: "case_appeal_pending", Count: n, Target: "/sell/cases", Level: "warn"}
	if due != nil {
		t.DueAt, t.DaysLeft = due, daysLeft(now, *due)
	}
	add(t)
	return nil
}

// sellerBanners：有挂牌被系统暂停、有逾期欠款（卖家欠款、平台采购追偿逾期）。卖出能力冻结在 sellerTodos 里。
func (h *handlers) sellerBanners(ctx context.Context, uid int64, now time.Time, out *SellerTodos) error {
	q := h.d.DB
	var n int64
	if err := q.QueryRow(ctx, `SELECT count(*) FROM listings WHERE seller_id = $1 AND status = $2 AND paused_by IN ($3, $4)`,
		uid, enum.ListingPaused, enum.PausedBySystem, enum.PausedByRisk).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		out.Banners = append(out.Banners, SellerBanner{Type: "paused_by_system", Count: n, Target: "/sell/listings?status=paused"})
	}
	var debt int64
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT debt FROM seller_balances WHERE seller_id = $1), 0)`, uid).Scan(&debt); err != nil {
		return err
	}
	if debt > 0 {
		d := debt
		out.Banners = append(out.Banners, SellerBanner{Type: "arrears", AmountMicros: &d, Target: "/sell/statements?tab=flow"})
	}
	po, err := wallet.POOverdueOwed(ctx, q, uid)
	if err != nil {
		return err
	}
	if po > 0 {
		var due *time.Time
		if err := q.QueryRow(ctx, `SELECT min(pay_due_at) FROM po_deductions WHERE supplier_id = $1 AND status = $2 AND recovered < to_receivable
			AND overdue_at IS NOT NULL`, uid, enum.PODedEffective).Scan(&due); err != nil {
			return err
		}
		p := po
		out.Banners = append(out.Banners, SellerBanner{Type: "po_overdue", AmountMicros: &p, DueAt: due, Target: "/sell/po-deductions?tab=effective"})
	}
	return nil
}

// sellerHandling：系统正在帮你处理。
func (h *handlers) sellerHandling(ctx context.Context, uid int64, now time.Time, out *SellerTodos) error {
	q := h.d.DB
	{ // 「暂停后自动重测」是内置规则（原开关 auto_listing_retest 已删除）
		// 优先用任务实际排的 next_at（listing_auto_retests）；任务还没对齐到这一轮暂停时按退避推算；
		// 已有跟踪行但 next_at 为空（反复出现转人工、需换 Key 等）表示系统不会再自动重测，不显示。
		rows, err := q.Query(ctx, `SELECT l.id, COALESCE(l.paused_at, l.status_changed_at), r.listing_id IS NOT NULL, r.next_at
			FROM listings l LEFT JOIN listing_auto_retests r ON r.listing_id = l.id AND r.paused_at=l.paused_at AND r.pause_reason=l.pause_reason
			WHERE l.seller_id = $1 AND l.status = $2 AND l.paused_by = $3 AND l.pause_reason = ANY ($4)`,
			uid, enum.ListingPaused, enum.PausedBySystem, autoRetestReasons)
		if err != nil {
			return err
		}
		var next *time.Time
		var one string
		var n int64
		for rows.Next() {
			var id int64
			var at time.Time
			var tracked bool
			var sched *time.Time
			if err := rows.Scan(&id, &at, &tracked, &sched); err != nil {
				rows.Close()
				return err
			}
			if tracked && sched == nil {
				continue
			}
			t := NextAutoRetest(at, now)
			if sched != nil {
				t = *sched
			}
			lid := ids.Format(ids.Listing, id)
			out.RetestAt[lid] = t
			if next == nil || t.Before(*next) {
				next = &t
			}
			one = lid
			n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n > 0 {
			hh := SellerHandling{Type: "auto_retest", Count: n, NextAt: next, Target: "/sell/listings?status=paused"}
			if n == 1 {
				hh.ListingID = one
			}
			out.Handling = append(out.Handling, hh)
		}
	}
	// 近 7 天系统自动锁定的对账单（statement.auto_lock）
	var n int64
	if err := q.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE rule = 'statement.auto_lock' AND outcome = 1 AND user_id = $1 AND created_at >= $2`,
		uid, now.Add(-7*24*time.Hour)).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		out.Handling = append(out.Handling, SellerHandling{Type: "statement_auto_locked", Count: n, Target: "/sell/statements?tab=statements"})
	}
	return nil
}
