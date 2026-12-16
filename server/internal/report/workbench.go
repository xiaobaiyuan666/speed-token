package report

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 统一待办工作台。
//
// 需要第二人处理的事（四眼）集中在 approvalDefs：同一份定义同时生成
//   - 待办计数（「待我处理」：排除我自己发起 / 经办的行）；
//   - 「我发起、等别人」计数（只读）；
//   - 「我的审批」行列表（类型、金额、发起人、等待时长，能一键处理的给快捷按钮）。
// 不建通用审批引擎，只是汇总各业务表里待处理的行；按四眼规则只列我能处理的（各业务接口本身仍会再校验）。

// 工作台「审核」卡片与各页角标同一口径：
//   - 上架审核（listing_reviews）不计系统还在确认中的单（转人工原因只有首个上架基线拟合中，admin.go）；上架审核页「待审核」角标读同一个数（todoCount(listing_reviews)），系统确认中的单在列表里仍列出、标灰显示「系统确认中」；
//   - 待收录模型（catalog_gaps）只计卖家申请收录的和近 catalogGapTodoWindow 内新出现的模型名（todos_seller_b3.go）。
const catalogGapTodoWindow = 7 * 24 * time.Hour

// who 是一类待办归谁处理（与业务接口的角色白名单一致；超管恒可处理）。
type who int8

const (
	whoOps     who = iota + 1 // 运营（含超管）
	whoFinance                // 财务（含超管）
	whoSuper                  // 只有超管
)

func (w who) visible(v roleView) bool {
	switch w {
	case whoOps:
		return v.ops
	case whoFinance:
		return v.money
	default:
		return v.super
	}
}

// approvalDef 是一类四眼待办。SQL 片段只拼常量（枚举值用 %d 写进去），不拼用户输入。
type approvalDef struct {
	Type          string // 待办类型（与总览、顶栏一致）
	Title         string // 「我的审批」里的类型名
	Who           who
	From          string // FROM 子句（别名 x）
	Where         string // 待处理条件
	Initiator     string // 发起 / 经办人列（staff.id）：等于我时不进「待我处理」，进「我发起、等别人」
	Amount        string // 金额表达式（微元；没有金额写 0）
	Since         string // 等待起点
	IDKind        ids.Kind
	Ref           string // 行的说明（编号、原因等）
	Subject       string // 相关用户（users.id，展示名称用；没有写 NULL）
	Target        string // 待办落点（页签 + 筛选）
	WaitingTarget string // 经办人查看进度，避免跳进只显示可处理项目的审批页
	Quick         string // 前端快捷处理的类型（空 = 只能「打开」）

	// 以下为审查修正：
	AlsoMine  string // 除 Initiator 外，还算「我经办过」的条件（$1 = 我）：复核人、改过 / 提交过草稿的人。业务接口不让这些人再处理
	SuperOnly string // 满足时只算超管的待办（如追加后超过审批线、命中关联）；可含 {po_review_threshold}
	RowAmount string // 「我的审批」行里显示的金额（带正负号）；空 = 同 Amount
	Detail    string // 行的补充说明（text，可为 NULL）：调账方向、设置旧值→新值、对公订单金额与经办说明
	Warn      string // 需要特别留意的提示（text，NULL = 没有），前端标红
	QuickIf   string // 满足时才给快捷按钮（空 = 恒给）；不满足只给「打开」
	RowLink   bool   // 「我的审批」行的落点带 &id=<这一行的编号>，落地页直接打开这一条的详情抽屉
}

func (a approvalDef) cond(extra string) string {
	return ` FROM ` + a.From + ` WHERE ` + a.Where + extra
}

// mine 是「这单是我发起或经办过的」（$1 = 我）：这些单我不能处理，进「我发起、等别人」。
func (a approvalDef) mine() string {
	m := `COALESCE(` + a.Initiator + ` = $1, false)`
	if a.AlsoMine != "" {
		m += ` OR COALESCE(` + a.AlsoMine + `, false)`
	}
	return `(` + m + `)`
}

// forMe 是「待我处理」的附加条件：排除我经办过的；不是超管时再排除只有超管能处理的行。
func (h *handlers) forMe(ctx context.Context, a approvalDef, view roleView) string {
	c := ` AND NOT ` + a.mine()
	if a.SuperOnly != "" && !view.super {
		c += ` AND NOT COALESCE(` + h.fillSettings(ctx, a.SuperOnly) + `, false)`
	}
	return c
}

// fillSettings 把 SQL 片段里的 {po_review_threshold} 换成设置值（整数，来自系统设置，不是用户输入）。
func (h *handlers) fillSettings(ctx context.Context, s string) string {
	if !strings.Contains(s, "{po_review_threshold}") {
		return s
	}
	th := int64(50_000_000_000)
	if v, err := h.d.Settings.Int64(ctx, "po_review_threshold"); err == nil && v >= 0 {
		th = v
	}
	return strings.ReplaceAll(s, "{po_review_threshold}", strconv.FormatInt(th, 10))
}

// moneySQL 把微元列格式化成「¥1,234.56」（只用于说明文字）。
func moneySQL(col string) string {
	return `('¥' || to_char((` + col + `) / 1000000.0, 'FM999,999,999,990.00'))`
}

// poDraftedSQL：改过或提交过这张采购单草稿的员工（与 procurement.draftedBy 同口径）。
var poDraftedSQL = fmt.Sprintf(`EXISTS (SELECT 1 FROM po_events e WHERE e.po_id = x.id AND e.actor_type = %d AND e.actor_id = $1 AND e.action IN ('created', 'updated', 'submitted'))`, enum.ActorStaff)

// offlineCreditSQL：对公入账复核通过时真正入账的金额（经办人登记的到账金额，payment.ReviewOfflineConfirm 按它入账）。
const offlineCreditSQL = `(x.confirm_payload->>'amount_micros')::bigint`

// 单管理员模式仍保留需要人工处理的扣款例外与申辩。
var approvalDefs = []approvalDef{
	{Type: "adjustment_reviews", Title: "调账复核", Who: whoSuper, From: "adjustments x", Where: fmt.Sprintf("x.status = %d", enum.ApprovalPending),
		Initiator: "x.applicant_id", Amount: "abs(x.amount)", Since: "x.created_at", IDKind: ids.Adjustment, Ref: "x.reason", Subject: "x.target_id",
		Target: "/admin/adjustments?status=pending", Quick: "adjustment",
		RowAmount: "x.amount", Detail: `CASE WHEN x.amount < 0 THEN '扣减 ' ELSE '增加 ' END || ` + moneySQL("abs(x.amount)"),
		Warn: `CASE WHEN x.amount < 0 THEN '扣减余额' END`},
	{Type: "offline_recharge_review", Title: "对公入账复核", Who: whoFinance, From: "recharge_orders x",
		Where:     fmt.Sprintf("x.channel = %d AND x.status = %d AND x.confirm_submitted_at IS NOT NULL", enum.ChannelOffline, enum.RechargePending),
		Initiator: "x.confirmed_by", Amount: "COALESCE(" + offlineCreditSQL + ", x.amount)", Since: "x.confirm_submitted_at", IDKind: ids.RechargeOrder, Ref: "x.order_no", Subject: "x.user_id",
		Target: "/admin/recharge-orders?tab=offline&sub=offline_review", Quick: "offline_recharge", RowLink: true,
		Detail: `'登记到账 ' || COALESCE(` + moneySQL(offlineCreditSQL) + `, '—') || '，订单金额 ' || ` + moneySQL("x.amount") +
			` || COALESCE('；说明：' || NULLIF(btrim(x.confirm_payload->>'note'), ''), '')`,
		Warn:    `CASE WHEN ` + offlineCreditSQL + ` IS DISTINCT FROM x.amount THEN '登记到账金额与订单金额不一致，请回原页面核对回单' END`,
		QuickIf: offlineCreditSQL + ` = x.amount`},
	{Type: "po_deductions_review", Title: "质量扣款复核", Who: whoFinance, From: "po_deductions x JOIN purchase_orders p ON p.id = x.po_id",
		Where:     fmt.Sprintf("x.status = %d", enum.PODedPendingReview),
		Initiator: "x.created_by", Amount: "x.amount", Since: "x.created_at", IDKind: ids.PODeduction, Ref: "p.po_no", Subject: "p.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=ded_review", WaitingTarget: "/admin/procurement?tab=deductions&sub=review", RowLink: true},
	{Type: "po_deductions_appealed", Title: "扣款申辩裁定", Who: whoFinance, From: "po_deductions x JOIN purchase_orders p ON p.id = x.po_id",
		Where:     fmt.Sprintf("x.status = %d", enum.PODedAppealed),
		Initiator: "x.created_by", Amount: "x.amount", Since: "COALESCE(x.appealed_at, x.updated_at)", IDKind: ids.PODeduction, Ref: "p.po_no", Subject: "p.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=ded_appealed", WaitingTarget: "/admin/procurement?tab=deductions&sub=appealed", RowLink: true},
}

// 多人采购必须由不同员工经办，工作台、待办和「等别人」共用同一组限制。
// 从工作台打开业务页面核对单据后再处理，不提供跳过材料的一键通过。
var multiApprovalDefs = append(approvalDefs, []approvalDef{
	{Type: "po_review", Title: "采购单复核", Who: whoFinance, From: "purchase_orders x",
		Where:     fmt.Sprintf("x.status = %d AND x.reviewed_by IS NULL", enum.POApproving),
		Initiator: "x.created_by", Amount: "x.prepay_total", Since: "COALESCE(x.submitted_at, x.updated_at)", IDKind: ids.PurchaseOrder, Ref: "x.po_no", Subject: "x.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=review", WaitingTarget: "/admin/procurement?tab=orders&status=approving", AlsoMine: poDraftedSQL},
	{Type: "po_approve", Title: "采购单审批", Who: whoSuper, From: "purchase_orders x",
		Where:     fmt.Sprintf("x.status = %d AND x.reviewed_by IS NOT NULL AND x.needs_super", enum.POApproving),
		Initiator: "x.created_by", Amount: "x.prepay_total", Since: "COALESCE(x.reviewed_at, x.submitted_at, x.updated_at)", IDKind: ids.PurchaseOrder, Ref: "x.po_no", Subject: "x.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=approve", WaitingTarget: "/admin/procurement?tab=orders&status=approving", AlsoMine: "x.reviewed_by = $1 OR " + poDraftedSQL},
	{Type: "po_payments_review", Title: "采购付款登记复核", Who: whoFinance, From: "po_payments x JOIN purchase_orders p ON p.id = x.po_id",
		Where:     fmt.Sprintf("x.status = %d", enum.POPayPendingReview),
		Initiator: "x.registered_by", Amount: "x.amount", Since: "COALESCE(x.registered_at, x.created_at)", IDKind: ids.POPayment, Ref: "p.po_no", Subject: "p.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=payment", WaitingTarget: "/admin/procurement?tab=payments&status=pending_review"},
	{Type: "po_top_ups", Title: "追加预付审批", Who: whoFinance, From: "po_payments x JOIN purchase_orders p ON p.id = x.po_id",
		Where:     fmt.Sprintf("x.requested_by IS NOT NULL AND x.approved_at IS NULL AND x.status = %d", enum.POPayPlanned),
		Initiator: "x.requested_by", Amount: "x.amount", Since: "x.created_at", IDKind: ids.POPayment, Ref: "p.po_no", Subject: "p.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=topup", WaitingTarget: "/admin/procurement?tab=payments&status=planned",
		// 追加后预付总额超过审批线、或采购单命中关联：handleTopUpApprove 只许超管处理；命中关联还要写意见，不给快捷按钮
		SuperOnly: "(p.prepay_total + x.amount > {po_review_threshold} OR p.related_hit IS NOT NULL)",
		Warn: `CASE WHEN p.related_hit IS NOT NULL THEN '供应商与发起人有关联，须在原页面写明意见审批' ` +
			`WHEN p.prepay_total + x.amount > {po_review_threshold} THEN '追加后预付总额超过审批线，须超管审批' END`,
		Detail: "x.note"},
	{Type: "po_sale_prices", Title: "自营售价复核", Who: whoFinance,
		From:      "po_sale_price_requests x JOIN purchase_order_items i ON i.id = x.po_item_id JOIN purchase_orders p ON p.id = i.po_id",
		Where:     fmt.Sprintf("x.status = %d", enum.ApprovalPending),
		Initiator: "x.requested_by", Amount: "0", Since: "x.requested_at", IDKind: ids.POSalePrice, Ref: "p.po_no || ' · ' || x.reason", Subject: "p.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=sale", WaitingTarget: "/admin/procurement?tab=sale-prices&status=pending", SuperOnly: "x.floor_override"},
	{Type: "po_deductions_approve", Title: "质量扣款审批", Who: whoSuper, From: "po_deductions x JOIN purchase_orders p ON p.id = x.po_id",
		Where:     fmt.Sprintf("x.status = %d", enum.PODedPendingSuper),
		Initiator: "x.created_by", Amount: "x.amount", Since: "COALESCE(x.reviewed_at, x.created_at)", IDKind: ids.PODeduction, Ref: "p.po_no", Subject: "p.supplier_id",
		Target: "/admin/procurement?tab=approvals&sub=ded_approve", WaitingTarget: "/admin/procurement?tab=deductions&sub=approve", RowLink: true, AlsoMine: "x.reviewed_by = $1"},
	{Type: "supplier_apps_review", Title: "供应商入驻复核", Who: whoFinance, From: "supplier_applications x",
		Where:     fmt.Sprintf("x.status = %d", enum.SupplierAppPendingReview),
		Initiator: "x.initial_by", Amount: "0", Since: "COALESCE(x.initial_at, x.submitted_at)", IDKind: ids.SupplierApp, Ref: "''", Subject: "x.user_id",
		Target: "/admin/suppliers?tab=review", WaitingTarget: "/admin/suppliers?tab=all", RowLink: true},
}...)

func approvalsFor(me int64) []approvalDef {
	if me == 0 { // fourEyesMe 在单管理员模式下返回 0
		return approvalDefs
	}
	return multiApprovalDefs
}

// fourEyesMe 返回四眼排除用的员工 ID：单管理员模式开着时返回 0——自己发起 / 经办的单也算「待我处理」，
// 「我发起、等别人」为空（0 不匹配任何员工，IS DISTINCT FROM 0 不排除任何行）。
func (h *handlers) fourEyesMe(ctx context.Context, me int64) int64 {
	if h.d != nil && h.d.DB != nil && approval.SingleAdmin(ctx, h.d.DB) {
		return 0
	}
	return me
}

// approvalTodos 把四眼待办加进待办列表：只计我能处理的（排除我发起 / 经办的）。
func (h *handlers) approvalTodos(ctx context.Context, view roleView, me int64, add func(AdminTodo)) error {
	for _, a := range approvalsFor(me) {
		if !a.Who.visible(view) {
			continue
		}
		var n, amt int64
		var oldest *time.Time
		if err := h.d.DB.QueryRow(ctx, `SELECT count(*), COALESCE(sum(`+a.Amount+`), 0)::bigint, min(`+a.Since+`)`+
			a.cond(h.forMe(ctx, a, view)), me).Scan(&n, &amt, &oldest); err != nil {
			return fmt.Errorf("todo %s: %w", a.Type, err)
		}
		t := AdminTodo{Type: a.Type, Count: n, OldestAt: oldest, Target: a.Target}
		if a.Amount != "0" {
			t.AmountMicros = &amt
		}
		add(t)
	}
	return nil
}

// WaitingTodo 是「我发起、等别人」：我发起或经办、在等第二个人处理的单子（灰色只读）。
type WaitingTodo struct {
	Type         string     `json:"type"`
	Title        string     `json:"title"`
	Count        int64      `json:"count"`
	AmountMicros *int64     `json:"amount_micros,omitempty"`
	OldestAt     *time.Time `json:"oldest_at,omitempty"`
	Target       string     `json:"target"`
}

func (h *handlers) waitingTodos(ctx context.Context, me int64) ([]WaitingTodo, error) {
	me = h.fourEyesMe(ctx, me)
	out := []WaitingTodo{}
	for _, a := range approvalsFor(me) {
		var n, amt int64
		var oldest *time.Time
		if err := h.d.DB.QueryRow(ctx, `SELECT count(*), COALESCE(sum(`+a.Amount+`), 0)::bigint, min(`+a.Since+`)`+
			a.cond(` AND `+a.mine()), me).Scan(&n, &amt, &oldest); err != nil {
			return nil, fmt.Errorf("waiting %s: %w", a.Type, err)
		}
		if n == 0 {
			continue
		}
		w := WaitingTodo{Type: a.Type, Title: a.Title, Count: n, OldestAt: oldest, Target: a.Target}
		if a.WaitingTarget != "" {
			w.Target = a.WaitingTarget
		}
		if a.Amount != "0" {
			w.AmountMicros = &amt
		}
		out = append(out, w)
	}
	// 结算申请大额复核在单管理员模式下首审即复核，不再有「我做了首审、等第二人复核」
	return out, nil
}

// ApprovalRow 是「我的审批」的一行。
type ApprovalRow struct {
	Type         string     `json:"type"`
	Title        string     `json:"title"`
	ID           string     `json:"id"`
	Ref          string     `json:"ref"`
	Subject      *string    `json:"subject,omitempty"` // 相关账号名称
	AmountMicros *int64     `json:"amount_micros,omitempty"`
	Initiator    *string    `json:"initiator,omitempty"` // 发起人（员工展示名）；系统生成的为空
	Since        time.Time  `json:"since"`
	Target       string     `json:"target"`
	Quick        string     `json:"quick,omitempty"`
	Detail       string     `json:"detail,omitempty"` // 补充说明：调账方向、设置旧值→新值、对公经办登记的到账金额与说明
	Warn         string     `json:"warn,omitempty"`   // 需要留意的提示（标红）
	DueAt        *time.Time `json:"due_at,omitempty"`
	Overdue      bool       `json:"overdue"`
}

const staffNameSQL = `(SELECT COALESCE(NULLIF(btrim(s.display_name), ''), s.username) FROM staff s WHERE s.id = %s)`

// approvalRows 列出我能处理的四眼单子（每类最多 limit 条，等待最久的在前）。
func (h *handlers) approvalRows(ctx context.Context, view roleView, me int64, limit int, now time.Time) ([]ApprovalRow, error) {
	me = h.fourEyesMe(ctx, me)
	out := []ApprovalRow{}
	for _, a := range approvalsFor(me) {
		if !a.Who.visible(view) {
			continue
		}
		subj := "NULL::text"
		if a.Subject != "NULL::bigint" {
			subj = adminNameSQL(a.Subject)
		}
		rowAmt := a.Amount
		if a.RowAmount != "" {
			rowAmt = a.RowAmount
		}
		detail, warn, quickIf := "NULL::text", "NULL::text", "true"
		if a.Detail != "" {
			detail = h.fillSettings(ctx, a.Detail)
		}
		if a.Warn != "" {
			warn = h.fillSettings(ctx, a.Warn)
		}
		if a.QuickIf != "" {
			quickIf = `COALESCE(` + h.fillSettings(ctx, a.QuickIf) + `, false)`
		}
		rows, err := h.d.DB.Query(ctx, `SELECT x.id, COALESCE(`+a.Ref+`, ''), `+subj+`, (`+rowAmt+`)::bigint, `+
			fmt.Sprintf(staffNameSQL, a.Initiator)+`, `+a.Since+`, COALESCE(`+detail+`, ''), COALESCE(`+warn+`, ''), `+quickIf+
			a.cond(h.forMe(ctx, a, view))+
			` ORDER BY 6 ASC NULLS LAST, x.id LIMIT $2`, me, limit)
		if err != nil {
			return nil, fmt.Errorf("approvals %s: %w", a.Type, err)
		}
		for rows.Next() {
			var id, amt int64
			var r ApprovalRow
			var since *time.Time
			var quickOK bool
			if err := rows.Scan(&id, &r.Ref, &r.Subject, &amt, &r.Initiator, &since, &r.Detail, &r.Warn, &quickOK); err != nil {
				rows.Close()
				return nil, err
			}
			r.Type, r.Title, r.Target = a.Type, a.Title, a.Target
			if quickOK {
				r.Quick = a.Quick
			}
			r.ID = ids.Format(a.IDKind, id)
			if a.IDKind == ids.RechargeOrder {
				r.ID = r.Ref // 对公入账接口按订单号
			}
			if a.IDKind == ids.PurchaseOrder {
				r.Target = "/admin/procurement/orders/" + r.ID + "?from=" + strings.TrimPrefix(a.Type, "po_")
			} else if a.RowLink {
				r.Target = withID(a.Target, r.ID)
			}
			if a.Amount != "0" {
				r.AmountMicros = &amt
			}
			if since != nil {
				r.Since = *since
			}
			out = append(out, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// 结算申请大额第二人复核不再进「我的审批」（单管理员模式下首审即复核；多人模式在结算申请页「待复核」处理）
	for i := range out {
		if l, ok := todoLimits[out[i].Type]; ok && !out[i].Since.IsZero() {
			due := l.due(out[i].Since)
			out[i].DueAt, out[i].Overdue = &due, !due.After(now)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out, nil
}

// SettingText 由 admin 包注册：设置键的中文名，以及值按单位格式化后的文字（金额按元、比例按 %、开关显示开启 / 关闭）。
// report 不依赖 admin（admin 引用 report），所以用注册的方式。
var SettingText struct {
	Label func(key string) string
	Value func(key, desc string, v json.RawMessage) string
}

// withID 给落点加上 id=<对外编号>（管理端列表页按 ?id= 直接打开那一条的详情抽屉）。
func withID(target, id string) string {
	if id == "" {
		return target
	}
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	return target + sep + "id=" + url.QueryEscape(id)
}

// adminNameSQL：相关账号的展示名（与管理端新页面同口径，见 market.AdminAccountNameSQL），为空时用账号 ID。
func adminNameSQL(col string) string {
	return `COALESCE(` + strings.TrimSpace(market.AdminAccountNameSQL(col)) + `, 'usr_' || ` + col + `::text)`
}

// staffTodoView 取当前员工与（超管可选的）视角：?role=ops|finance 让超管按某个角色看工作台。
func staffTodoView(r *http.Request) (roleView, int64, error) {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return roleView{}, 0, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	view := viewOf(ss.Role)
	if ss.Role == enum.RoleSuper {
		switch r.URL.Query().Get("role") {
		case "ops":
			view = viewOf(enum.RoleOperator)
		case "finance":
			view = viewOf(enum.RoleFinance)
		}
	}
	return view, ss.SubjectID, nil
}

// GET /api/admin/todos/approvals：「我的审批」，按四眼规则只列我能处理的；每类最多 50 条。
func (h *handlers) adminApprovals(w http.ResponseWriter, r *http.Request) error {
	view, me, err := staffTodoView(r)
	if err != nil {
		return err
	}
	items, err := h.approvalRows(r.Context(), view, me, 50, h.now())
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

// GET /api/admin/workbench/summary：工作台头部与右栏——今天系统自动处理多少件、本周各类自动处理与转人工（「本周自动化」）。
func (h *handlers) workbenchSummary(w http.ResponseWriter, r *http.Request) error {
	if auth.StaffSession(r.Context()) == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	ctx := r.Context()
	now := h.now()
	dayStart := bjDay(now)
	weekStart := dayStart.AddDate(0, 0, -6)
	var today int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM auto_actions WHERE created_at >= $1 AND outcome = 1`, dayStart).Scan(&today); err != nil {
		return err
	}
	type ruleStat struct {
		Rule    string `json:"rule"`
		Label   string `json:"label"`
		Auto    int64  `json:"auto"`     // 系统已办
		ToHuman int64  `json:"to_human"` // 反复出现或熔断转人工
	}
	rows, err := h.d.DB.Query(ctx, `SELECT rule, count(*) FILTER (WHERE outcome = 1), count(*) FILTER (WHERE outcome <> 1)
		FROM auto_actions WHERE created_at >= $1 GROUP BY rule ORDER BY count(*) DESC, 1 LIMIT 12`, weekStart)
	if err != nil {
		return err
	}
	week := []ruleStat{}
	for rows.Next() {
		var s ruleStat
		if err := rows.Scan(&s.Rule, &s.Auto, &s.ToHuman); err != nil {
			rows.Close()
			return err
		}
		s.Label = automation.Label(s.Rule)
		week = append(week, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"auto_today": today, "auto_week": week,
		"week_from": weekStart.Format(time.DateOnly)})
	return nil
}
