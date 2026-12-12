// Package buyerbill 是买家月度账单与开票申请。
//
// 口径（居间模式开票口径待税务师确认，方案第 7 节第 7 条；这里只做账单、申请、导出，**开具保留人工**）：
//
//	消费合计   = 该月（北京时间自然月，按 usage_records.request_time）已计费请求的 buyer_cost
//	赠送抵扣   = 其中 paid_by_gift（赠送余额不开票）
//	退回       = 这个月的消费后来被争议退回、不结算退回到充值余额的合计（wallet_transactions type 10 / 11、子余额 1 / 2，
//	             经冲正明细 → 原明细 → 用量记录归到用量发生的月份；退回到赠送余额的不算）
//	可开票金额 = 消费合计 − 赠送抵扣 − 退回，按分四舍五入，不小于 0
//
// 流程：每月 1 日北京时间 04:00 后（等前一日对账补录跑完）任务 billing.buyer_bills 给上月有消费的买家各生成一张账单
// （开票申请草稿，invoice_status 0），站内信提示；买家在钱包「账单与开票」一键申请（抬头取「开票信息」，申请时快照），
// 财务在「买家开票」批量导出给开票平台（已申请 → 已导出），开好后回填发票号与电子发票文件（已开具），买家可下载；
// 财务可退回申请（写原因，买家改开票信息后重新申请）。开具或导出后又有退回的，任务每小时把差额记到 red_needed 并提示财务冲红 / 改开。
// 每月生成账单是内置规则（没有开关，照常生成）；「在线申请开票」由普通业务开关 buyer_invoice_enabled 控制（默认关，
// 关着时账单照常生成但买家不能在线申请，已申请的照常由财务处理），月度明细 CSV 照常可下。开具与冲红始终由财务人工处理。
//
// 不改入账热路径：只读 usage_records、wallet_transactions、settlement_entries。
package buyerbill

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// BillKind 是账单 ID 前缀（bbl_…）。
const BillKind ids.Kind = "bbl"

// 开票状态（buyer_bills.invoice_status）。
const (
	StatusDraft     int16 = 0 // 未申请（系统生成的草稿）
	StatusRequested int16 = 1 // 已申请
	StatusExported  int16 = 2 // 已导出（交给开票平台）
	StatusIssued    int16 = 3 // 已开具
	StatusReturned  int16 = 4 // 已退回（可重新申请）
	StatusVoided    int16 = 5 // 已冲红作废：已开具后这个月的消费全部退回，冲红原票、不用重开
)

// StatusCode 是开票状态英文码。
func StatusCode(s int16) string {
	switch s {
	case StatusRequested:
		return "requested"
	case StatusExported:
		return "exported"
	case StatusIssued:
		return "issued"
	case StatusReturned:
		return "returned"
	case StatusVoided:
		return "voided"
	}
	return "draft"
}

// 发票类型。
const (
	TypeNormal  int16 = 1 // 电子普通发票
	TypeSpecial int16 = 2 // 增值税专用发票
)

// 设置键。
const (
	SettingEnabled  = "buyer_invoice_enabled" // 在线申请开票是否开放（普通业务开关，默认关；前是 auto_buyer_bills）
	SettingItemName = "buyer_invoice_item_name"
	SettingNotice   = "buyer_invoice_notice"
)

// RuleMonthly 是每月自动生成账单的规则（内置，没有开关；在线申请开票另由 buyer_invoice_enabled 控制）。
var RuleMonthly = automation.Define(automation.Rule{Name: "buyer_bill.monthly", Version: 1, Desc: "每月 1 日按上月消费生成买家月度账单与开票申请草稿。", Label: "每月 1 日生成买家账单与开票申请草稿"})

// GenerateAfterHour 是每月 1 日北京时间几点后生成上月账单（等前一日对账补录 03:00 跑完）。
const GenerateAfterHour = 4

// MonthStart 返回 t 所在北京自然月 1 日 0 点（UTC）。
func MonthStart(t time.Time) time.Time {
	d := t.In(clock.Shanghai)
	return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, clock.Shanghai).UTC()
}

// MonthLabel 是 "2026-10"。
func MonthLabel(m time.Time) string { return m.In(clock.Shanghai).Format("2006-01") }

// ParseMonth 解析 "2026-10"，返回该月 1 日 0 点（北京）对应的 UTC 时刻。
func ParseMonth(s string) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01", s, clock.Shanghai)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// monthDate 是写进 buyer_bills.month 的日期（北京时间 1 日）。
func monthDate(m time.Time) time.Time {
	d := m.In(clock.Shanghai)
	return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// Totals 是一个买家一个月的账单合计（微元）。
type Totals struct {
	ReqN        int64 `json:"req_n"`
	Consumed    int64 `json:"consumed_micros"`
	Gift        int64 `json:"gift_micros"`
	Returned    int64 `json:"returned_micros"`
	Invoiceable int64 `json:"invoiceable_micros"`
}

// RoundFen 按分四舍五入（开票金额到分）。
func RoundFen(m int64) int64 {
	if m <= 0 {
		return 0
	}
	return money.DivRoundHalfUp(m, int64(money.MicrosPerFen)) * int64(money.MicrosPerFen)
}

// Compute 现算一个买家一个月的合计（只读；usage_records 按 user_id + request_time 走索引与分区裁剪）。
func Compute(ctx context.Context, q db.Querier, uid int64, month time.Time) (Totals, error) {
	from, to := month, month.In(clock.Shanghai).AddDate(0, 1, 0).UTC()
	var t Totals
	if err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(buyer_cost), 0)::bigint, COALESCE(sum(paid_by_gift), 0)::bigint FROM usage_records
		WHERE user_id = $1 AND request_time >= $2 AND request_time < $3 AND billing_state = 1`, uid, from, to).Scan(&t.ReqN, &t.Consumed, &t.Gift); err != nil {
		return t, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(wt.amount), 0)::bigint FROM wallet_transactions wt
		JOIN settlement_entries rv ON rv.id = wt.ref_id AND rv.type = 3
		JOIN settlement_entries o ON o.id = rv.reverses_entry_id
		JOIN usage_records u ON u.id = o.usage_record_id AND u.request_time >= $2 AND u.request_time < $3
		WHERE wt.user_id = $1 AND wt.ref_type = $4 AND wt.type IN ($5, $6) AND wt.ledger IN ($7, $8) AND wt.created_at >= $2`,
		uid, from, to, enum.RefSettlementEntry, enum.WTxDisputeReturn, enum.WTxVoidReturn, enum.LedgerCashRefundable, enum.LedgerCashTransferred).
		Scan(&t.Returned); err != nil {
		return t, err
	}
	t.Invoiceable = RoundFen(t.Consumed - t.Gift - t.Returned)
	return t, nil
}

// Enabled 报告在线申请开票是否开放（buyer_invoice_enabled；缺设置或读失败按关）。账单本身每月照常生成。
func Enabled(ctx context.Context, d *app.Deps) bool {
	if d.Settings == nil {
		return false
	}
	v, err := d.Settings.Bool(ctx, SettingEnabled)
	return err == nil && v
}

func nowOf(d *app.Deps) time.Time {
	if d.Clock != nil {
		return d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

// GenerateMonthly 是任务 billing.buyer_bills 的生成部分：每月 1 日北京时间 04:00 后给上月有消费的买家各生成一张账单（幂等，按 (user_id, month) 唯一）。
// 返回新生成的张数。内置规则，没有开关（在线申请开票是否开放不影响生成）。
func GenerateMonthly(ctx context.Context, d *app.Deps, now time.Time) (int, error) {
	cur := MonthStart(now)
	if now.Before(cur.Add(GenerateAfterHour * time.Hour)) {
		return 0, nil // 1 日 04:00 前不生成（等前一日对账补录）
	}
	month := MonthStart(cur.Add(-time.Hour))
	var done bool
	if err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM buyer_bill_runs WHERE month = $1)`, monthDate(month)).Scan(&done); err != nil {
		return 0, err
	}
	if done {
		return 0, nil
	}
	from, to := month, month.In(clock.Shanghai).AddDate(0, 1, 0).UTC()
	rows, err := d.DB.Query(ctx, `SELECT DISTINCT user_id FROM usage_records WHERE request_time >= $1 AND request_time < $2 AND billing_state = 1 AND buyer_cost > 0`, from, to)
	if err != nil {
		return 0, err
	}
	var users []int64
	for rows.Next() {
		var u int64
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return 0, err
		}
		users = append(users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	label := MonthLabel(month)
	for _, uid := range users {
		t, err := Compute(ctx, d.DB, uid, month)
		if err != nil {
			return n, err
		}
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			id := ids.New()
			tag, err := tx.Exec(ctx, `INSERT INTO buyer_bills (id, user_id, month, req_n, consumed, gift, returned, invoiceable, generated_at, refreshed_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, $9) ON CONFLICT (user_id, month) DO NOTHING`,
				id, uid, monthDate(month), t.ReqN, t.Consumed, t.Gift, t.Returned, t.Invoiceable, now)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			body := "上月（" + label + "）账单已生成：消费 " + money.FormatYuan(money.Micros(t.Consumed), 2) + " 元，可开票 " +
				money.FormatYuan(money.Micros(t.Invoiceable), 2) + " 元。可在钱包「账单与开票」下载明细并一键申请开票。"
			if t.Invoiceable == 0 {
				body = "上月（" + label + "）账单已生成，可在钱包「账单与开票」下载明细。上月消费都由赠送余额支付或已退回，没有可开票金额。"
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: uid, Kind: notify.KindSystemNotice, Title: label + " 月度账单已生成",
				Body: body, Target: "/wallet?tab=bills", DedupeKey: "buyer_bill:" + label}); err != nil {
				return err
			}
			_, err = automation.Done(ctx, tx, automation.Action{Rule: RuleMonthly, ObjectType: "buyer_bill", ObjectID: ids.Format(BillKind, id), UserID: uid,
				Basis: map[string]any{"month": label, "req_n": t.ReqN, "consumed_micros": t.Consumed, "gift_micros": t.Gift, "returned_micros": t.Returned,
					"invoiceable_micros": t.Invoiceable}, AuditAction: "buyer_bill.generate"}, now)
			return err
		})
		if err != nil {
			return n, err
		}
		n++
	}
	_, err = d.DB.Exec(ctx, `INSERT INTO buyer_bill_runs (month, bills, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, monthDate(month), len(users), now)
	return n, err
}

// Refresh 重算一张账单的金额：未导出的（草稿、已申请、已退回）直接更新金额（已申请的开票金额跟着变小，不会变大——
// 变大说明有补录，以申请时为准，买家可撤回重新申请）；已导出 / 已开具的金额不动，少了的记 red_needed 并提示冲红或改开。
// 返回是否新标了冲红。
func Refresh(ctx context.Context, q db.Querier, billID int64, now time.Time) (bool, error) {
	var uid int64
	var month time.Time
	var status int16
	var amount *int64
	var redAt *time.Time
	var redDone *time.Time
	if err := q.QueryRow(ctx, `SELECT user_id, month, invoice_status, invoice_amount, red_flagged_at, red_done_at FROM buyer_bills WHERE id = $1 FOR UPDATE`, billID).
		Scan(&uid, &month, &status, &amount, &redAt, &redDone); err != nil {
		return false, err
	}
	m := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, clock.Shanghai).UTC()
	t, err := Compute(ctx, q, uid, m)
	if err != nil {
		return false, err
	}
	if _, err := q.Exec(ctx, `UPDATE buyer_bills SET req_n = $2, consumed = $3, gift = $4, returned = $5, invoiceable = $6, refreshed_at = $7,
		invoice_amount = CASE WHEN invoice_status = 1 AND invoice_amount > $6 THEN $6 ELSE invoice_amount END, updated_at = $7 WHERE id = $1`,
		billID, t.ReqN, t.Consumed, t.Gift, t.Returned, t.Invoiceable, now); err != nil {
		return false, err
	}
	if (status != StatusExported && status != StatusIssued) || amount == nil {
		return false, nil
	}
	need := *amount - t.Invoiceable
	if need <= 0 {
		return false, nil
	}
	note := "开具后又有 " + money.FormatYuan(money.Micros(need), 2) + " 元消费被退回，需冲红后按 " + money.FormatYuan(money.Micros(t.Invoiceable), 2) + " 元重开"
	if status == StatusExported {
		note = "导出后又有 " + money.FormatYuan(money.Micros(need), 2) + " 元消费被退回，开具时请按 " + money.FormatYuan(money.Micros(t.Invoiceable), 2) + " 元开"
	}
	fresh := redAt == nil || redDone != nil
	if _, err := q.Exec(ctx, `UPDATE buyer_bills SET red_needed = $2, red_note = $3, red_flagged_at = CASE WHEN red_flagged_at IS NULL OR red_done_at IS NOT NULL THEN $4 ELSE red_flagged_at END,
		red_done_at = NULL, red_done_by = NULL, updated_at = $4 WHERE id = $1`, billID, need, note, now); err != nil {
		return false, err
	}
	if fresh && status == StatusIssued {
		label := MonthLabel(m)
		if _, err := notify.Send(ctx, q, notify.Message{UserID: uid, Kind: notify.KindSystemNotice, Title: label + " 账单发票需要冲红",
			Body:   label + " 已开具的发票对应的消费有 " + money.FormatYuan(money.Micros(need), 2) + " 元已退回到你的充值余额，财务会冲红原发票并按新金额重开，完成后在钱包「账单与开票」下载新发票。",
			Target: "/wallet?tab=bills", DedupeKey: "buyer_bill_red:" + ids.Format(BillKind, billID) + ":" + now.Format("20060102")}); err != nil {
			return false, err
		}
	}
	return fresh, nil
}

// RefreshOpen 是任务 billing.buyer_bills 的复核部分：近 13 个月里已申请、已导出、已开具的账单逐张重算（退回后提示冲红）。返回新标冲红的张数。
func RefreshOpen(ctx context.Context, d *app.Deps, now time.Time) (int, error) {
	rows, err := d.DB.Query(ctx, `SELECT id FROM buyer_bills WHERE invoice_status IN ($1, $2, $3) AND month >= $4 ORDER BY id`,
		StatusRequested, StatusExported, StatusIssued, monthDate(MonthStart(now).In(clock.Shanghai).AddDate(0, -13, 0)))
	if err != nil {
		return 0, err
	}
	var list []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		var flagged bool
		if err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var err error
			flagged, err = Refresh(ctx, tx, id, now)
			return err
		}); err != nil {
			return n, err
		}
		if flagged {
			n++
		}
	}
	return n, nil
}

// titleSnapshot 是申请时的开票信息快照（invoice_title）。
type titleSnapshot struct {
	Title       string `json:"title"`
	TaxNo       string `json:"tax_no"`
	Address     string `json:"address"`
	Phone       string `json:"phone"`
	BankName    string `json:"bank_name"`
	BankAccount string `json:"bank_account"`
	Email       string `json:"email"`
}

func parseTitle(b []byte) *titleSnapshot {
	if len(b) == 0 {
		return nil
	}
	var t titleSnapshot
	if json.Unmarshal(b, &t) != nil {
		return nil
	}
	return &t
}

// loadProfile 读买家的开票信息（account 模块维护的 invoice_profiles）；没填过返回 nil。
func loadProfile(ctx context.Context, q db.Querier, uid int64) (*titleSnapshot, error) {
	var p titleSnapshot
	var tax, addr, phone, bank, acct, email *string
	err := q.QueryRow(ctx, `SELECT title, tax_no, address, phone, bank_name, bank_account, email FROM invoice_profiles WHERE user_id = $1`, uid).
		Scan(&p.Title, &tax, &addr, &phone, &bank, &acct, &email)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for dst, src := range map[*string]*string{&p.TaxNo: tax, &p.Address: addr, &p.Phone: phone, &p.BankName: bank, &p.BankAccount: acct, &p.Email: email} {
		if src != nil {
			*dst = *src
		}
	}
	return &p, nil
}

// missingFor 返回按发票类型还缺的开票信息：专票要税号、地址、电话、开户行、账号；普票只要抬头（税号按开票信息里填的带上）。
func missingFor(p *titleSnapshot, typ int16) []string {
	if p == nil {
		return []string{"title"}
	}
	out := []string{}
	if typ == TypeSpecial {
		for k, v := range map[string]string{"tax_no": p.TaxNo, "address": p.Address, "phone": p.Phone, "bank_name": p.BankName, "bank_account": p.BankAccount} {
			if v == "" {
				out = append(out, k)
			}
		}
	}
	return sortStrings(out)
}

func sortStrings(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

// UnassignedLabel 是未分组（usage_records.project_id 为空）的显示名。
const UnassignedLabel = "未分组"

// ProjectRow 是账单按项目拆分的一行：按 usage_records.project_id（请求当时 Key 所属的项目）分组，
// 与消费合计同一口径（已计费请求的 buyer_cost）。退回、可开票金额只按账号算，不拆到项目（钱包流水不分项目）。
type ProjectRow struct {
	ProjectID   *string `json:"project_id"` // prj_…；未分组为 null
	ProjectName string  `json:"project_name"`
	Archived    bool    `json:"archived"`
	ReqN        int64   `json:"req_n"`
	Consumed    int64   `json:"consumed_micros"`
	Gift        int64   `json:"gift_micros"`
}

// ProjectFilter 是账单明细的项目筛选：ID 非空 = 只看该项目；Unassigned = 只看未分组；都为空 = 不筛选。
type ProjectFilter struct {
	ID         *int64
	Unassigned bool
	Name       string // 写进明细抬头
}

func (f ProjectFilter) active() bool { return f.ID != nil || f.Unassigned }

// cond 返回追加到 usage_records（别名 u）条件上的 SQL 与参数（参数号从 next 开始）。
func (f ProjectFilter) cond(next int) (string, []any) {
	switch {
	case f.ID != nil:
		return fmt.Sprintf(" AND u.project_id = $%d", next), []any{*f.ID}
	case f.Unassigned:
		return " AND u.project_id IS NULL", nil
	}
	return "", nil
}

// ComputeByProject 现算一个买家一个月按项目拆分的消费（只读；按消费从高到低，未分组也作为一行）。
func ComputeByProject(ctx context.Context, q db.Querier, uid int64, month time.Time) ([]ProjectRow, error) {
	from, to := month, month.In(clock.Shanghai).AddDate(0, 1, 0).UTC()
	rows, err := q.Query(ctx, `SELECT u.project_id, p.name, p.archived_at IS NOT NULL, count(*), COALESCE(sum(u.buyer_cost), 0)::bigint, COALESCE(sum(u.paid_by_gift), 0)::bigint
		FROM usage_records u LEFT JOIN projects p ON p.id = u.project_id AND p.user_id = u.user_id
		WHERE u.user_id = $1 AND u.request_time >= $2 AND u.request_time < $3 AND u.billing_state = 1
		GROUP BY u.project_id, p.name, p.archived_at ORDER BY 5 DESC, 4 DESC, 2 NULLS LAST`, uid, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectRow{}
	for rows.Next() {
		var x ProjectRow
		var pid *int64
		var name *string
		var archived *bool
		if err := rows.Scan(&pid, &name, &archived, &x.ReqN, &x.Consumed, &x.Gift); err != nil {
			return nil, err
		}
		switch {
		case pid == nil:
			x.ProjectName = UnassignedLabel
		case name == nil:
			s := ids.Format(ids.Project, *pid)
			x.ProjectID, x.ProjectName = &s, "（项目已不存在）"
		default:
			s := ids.Format(ids.Project, *pid)
			x.ProjectID, x.ProjectName = &s, *name
		}
		if archived != nil {
			x.Archived = *archived
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
