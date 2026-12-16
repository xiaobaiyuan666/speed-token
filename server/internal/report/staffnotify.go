package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk"
	"speedtoken/server/internal/risk/riskcore"
)

// 员工通知中心：铃铛 + 列表。五类：
//   new_todo  有新待办（某类待办比上次多了）
//   overdue   待办已超期（最早一单到期，同一单只通知一次）
//   mismatch  每日核对不平 / 对账差异（会计、采购不变式、引擎对账）
//   reviewed  你发起的单被复核（通过或驳回）
//   alert     风控告警（告警类 L1 只通知运营、不进待办，每条推一次；含自动处置熔断）
//   upstream  上游平台（平台自营与托管账号收到的上游余额、成本、亏损站内信，同时发给超管，见 staffnotify_upstream.go）
// 由任务 report.staff_notify 每分钟按「待我处理」生成（与工作台同一个 adminTodos，排除自己发起的）。
// 管理端减负（2026-11-25）：
//   - 单管理员模式下「有新待办」不写进铃铛（顶栏「待办」、侧栏角标、工作台已实时显示），配了群机器人照常推送；
//     某类待办清零时，该类未读的「有新待办」「已超期」自动标为已读（不分模式；通知记录不删）。
//   - 「被复核」只在复核人不是发起人时通知（单管理员一步生效的不再自己通知自己）。
//   - 风控告警同一规则同一小时合并为一条。
// 群机器人 staff_notify_webhook（企业微信 / 钉钉 / 飞书）：经 outbox 真实发送，见 staffwebhook.go。

// todoTitles 是通知里的待办名称（与前端 TODO_LABEL 同义；没列的用类型名）。
var todoTitles = map[string]string{
	"listing_reviews": "上架审核", "kyc_reviews": "实名审核", "disputes": "争议待处理", "risk_events": "风控事件待处理",
	"trust_appeals": "申诉待处理", "supplier_apps_initial": "供应商申请待初审",
	"po_supplier_invoices": "供应商发票待核对", "offline_recharge_entry": "对公转账待入账",
	"offline_recharge_review": "对公转账待复核", "recharge_abnormal": "充值异常待处理", "refund_reviews": "退款需人工处理", "recharge_handoffs": "充值单转人工",
	"settlement_reviews": "结算申请待审核", "settlement_payouts": "结算申请待付款", "income_transfer_reviews": "转入余额待审核",
	"adjustment_reviews": "调账待复核", "statements_disputed": "对账单有异议", "reconcile_mismatches": "引擎对账差异",
	"account_suspects": "疑似关联待确认", "auto_reviews": "自动处理复核申请",
	"po_system_drafts":       "系统起草的采购单待核对",
	"po_payments_due":        "采购付款待登记",
	"po_review":              "采购单待财务复核",
	"po_approve":             "采购单待超管审批",
	"po_payments_review":     "采购付款登记待复核",
	"po_top_ups":             "追加预付待审批",
	"po_sale_prices":         "自营售价待复核",
	"po_deductions_approve":  "采购扣款待超管审批",
	"supplier_apps_review":   "供应商申请待复核",
	"po_deductions_review":   "采购扣款待确认",
	"po_deductions_appealed": "扣款申辩待裁定", "po_statements_disputed": "采购对账单有异议", "po_statements_to_invoice": "采购对账单逾期未开票",
	"po_statements_to_pay": "付款批次生成失败", "po_overdue_recovery": "采购追偿已逾期", "po_low_balance": "采购单预付余额低",
	"po_terminate_suggested": "采购单建议终止", "payout_accounts_pending": "收款账户待验证",
	"recharge_duplicates": "重复支付待退回", "statements_to_lock": "对账单已确认待锁定", "invariant_mismatches": "每日核对不平",
	"po_invariant_mismatches": "采购单台账核对不平", "recharge_double_returns": "疑似重复退回", "related_party_leads": "关联交易线索待处理",
	// （合并时接入员工通知）
	"paused_reviews": "暂停待复核", "disputes_escalated": "争议裁决超期",
	// （合并时接入员工通知）
	"settlement_failed": "结算付款失败须人工处理",
	// 财务组
	"statements_late_disputed": "视为确认的对账单有异议", "bank_rows_matched": "银行文件已配上待提交", "bank_rows_unmatched": "银行文件有配不上的行",
	"bank_late_arrivals": "对公订单关单后到账",
	// 卖家组
	"catalog_gaps": "待收录模型", "contact_requests": "用户留言待回复",
	"cases_to_conclude": "认定程序待出结论",
	// 平台自己货源的降幅异常与改价待确认
	"upstream_pending": "上游待确认",
	"selfop_paused":    "自营挂牌暂停",
}

func todoTitle(t string) string {
	if s, ok := todoTitles[t]; ok {
		return s
	}
	return t
}

// mismatchTypes 进「核对不平」一类（不是普通的新待办）。
var mismatchTypes = map[string]bool{"invariant_mismatches": true, "po_invariant_mismatches": true, "reconcile_mismatches": true}

type staffNotifier struct{ h *handlers }

// staffMember 是在职员工与角色。
type staffMember struct {
	id   int64
	role int16
}

type staffNote struct {
	staff        int64
	kind, title  string
	body, target string
	dedupe       string
	// pushOnly：只推群机器人、不写铃铛（单管理员模式下的「有新待办」）
	pushOnly bool
	// refresh：同一去重键已有记录时更新标题、说明与跳转并重新置为未读（合并后的风控告警件数变多时）
	refresh bool
}

// Run 是 report.staff_notify。
func (n *staffNotifier) Run(ctx context.Context) error {
	q := n.h.d.DB
	now := n.h.now()
	rows, err := q.Query(ctx, `SELECT id, role FROM staff WHERE status = 1`)
	if err != nil {
		return err
	}
	var staff []staffMember
	for rows.Next() {
		var s staffMember
		if err := rows.Scan(&s.id, &s.role); err != nil {
			rows.Close()
			return err
		}
		staff = append(staff, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	single := approval.SingleAdmin(ctx, q)
	var notes []staffNote
	for _, s := range staff {
		items, err := n.h.adminTodos(ctx, now, viewOf(s.role), s.id)
		if err != nil {
			return err
		}
		got, err := n.todoNotes(ctx, s.id, items, single)
		if err != nil {
			return err
		}
		notes = append(notes, got...)
	}
	reviewed, err := n.reviewedNotes(ctx, now)
	if err != nil {
		return err
	}
	notes = append(notes, reviewed...)
	alerts, err := n.alertNotes(ctx, staff, now)
	if err != nil {
		return err
	}
	notes = append(notes, alerts...)
	months, err := n.monthPackageNotes(ctx, staff, now)
	if err != nil {
		return err
	}
	notes = append(notes, months...)
	ups, err := n.upstreamNotes(ctx, staff, now) // 平台自己货源的上游通知同步给超管
	if err != nil {
		return err
	}
	notes = append(notes, ups...)
	sent := 0
	for _, x := range notes {
		inserted, err := n.save(ctx, x, now)
		if err != nil {
			return err
		}
		if inserted {
			sent++
			if err := n.enqueueWebhook(ctx, x); err != nil { // 群机器人经 outbox 发送
				slog.Error("report.staff_notify webhook enqueue", "err", err)
			}
		}
	}
	if sent > 0 {
		slog.Info("report.staff_notify", "sent", sent)
	}
	return nil
}

// save 写一条铃铛通知，返回是否新写入（新写入的才推群机器人）。pushOnly 的不写库，按新写入处理（同一去重键只会生成一次：
// 生成后 staff_todo_marks 已更新为新件数）。refresh 的在已有记录时更新内容，不算新写入：标题变了（件数变多）→ 重新置为未读并把时间
// 挪到本次，排到铃铛最前；只有链接或说明变了（如事件已关闭，链接里的状态跟着变）→ 只更新内容，已读状态与时间不动。
func (n *staffNotifier) save(ctx context.Context, x staffNote, now time.Time) (bool, error) {
	q := n.h.d.DB
	if x.pushOnly {
		return true, nil
	}
	if x.refresh {
		var inserted bool
		err := q.QueryRow(ctx, `INSERT INTO staff_notifications (id, staff_id, kind, title, body, target, dedupe_key, created_at)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8)
			ON CONFLICT (staff_id, dedupe_key) DO UPDATE SET title = EXCLUDED.title, body = EXCLUDED.body, target = EXCLUDED.target,
				read_at = CASE WHEN staff_notifications.title IS DISTINCT FROM EXCLUDED.title THEN NULL ELSE staff_notifications.read_at END,
				created_at = CASE WHEN staff_notifications.title IS DISTINCT FROM EXCLUDED.title THEN EXCLUDED.created_at ELSE staff_notifications.created_at END
			WHERE staff_notifications.title IS DISTINCT FROM EXCLUDED.title OR staff_notifications.body IS DISTINCT FROM EXCLUDED.body
				OR staff_notifications.target IS DISTINCT FROM EXCLUDED.target
			RETURNING xmax = 0`,
			ids.New(), x.staff, x.kind, x.title, x.body, x.target, x.dedupe, now).Scan(&inserted)
		if errors.Is(err, pgx.ErrNoRows) { // 已有且内容没变
			return false, nil
		}
		return inserted, err
	}
	tag, err := q.Exec(ctx, `INSERT INTO staff_notifications (id, staff_id, kind, title, body, target, dedupe_key, created_at)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8) ON CONFLICT (staff_id, dedupe_key) DO NOTHING`,
		ids.New(), x.staff, x.kind, x.title, x.body, x.target, x.dedupe, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// clearIdleTodoNotes：当前件数为 0（或已不在待办列表里）的各类待办，把该类未读的「有新待办」「已超期」标为已读
// （按去重键 new:类型: / overdue:类型: 认类型；核对不平、凭证导出包等其他通知不动；记录不删）。
// 每次都按当前件数扫一遍，而不是只在件数变为 0 的那一次，这样上线前就已清零的类型留下的未读通知也会一并标为已读。
func (n *staffNotifier) clearIdleTodoNotes(ctx context.Context, staff int64, active []string) error {
	if active == nil {
		active = []string{}
	}
	_, err := n.h.d.DB.Exec(ctx, `UPDATE staff_notifications SET read_at = $3 WHERE staff_id = $1 AND read_at IS NULL
		AND kind IN ('new_todo', 'overdue') AND (starts_with(dedupe_key, 'new:') OR starts_with(dedupe_key, 'overdue:'))
		AND split_part(dedupe_key, ':', 2) <> ALL($2)`,
		staff, active, n.h.now())
	return err
}

// todoNotes：比较上次的数量（staff_todo_marks），多了 → 有新待办 / 核对不平；最早一单已超期 → 超期（按到期时间去重）。
// single = 单管理员模式：「有新待办」只推群机器人、不写铃铛（核对不平、已超期照常写）。
func (n *staffNotifier) todoNotes(ctx context.Context, staff int64, items []AdminTodo, single bool) ([]staffNote, error) {
	q := n.h.d.DB
	prev := map[string]int64{}
	rows, err := q.Query(ctx, `SELECT todo_type, count FROM staff_todo_marks WHERE staff_id = $1`, staff)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t string
		var c int64
		if err := rows.Scan(&t, &c); err != nil {
			rows.Close()
			return nil, err
		}
		prev[t] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	first := len(prev) == 0 // 这个员工第一次跑：只记基线
	var out []staffNote
	seen := map[string]bool{}
	var active []string // 当前件数不为 0 的待办类型
	for _, t := range items {
		seen[t.Type] = true
		old := prev[t.Type]
		if !first && t.Count > old {
			kind, title := "new_todo", "有新待办："+todoTitle(t.Type)
			pushOnly := single
			if mismatchTypes[t.Type] {
				kind, title, pushOnly = "mismatch", todoTitle(t.Type), false
			}
			out = append(out, staffNote{staff: staff, kind: kind, title: title, target: t.Target, pushOnly: pushOnly,
				body:   fmt.Sprintf("现有 %d 件（上次 %d 件）", t.Count, old),
				dedupe: "new:" + t.Type + ":" + strconv.FormatInt(t.Count, 10) + ":" + n.h.now().UTC().Format("200601021504")})
		}
		if t.Overdue && t.DueAt != nil {
			out = append(out, staffNote{staff: staff, kind: "overdue", title: "已超期：" + todoTitle(t.Type), target: t.Target,
				body:   fmt.Sprintf("共 %d 件，最早一单已于 %s 到期", t.Count, t.DueAt.In(clock.Shanghai).Format("01-02 15:04")),
				dedupe: "overdue:" + t.Type + ":" + strconv.FormatInt(t.DueAt.Unix(), 10)})
		}
		if _, err := q.Exec(ctx, `INSERT INTO staff_todo_marks (staff_id, todo_type, count, updated_at) VALUES ($1, $2, $3, now())
			ON CONFLICT (staff_id, todo_type) DO UPDATE SET count = EXCLUDED.count, updated_at = now()`, staff, t.Type, t.Count); err != nil {
			return nil, err
		}
		if t.Count != 0 {
			active = append(active, t.Type)
		}
	}
	for t, c := range prev {
		if !seen[t] && c != 0 {
			if _, err := q.Exec(ctx, `UPDATE staff_todo_marks SET count = 0, updated_at = now() WHERE staff_id = $1 AND todo_type = $2`, staff, t); err != nil {
				return nil, err
			}
		}
	}
	if err := n.clearIdleTodoNotes(ctx, staff, active); err != nil {
		return nil, err
	}
	if first && len(items) == 0 {
		// 没有任何待办也要留一个基线，下次出现时才通知
		if _, err := q.Exec(ctx, `INSERT INTO staff_todo_marks (staff_id, todo_type, count) VALUES ($1, '_baseline', 0) ON CONFLICT DO NOTHING`, staff); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// alertNotes：告警类风控事件（action = 告警）只通知运营、不进待办，近 24 小时新出现的给运营与超管推送。
// 条件恢复后自动关闭的五类（riskcore.AutoAlertRules）与有财务待办的（riskcore.NotifyKeepRules）不推。
// 管理端减负（2026-11-25）：同一规则同一小时的告警合并为一条（去重键 alert:规则码:小时），标题带对象数，件数变多时更新这一条；
// 只有 1 条时直接打开这条事件，多条时打开风控事件按规则筛选。改版前已按单条通知过的事件不再计入（不重复提醒）。
func (n *staffNotifier) alertNotes(ctx context.Context, staff []staffMember, now time.Time) ([]staffNote, error) {
	var to []int64
	for _, s := range staff {
		if viewOf(s.role).ops {
			to = append(to, s.id)
		}
	}
	if len(to) == 0 {
		return nil, nil
	}
	skip := append(append([]string{}, riskcore.AutoAlertRules...), riskcore.NotifyKeepRules...)
	rows, err := n.h.d.DB.Query(ctx, `SELECT id, rule_code, subject_type, subject_id, status, created_at FROM risk_events
		WHERE action = $1 AND created_at >= $2 AND rule_code <> ALL($3) ORDER BY created_at, id LIMIT 500`, enum.RiskAlert, now.Add(-24*time.Hour), skip)
	if err != nil {
		return nil, err
	}
	var groups []*alertGroup
	byKey := map[string]*alertGroup{}
	var legacyKeys []string
	for rows.Next() {
		var e alertEvent
		if err := rows.Scan(&e.id, &e.rule, &e.subjectType, &e.subjectID, &e.status, &e.at); err != nil {
			rows.Close()
			return nil, err
		}
		e.ext = ids.Format(ids.RiskEvent, e.id)
		key := "alert:" + e.rule + ":" + e.at.UTC().Format("2006010215")
		g := byKey[key]
		if g == nil {
			g = &alertGroup{key: key, rule: e.rule}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.events = append(g.events, e)
		legacyKeys = append(legacyKeys, "alert:"+e.ext)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}
	// 改版前按单条事件去重（alert:<事件号>）已通知过的
	legacy := map[int64]map[string]bool{}
	lr, err := n.h.d.DB.Query(ctx, `SELECT staff_id, dedupe_key FROM staff_notifications WHERE staff_id = ANY($1) AND dedupe_key = ANY($2)`, to, legacyKeys)
	if err != nil {
		return nil, err
	}
	for lr.Next() {
		var sid int64
		var k string
		if err := lr.Scan(&sid, &k); err != nil {
			lr.Close()
			return nil, err
		}
		if legacy[sid] == nil {
			legacy[sid] = map[string]bool{}
		}
		legacy[sid][k] = true
	}
	lr.Close()
	if err := lr.Err(); err != nil {
		return nil, err
	}
	var out []staffNote
	for _, sid := range to {
		for _, g := range groups {
			evs := g.events
			if done := legacy[sid]; len(done) > 0 {
				evs = nil
				for _, e := range g.events {
					if !done["alert:"+e.ext] {
						evs = append(evs, e)
					}
				}
			}
			if len(evs) == 0 {
				continue
			}
			title, target := alertTitleTarget(g.rule, evs)
			out = append(out, staffNote{staff: sid, kind: "alert", title: title, body: alertBody(g.rule), target: target, dedupe: g.key, refresh: true})
		}
	}
	return out, nil
}

type alertEvent struct {
	id, subjectID       int64
	rule, ext           string
	subjectType, status int16
	at                  time.Time
}

type alertGroup struct {
	key, rule string
	events    []alertEvent
}

// alertSubjectUnit 是合并告警标题里对象的量词。
var alertSubjectUnit = map[int16]string{enum.SubjectUser: "个用户", enum.SubjectAsset: "个资产", enum.SubjectListing: "个挂牌", enum.SubjectKey: "个 API Key"}

// alertStatusQuery 是风控事件页 status 参数（与 enum.RiskStatus 代码一致）。
var alertStatusQuery = map[int16]string{enum.RiskPending: "pending", enum.RiskConfirmed: "confirmed", enum.RiskDismissed: "dismissed"}

// alertTitleTarget：1 条 → 「风控告警：规则名」+ 打开这条事件；多条 → 「风控告警：规则名 · N 个挂牌」+ 风控事件按规则筛选
// （human=false：告警不在「仅看需人工处理」里；status 按这些事件实际所在的状态，状态不一时用 all）。
func alertTitleTarget(rule string, evs []alertEvent) (string, string) {
	name := "风控告警：" + risk.RuleSummary(rule)
	if len(evs) == 1 {
		return name, withID("/admin/risk?tab=events", evs[0].ext)
	}
	subjects := map[[2]int64]bool{}
	sameType, status := true, evs[0].status
	for _, e := range evs {
		subjects[[2]int64{int64(e.subjectType), e.subjectID}] = true
		if e.subjectType != evs[0].subjectType {
			sameType = false
		}
		if e.status != status {
			status = 0
		}
	}
	count := fmt.Sprintf("%d 条", len(evs))
	if unit, ok := alertSubjectUnit[evs[0].subjectType]; ok && sameType && len(subjects) > 1 {
		count = fmt.Sprintf("%d %s", len(subjects), unit)
	}
	st := alertStatusQuery[status]
	if st == "" {
		st = "all"
	}
	return name + " · " + count, "/admin/risk?tab=events&rule_code=" + url.QueryEscape(rule) + "&human=false&status=" + st
}

// alertBody 是告警通知的说明。
func alertBody(rule string) string {
	if rule == automation.RuleBreakerTripped {
		return "仅提醒，无需处理；自动处置达到当日上限的告警次日自动关闭"
	}
	return "仅提醒，无需处理；情况恢复或满 7 天后自动关闭"
}

// monthPackageNotes：上月凭证导出包备好、导出后有改动系统已重备，给财务与超管各推一次（带下载入口，
// 按月份与备好时间去重），不进待办。只看近 7 天备好的。
func (n *staffNotifier) monthPackageNotes(ctx context.Context, staff []staffMember, now time.Time) ([]staffNote, error) {
	var to []int64
	for _, s := range staff {
		if viewOf(s.role).money {
			to = append(to, s.id)
		}
	}
	if len(to) == 0 {
		return nil, nil
	}
	rows, err := n.h.d.DB.Query(ctx, `SELECT to_char(month, 'YYYY-MM'), ready_at, exported_at IS NOT NULL AND stale_at IS NOT NULL FROM acct_month_exports
		WHERE ready_at >= $1 AND (exported_at IS NULL OR stale_at IS NOT NULL) ORDER BY month`, now.Add(-7*24*time.Hour))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []staffNote
	for rows.Next() {
		var month string
		var ready time.Time
		var rebuilt bool
		if err := rows.Scan(&month, &ready, &rebuilt); err != nil {
			return nil, err
		}
		title, body := month+" 凭证导出包已备好", "整月凭证已按全天生成并核对平衡，请到会计分录「本月状态」下载导出包"
		if rebuilt {
			title, body = month+" 凭证导出包已重新备好", "该月导出后有重新生成的日子，系统已按最新数据重备导出包，请重新下载整月导出包"
		}
		for _, sid := range to {
			out = append(out, staffNote{staff: sid, kind: "new_todo", title: title, body: body, target: "/admin/accounting?tab=status",
				dedupe: "acct_month:" + month + ":" + ready.UTC().Format(time.RFC3339)})
		}
	}
	return out, rows.Err()
}

// reviewedQueries：「你发起的单被复核」——近 24 小时内被第二人处理完的、由员工发起 / 经办的单子。
// 每条都要求「复核人不是发起人」（管理端减负 2026-11-25）：单管理员模式下发起即生效（复核人 = 发起人）的不算「被复核」，
// 不通知；由系统或另一位员工处理的照常通知（复核人为空 = 系统处理，也算）。采购单退回、追加预付驳回按 po_events 的操作人判断。
var reviewedQueries = []struct {
	title, target string
	sql           string
}{
	{"调账单", "/admin/adjustments", fmt.Sprintf(`SELECT applicant_id, id, status = %d, decided_at FROM adjustments
		WHERE decided_at >= $1 AND status IN (%d, %d) AND reviewer_id IS DISTINCT FROM applicant_id`, enum.ApprovalApproved, enum.ApprovalApproved, enum.ApprovalRejected)},
	{"系统设置修改", "/admin/settings?tab=rules", fmt.Sprintf(`SELECT requested_by, id, status = %d, reviewed_at FROM setting_change_requests
		WHERE reviewed_at >= $1 AND status IN (%d, %d) AND reviewed_by IS DISTINCT FROM requested_by`, enum.ApprovalApproved, enum.ApprovalApproved, enum.ApprovalRejected)},
	// 采购单：发起人为空（系统起草）时按提交草稿的员工；通过看 reviewed_at / approved_at（对应的复核人 / 审批人不是发起人），
	// 退回看 po_events 的 returned（退回时 returnDraft 会清空 reviewed_at / approved_at；退回人不是发起人）
	{"采购单", "/admin/procurement?tab=orders", fmt.Sprintf(`SELECT s.sub, s.id, true, COALESCE(s.approved_at, s.reviewed_at) FROM (
			SELECT COALESCE(p.created_by, %[1]s) AS sub, p.id, p.reviewed_at, p.reviewed_by, p.approved_at, p.approved_by FROM purchase_orders p
			WHERE p.reviewed_at >= $1 OR p.approved_at >= $1) s
		WHERE s.sub IS NOT NULL AND ((s.reviewed_at >= $1 AND s.reviewed_by IS DISTINCT FROM s.sub) OR (s.approved_at >= $1 AND s.approved_by IS DISTINCT FROM s.sub))
		UNION ALL
		SELECT COALESCE(p.created_by, %[1]s), p.id, false, e.created_at FROM po_events e JOIN purchase_orders p ON p.id = e.po_id
		WHERE e.action = 'returned' AND e.created_at >= $1 AND COALESCE(p.created_by, %[1]s) IS NOT NULL
			AND (e.actor_type <> %[2]d OR e.actor_id IS DISTINCT FROM COALESCE(p.created_by, %[1]s))`, poSubmitterSQL, enum.ActorStaff)},
	// 追加预付：通过看 approved_at（审批人不是申请人）；驳回时状态改为已取消（且采购单上有 top_up_rejected 事件，与采购单取消区分；驳回人不是申请人）
	{"追加预付", "/admin/procurement?tab=payments", fmt.Sprintf(`SELECT requested_by, id, approved_at IS NOT NULL, COALESCE(approved_at, updated_at) FROM po_payments x
		WHERE requested_by IS NOT NULL AND ((approved_at >= $1 AND approved_by IS DISTINCT FROM requested_by) OR (approved_at IS NULL AND status = %d AND updated_at >= $1
			AND EXISTS (SELECT 1 FROM po_events e WHERE e.po_id = x.po_id AND e.action = 'top_up_rejected' AND e.created_at >= $1
				AND (e.actor_type <> %d OR e.actor_id IS DISTINCT FROM x.requested_by))))`, enum.POPayCanceled, enum.ActorStaff)},
	{"采购付款登记", "/admin/procurement?tab=payments", `SELECT registered_by, id, true, reviewed_at FROM po_payments
		WHERE registered_by IS NOT NULL AND reviewed_at >= $1 AND reviewed_by IS DISTINCT FROM registered_by`},
	{"采购扣款单", "/admin/procurement?tab=deductions", fmt.Sprintf(`SELECT created_by, id, status <> %d, COALESCE(approved_at, reviewed_at) FROM po_deductions
		WHERE created_by IS NOT NULL AND ((reviewed_at >= $1 AND reviewed_by IS DISTINCT FROM created_by) OR (approved_at >= $1 AND approved_by IS DISTINCT FROM created_by))`, enum.PODedRejected)},
	{"等级调整", "/admin/seller-grades", `SELECT requested_by, id, status <> 3, COALESCE(approved_at, updated_at) FROM seller_grade_overrides
		WHERE approver_id IS NOT NULL AND approver_id <> requested_by AND COALESCE(approved_at, updated_at) >= $1 AND status IN (2, 3)`},
	{"自营售价调整", "/admin/procurement?tab=sale-prices", fmt.Sprintf(`SELECT requested_by, id, status = %d, reviewed_at FROM po_sale_price_requests
		WHERE reviewed_by IS NOT NULL AND reviewed_by <> requested_by AND reviewed_at >= $1`, enum.ApprovalApproved)},
	// 命中正文查看申请：批准后只在 content_safety_view_ttl_minutes 内能看一次，要及时告诉申请人；
	// 单号取命中记录（跳转直接打开那条记录的详情）
	{"命中正文查看申请", "/admin/content-safety", fmt.Sprintf(`SELECT applicant, hit_id, status = %d, reviewed_at FROM content_hit_view_requests
		WHERE reviewed_at >= $1 AND status IN (%d, %d) AND reviewer IS DISTINCT FROM applicant`, enum.ApprovalApproved, enum.ApprovalApproved, enum.ApprovalRejected)},
}

// reviewedLinks 是按单号跳转、通过时另写说明的「被复核」通知（没登记的用 reviewedQueries 的 target 与默认说明）。
var reviewedLinks = map[string]struct {
	link func(id int64) string
	note string
}{
	"命中正文查看申请": {func(id int64) string { return "/admin/content-safety?id=" + ids.Format(ids.ContentHit, id) },
		"查看申请已批准，请在有效期内（默认 30 分钟）打开记录查看，过期须重新申请"},
	// 采购单有单独的详情页，直接打开这一张看结论（通过或退回草稿）
	"采购单": {func(id int64) string { return "/admin/procurement/orders/" + ids.Format(ids.PurchaseOrder, id) }, ""},
}

// poSubmitterSQL：最近一次提交这张采购单草稿的员工（系统起草的单 created_by 为空时用）。
var poSubmitterSQL = fmt.Sprintf(`(SELECT e2.actor_id FROM po_events e2 WHERE e2.po_id = p.id AND e2.action = 'submitted' AND e2.actor_type = %d
	ORDER BY e2.created_at DESC, e2.id DESC LIMIT 1)`, enum.ActorStaff)

func (n *staffNotifier) reviewedNotes(ctx context.Context, now time.Time) ([]staffNote, error) {
	var out []staffNote
	since := now.Add(-24 * time.Hour)
	for _, x := range reviewedQueries {
		rows, err := n.h.d.DB.Query(ctx, x.sql, since)
		if err != nil {
			return nil, fmt.Errorf("reviewed %s: %w", x.title, err)
		}
		for rows.Next() {
			var staff, id int64
			var ok bool
			var at *time.Time
			if err := rows.Scan(&staff, &id, &ok, &at); err != nil {
				rows.Close()
				return nil, err
			}
			res := "已通过"
			if !ok {
				res = "被驳回"
				if x.title == "采购单" {
					res = "被退回草稿"
				}
			}
			stamp := ""
			if at != nil {
				stamp = strconv.FormatInt(at.Unix(), 10)
			}
			target, body := x.target, "第二人已处理，点开查看结论"
			if l, has := reviewedLinks[x.title]; has {
				target = l.link(id)
				if ok && l.note != "" {
					body = l.note
				}
			}
			out = append(out, staffNote{staff: staff, kind: "reviewed", title: "你发起的" + x.title + res, target: target,
				body: body, dedupe: "reviewed:" + x.title + ":" + strconv.FormatInt(id, 10) + ":" + stamp})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// StaffNotice 是通知中心的一条。
type StaffNotice struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	Target    *string    `json:"target"`
	ReadAt    *time.Time `json:"read_at"`
	CreatedAt time.Time  `json:"created_at"`
}

// GET /api/admin/notifications?unread=true&page=&page_size=：我的员工通知（新的在前）+ 未读数。
func (h *handlers) staffNotifications(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	cond := `staff_id = $1`
	if r.URL.Query().Get("unread") == "true" {
		cond += ` AND read_at IS NULL`
	}
	var total, unread int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE `+cond+`), count(*) FILTER (WHERE read_at IS NULL)
		FROM staff_notifications WHERE staff_id = $1`, ss.SubjectID).Scan(&total, &unread); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT id, kind, title, body, target, read_at, created_at FROM staff_notifications WHERE `+cond+`
		ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`, ss.SubjectID, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []StaffNotice{}
	for rows.Next() {
		var x StaffNotice
		var id int64
		if err := rows.Scan(&id, &x.Kind, &x.Title, &x.Body, &x.Target, &x.ReadAt, &x.CreatedAt); err != nil {
			return err
		}
		x.ID = ids.Format(ids.StaffNotice, id)
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items, "total": total, "unread": unread})
	return nil
}

// POST /api/admin/notifications/read {ids?: [...], all?: true}：标为已读（只能标自己的）。
func (h *handlers) staffNotificationsRead(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	var body struct {
		IDs []string `json:"ids"`
		All bool     `json:"all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return httpx.BadRequest("请求格式不对")
	}
	ctx := r.Context()
	now := h.now()
	var err error
	switch {
	case body.All:
		_, err = h.d.DB.Exec(ctx, `UPDATE staff_notifications SET read_at = $2 WHERE staff_id = $1 AND read_at IS NULL`, ss.SubjectID, now)
	case len(body.IDs) > 0:
		if len(body.IDs) > 200 {
			return httpx.BadRequest("一次最多 200 条")
		}
		list := make([]int64, 0, len(body.IDs))
		for _, s := range body.IDs {
			id, perr := ids.Parse(ids.StaffNotice, s)
			if perr != nil {
				return httpx.BadRequest("通知编号不对：" + s)
			}
			list = append(list, id)
		}
		_, err = h.d.DB.Exec(ctx, `UPDATE staff_notifications SET read_at = $3 WHERE staff_id = $1 AND id = ANY($2) AND read_at IS NULL`, ss.SubjectID, list, now)
	default:
		return httpx.BadRequest("请给出要标为已读的通知")
	}
	if err != nil {
		return err
	}
	var unread int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM staff_notifications WHERE staff_id = $1 AND read_at IS NULL`, ss.SubjectID).Scan(&unread); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"unread": unread})
	return nil
}
