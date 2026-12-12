package procurement

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/money"
)

// 后付采购对账单与发票（方案 5.3、10.1、10.2、14.1；照词元所「账单 → 对账 → 专票 → 付款」）：
//
//	范围：后付月结（C），以及允许超额（overage_allowed）的预付单。北京时间自然月，每月 po_statement_day（3 日）生成上一月，
//	      按预付台账的入账时间（po_ledger.created_at）归月——月末在途、对账补录在下月入账的算下月，账与台账逐条对得上。
//	起算：后付从上线起；预付单从打开「允许超额」的时刻起（stmt_since，当时已有的应付记第一张的期初 opening），之后关掉超额也一直按对账单走；
//	      范围内的单子不能再直接建应付结清批次；存量单子由迁移把起算点设为迁移时刻，不补第一步期间的历史月份。
//	金额：cost = 本月记应付的采购成本（台账 payable + overshoot）；deductions = 本月生效冲抵应付的质量扣款（deduct_payable）；
//	      offsets = 本月预付到账抵扣的应付（offset）；other = 其他应付增加（refund_excess）；carry_in = 上期净额为负结转；
//	      net_payable = max(0, opening + cost − deductions − offsets + other + carry_in)，为负的部分 carry_out 结转下期。没有任何变动的月份不出单。
//	流程：待确认 → 供应商在卖家中心确认或提异议（限 po_statement_confirm_days 天，逾期视为确认，照词元所「平台 15 号前对账」的做法收口）
//	      → 有异议：财务处理（重出 = 作废原单按台账重算重出；维持 = 写依据回到待确认），第二次起由超管处理
//	      → 已确认：财务登记专票（号码、价税合计 = 应付净额、税率、开票日期、附件对象键；不接发票验真接口）→ 生成应付结清批次 → 付款登记后「已付款」。
//	      净额为 0 的对账单确认后直接「已付款」，不需要发票。

// Statement 是 po_statements 的一行。
type Statement struct {
	ID                  int64
	No                  string
	POID                int64
	SupplierID          int64
	PeriodStart         time.Time
	PeriodEnd           time.Time
	Records             int64
	Opening             int64
	Cost                int64
	Deductions          int64
	Offsets             int64
	Other               int64
	CarryIn             int64
	NetPayable          int64
	CarryOut            int64
	Status              int16
	ConfirmDeadline     time.Time
	ConfirmedAt         *time.Time
	AutoConfirmed       bool
	DisputeReason       *string
	DisputeCount        int
	ResolveNote         *string
	InvoiceNo           *string
	InvoiceAmount       *int64
	InvoiceTaxRatePPM   *int64
	InvoiceDate         *time.Time
	InvoiceFileKey      *string
	InvoiceRegisteredBy *int64
	InvoiceRegisteredAt *time.Time
	PaymentID           *int64
	PaidAt              *time.Time
	ReplacedBy          *int64
	CreatedAt           time.Time
	UpdatedAt           time.Time
	// 应付净额四舍五入到分的差额、期末对账单与它覆盖的时刻
	Rounding  int64
	IsFinal   bool
	CoverFrom *time.Time
	CoverTo   *time.Time
	// 净额为负、确认时转成追偿应收的金额与扣款单；作废重出时原单已收回的追偿抵入本单的金额
	ToRecovery          int64
	RecoveryCredit      int64
	RecoveryDeductionID *int64
	// 登记时的发票代码、税额与查验结论
	InvoiceCode         *string
	InvoiceTax          *int64
	InvoiceVerifyStatus *int16
	InvoiceVerifyNote   *string
	InvoiceManualReason *string
}

const stmtCols = `id, statement_no, po_id, supplier_id, period_start, period_end, records, opening, cost, deductions, offsets, other, carry_in, net_payable, carry_out,
	status, confirm_deadline, confirmed_at, auto_confirmed, dispute_reason, dispute_count, resolve_note, invoice_no, invoice_amount, invoice_tax_rate_ppm,
	invoice_date, invoice_file_key, invoice_registered_by, invoice_registered_at, payment_id, paid_at, replaced_by, created_at, updated_at,
	rounding, is_final, cover_from, cover_to, to_recovery, recovery_credit, recovery_deduction_id,
	invoice_code, invoice_tax, invoice_verify_status, invoice_verify_note, invoice_manual_reason`

func scanStatement(row scanner) (*Statement, error) {
	var x Statement
	var tax *int32
	err := row.Scan(&x.ID, &x.No, &x.POID, &x.SupplierID, &x.PeriodStart, &x.PeriodEnd, &x.Records, &x.Opening, &x.Cost, &x.Deductions, &x.Offsets, &x.Other,
		&x.CarryIn, &x.NetPayable, &x.CarryOut, &x.Status, &x.ConfirmDeadline, &x.ConfirmedAt, &x.AutoConfirmed, &x.DisputeReason, &x.DisputeCount,
		&x.ResolveNote, &x.InvoiceNo, &x.InvoiceAmount, &tax, &x.InvoiceDate, &x.InvoiceFileKey, &x.InvoiceRegisteredBy, &x.InvoiceRegisteredAt,
		&x.PaymentID, &x.PaidAt, &x.ReplacedBy, &x.CreatedAt, &x.UpdatedAt, &x.Rounding, &x.IsFinal, &x.CoverFrom, &x.CoverTo,
		&x.ToRecovery, &x.RecoveryCredit, &x.RecoveryDeductionID,
		&x.InvoiceCode, &x.InvoiceTax, &x.InvoiceVerifyStatus, &x.InvoiceVerifyNote, &x.InvoiceManualReason)
	if err != nil {
		return nil, err
	}
	if tax != nil {
		v := int64(*tax)
		x.InvoiceTaxRatePPM = &v
	}
	return &x, nil
}

// GetStatement 读采购对账单。
func GetStatement(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*Statement, error) {
	sql := `SELECT ` + stmtCols + ` FROM po_statements WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	x, err := scanStatement(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("采购对账单不存在")
	}
	return x, err
}

// StatementDTO 是采购对账单。
type StatementDTO struct {
	ID                string                 `json:"id"`
	StatementNo       string                 `json:"statement_no"`
	PurchaseOrderID   string                 `json:"purchase_order_id"`
	PONo              string                 `json:"po_no"`
	Supplier          *SupplierBrief         `json:"supplier,omitempty"`
	Period            string                 `json:"period"` // YYYY-MM（北京时间）
	PeriodStart       string                 `json:"period_start"`
	PeriodEnd         string                 `json:"period_end"`
	Records           int64                  `json:"records"`
	Opening           int64                  `json:"opening_micros"` // 期初应付（对账单起算时已有的应付，只在第一张上）
	Cost              int64                  `json:"cost_micros"`
	Deductions        int64                  `json:"deductions_micros"`
	Offsets           int64                  `json:"offsets_micros"`
	Other             int64                  `json:"other_micros"`
	CarryIn           int64                  `json:"carry_in_micros"`
	NetPayable        int64                  `json:"net_payable_micros"`
	CarryOut          int64                  `json:"carry_out_micros"`
	Rounding          int64                  `json:"rounding_micros"` // 应付净额四舍五入到分的差额（净额 − 未舍入的金额）
	IsFinal           bool                   `json:"is_final"`        // 期末对账单（终止、到期结清时立即出）
	CoverFrom         *time.Time             `json:"cover_from"`      // 期末对账单覆盖的起止时刻（月度单为空，按 period 自然月）
	CoverTo           *time.Time             `json:"cover_to"`
	Status            enum.POStatementStatus `json:"status"`
	ConfirmDeadline   time.Time              `json:"confirm_deadline"`
	ConfirmedAt       *time.Time             `json:"confirmed_at"`
	AutoConfirmed     bool                   `json:"auto_confirmed"`
	DisputeReason     *string                `json:"dispute_reason"`
	DisputeCount      int                    `json:"dispute_count"`
	ResolveNote       *string                `json:"resolve_note"`
	InvoiceNo         *string                `json:"invoice_no"`
	InvoiceAmount     *int64                 `json:"invoice_amount_micros"`
	InvoiceTaxRatePPM *int64                 `json:"invoice_tax_rate_ppm"`
	InvoiceDate       *string                `json:"invoice_date"`
	InvoiceFileKey    *string                `json:"invoice_file_key,omitempty"` // 管理端
	PaymentID         *string                `json:"payment_id"`
	PaidAt            *time.Time             `json:"paid_at"`
	ReplacedBy        *string                `json:"replaced_by"`
	CreatedAt         time.Time              `json:"created_at"`
	UpdatedAt         time.Time              `json:"updated_at"`
	// 净额为负、确认时转为追偿应收（to_recovery_micros > 0 时对账单净额 0、已结清，追偿见 recovery）
	ToRecovery     int64              `json:"to_recovery_micros"`
	RecoveryCredit int64              `json:"recovery_credit_micros"` // 作废重出时原单已收回的追偿，抵入本单（计入应付）
	Recovery       *StmtRecoveryBrief `json:"recovery"`
	// 供应商最近一次上传的发票（待核对 / 已确认 / 已驳回 / 已撤回）
	SupplierInvoice *StmtInvoiceBrief `json:"supplier_invoice"`
	// 登记时的发票代码、税额与查验结论（升级前登记的为空）
	InvoiceCode         *string               `json:"invoice_code"`
	InvoiceTax          *int64                `json:"invoice_tax_micros"`
	InvoiceVerifyStatus *enum.POInvoiceVerify `json:"invoice_verify_status"`
	InvoiceVerifyNote   *string               `json:"invoice_verify_note"`
	InvoiceManualReason *string               `json:"invoice_manual_reason"`
	// （管理端）：该供应商逾期未付的平台采购款合计（各采购单的追偿，含退款逾期转的）；不跨单自动抵账，只提示财务
	SupplierOverdue *int64 `json:"supplier_overdue_micros,omitempty"`
}

// StmtRecoveryBrief 是对账单转成的追偿应收（扣款单 rule = statement）的概况，详情页链接到扣款单看追偿台账。
type StmtRecoveryBrief struct {
	DeductionID string                 `json:"deduction_id"`
	DeductionNo string                 `json:"deduction_no"`
	Status      enum.PODeductionStatus `json:"status"`
	Amount      int64                  `json:"amount_micros"`      // 转追偿金额
	Recovered   int64                  `json:"recovered_micros"`   // 已收回（含作废重出时撤回的部分）
	Withdrawn   int64                  `json:"withdrawn_micros"`   // 作废重出时撤回的未收回部分
	Outstanding int64                  `json:"outstanding_micros"` // 未收回
}

func stmtDTO(ctx context.Context, q db.Querier, x *Statement, admin bool) StatementDTO {
	o := StatementDTO{ID: ids.Format(ids.POStatement, x.ID), StatementNo: x.No, PurchaseOrderID: ids.Format(ids.PurchaseOrder, x.POID),
		Period: x.PeriodStart.Format("2006-01"), PeriodStart: x.PeriodStart.Format(time.DateOnly), PeriodEnd: x.PeriodEnd.Format(time.DateOnly),
		Records: x.Records, Opening: x.Opening, Cost: x.Cost, Deductions: x.Deductions, Offsets: x.Offsets, Other: x.Other, CarryIn: x.CarryIn, NetPayable: x.NetPayable,
		CarryOut: x.CarryOut, Rounding: x.Rounding, IsFinal: x.IsFinal, CoverFrom: x.CoverFrom, CoverTo: x.CoverTo, Status: enum.POStatementStatus(x.Status), ConfirmDeadline: x.ConfirmDeadline, ConfirmedAt: x.ConfirmedAt,
		AutoConfirmed: x.AutoConfirmed, DisputeReason: x.DisputeReason, DisputeCount: x.DisputeCount, ResolveNote: x.ResolveNote,
		InvoiceNo: x.InvoiceNo, InvoiceAmount: x.InvoiceAmount, InvoiceTaxRatePPM: x.InvoiceTaxRatePPM, PaidAt: x.PaidAt, CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
	_ = q.QueryRow(ctx, `SELECT po_no FROM purchase_orders WHERE id = $1`, x.POID).Scan(&o.PONo)
	if x.InvoiceDate != nil {
		v := x.InvoiceDate.Format(time.DateOnly)
		o.InvoiceDate = &v
	}
	if x.PaymentID != nil {
		v := ids.Format(ids.POPayment, *x.PaymentID)
		o.PaymentID = &v
	}
	if x.ReplacedBy != nil {
		v := ids.Format(ids.POStatement, *x.ReplacedBy)
		o.ReplacedBy = &v
	}
	if admin {
		sb := supplierBrief(ctx, q, x.SupplierID)
		o.Supplier, o.InvoiceFileKey = &sb, x.InvoiceFileKey
		var ov int64
		if q.QueryRow(ctx, `SELECT COALESCE(sum(to_receivable - recovered), 0) FROM po_deductions WHERE supplier_id = $1 AND status = $2
			AND recovered < to_receivable AND overdue_at IS NOT NULL`, x.SupplierID, enum.PODedEffective).Scan(&ov) == nil {
			o.SupplierOverdue = &ov
		}
	}
	o.ToRecovery, o.RecoveryCredit = x.ToRecovery, x.RecoveryCredit
	o.SupplierInvoice = stmtInvoiceBrief(ctx, q, x.ID)
	o.InvoiceCode, o.InvoiceTax = x.InvoiceCode, x.InvoiceTax
	if x.InvoiceVerifyStatus != nil {
		v := enum.POInvoiceVerify(*x.InvoiceVerifyStatus)
		o.InvoiceVerifyStatus = &v
	}
	if admin {
		o.InvoiceVerifyNote, o.InvoiceManualReason = x.InvoiceVerifyNote, x.InvoiceManualReason
	}
	if x.RecoveryDeductionID != nil {
		b := StmtRecoveryBrief{DeductionID: ids.Format(ids.PODeduction, *x.RecoveryDeductionID)}
		var st int16
		if err := q.QueryRow(ctx, `SELECT d.deduction_no, d.status, d.amount, d.recovered,
			COALESCE((SELECT -sum(r.amount) FROM po_recovery_ledger r WHERE r.deduction_id = d.id AND r.kind = $2), 0)
			FROM po_deductions d WHERE d.id = $1`, *x.RecoveryDeductionID, enum.PORecWithdrawn).Scan(&b.DeductionNo, &st, &b.Amount, &b.Recovered, &b.Withdrawn); err == nil {
			b.Status, b.Outstanding = enum.PODeductionStatus(st), b.Amount-b.Recovered
			o.Recovery = &b
		}
	}
	return o
}

// monthStart 返回北京时间 t 所在月首日（DATE 语义，UTC 零点表示）与对应的 UTC 时刻。
func monthStart(t time.Time) (date time.Time, at time.Time) {
	b := t.In(clock.Shanghai)
	at = time.Date(b.Year(), b.Month(), 1, 0, 0, 0, 0, clock.Shanghai)
	return time.Date(b.Year(), b.Month(), 1, 0, 0, 0, 0, time.UTC), at.UTC()
}

// statementScope 报告采购单是否出采购对账单（后付月结，或允许超额；打开过超额的单子之后关掉也一直按对账单走）。
// 范围内的单子应付只走「对账单 → 发票 → 付款」，不能再直接建应付结清批次。
func statementScope(p *PO) bool {
	return p.Terms == enum.POPostpay || p.OverageAllowed || p.StmtSince != nil
}

// stmtStart 是采购对账单的起算时刻：stmt_since（打开超额的时刻、或迁移时的存量单子），否则上线时间，再否则创建时间。
func stmtStart(p *PO) time.Time {
	switch {
	case p.StmtSince != nil:
		return *p.StmtSince
	case p.GoingLiveAt != nil:
		return *p.GoingLiveAt
	}
	return p.CreatedAt
}

// payableReserved 是应付余额里已被占用、不能再被质量扣款冲抵或预付到账抵扣的部分：
// 不挂对账单的已建未付应付结清批次（待付、待复核、登记失败），加上还没付款的采购对账单（待确认、有异议、已确认、已开票）的净额
// （挂对账单的结清批次已含在对账单净额里，不重复算）。没出单的当月应付不占用：本月的扣款、抵扣会作为本月对账单的扣减项。
func payableReserved(ctx context.Context, q db.Querier, poID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE((SELECT sum(amount) FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5) AND statement_id IS NULL), 0)
		+ COALESCE((SELECT sum(net_payable) FROM po_statements WHERE po_id = $1 AND status IN ($6, $7, $8, $9)), 0)`,
		poID, enum.POPayPayableSettle, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed,
		enum.POStmtPendingConfirm, enum.POStmtConfirmed, enum.POStmtDisputed, enum.POStmtInvoiced).Scan(&v)
	return v, err
}

// confirmDays 读 po_statement_confirm_days（供应商确认对账单的期限，天；期末对账单同月度单）。
func (s *Service) confirmDays(ctx context.Context) int64 {
	return settingInt(ctx, s.d.Settings, "po_statement_confirm_days", 7)
}

// statementDay 读 po_statement_day，限定在 1～28（29～31 会跳过短月；系统设置也按 1～28 校验）。
func statementDay(ctx context.Context, s *Service) int64 {
	return min(max(settingInt(ctx, s.d.Settings, "po_statement_day", 3), 1), 28)
}

// stmtAmounts 按台账算一个月的对账单金额（[from, to) 是北京自然月的 UTC 时刻）。
func stmtAmounts(ctx context.Context, q db.Querier, poID int64, from, to time.Time) (x Statement, any bool, err error) {
	var n int64
	err = q.QueryRow(ctx, `SELECT count(*),
		COALESCE(sum(record_n) FILTER (WHERE kind IN ($4, $5)), 0),
		COALESCE(sum(payable_delta) FILTER (WHERE kind IN ($4, $5)), 0),
		COALESCE(-sum(payable_delta) FILTER (WHERE kind = $6), 0),
		COALESCE(-sum(payable_delta) FILTER (WHERE kind = $7), 0),
		COALESCE(sum(payable_delta) FILTER (WHERE kind = $8), 0)
		FROM po_ledger WHERE po_id = $1 AND created_at >= $2 AND created_at < $3 AND kind IN ($4, $5, $6, $7, $8)`,
		poID, from, to, enum.POLedPayable, enum.POLedOvershoot, enum.POLedDeductPayable, enum.POLedOffset, enum.POLedRefundExcess).
		Scan(&n, &x.Records, &x.Cost, &x.Deductions, &x.Offsets, &x.Other)
	return x, n > 0, err
}

// generateStatement 为采购单生成 period（北京月首日）那个月的月度对账单（已有未作废的不重复生成）。返回生成的对账单（没有要出的返回 nil）。
// credit：作废重出时原单已收回的追偿，计入新单。
func generateStatement(ctx context.Context, tx db.Querier, p *PO, period time.Time, confirmDays int64, now time.Time, replaces *int64, credit int64) (*Statement, error) {
	from := time.Date(period.Year(), period.Month(), 1, 0, 0, 0, 0, clock.Shanghai).UTC()
	to := time.Date(period.Year(), period.Month()+1, 1, 0, 0, 0, 0, clock.Shanghai).UTC()
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_statements WHERE po_id = $1 AND period_start = $2 AND status <> $3 AND NOT is_final)`,
		p.ID, period, enum.POStmtVoided).Scan(&exists); err != nil || exists {
		return nil, err
	}
	// 起算月只算起算时刻之后的台账（起算前的应付已计入期初 stmt_opening）
	since := stmtStart(p)
	if since.After(from) {
		from = since
	}
	if !to.After(from) {
		return nil, nil
	}
	x, any, err := stmtAmounts(ctx, tx, p.ID, from, to)
	if err != nil {
		return nil, err
	}
	if p.StmtSince != nil && p.StmtOpening > 0 {
		if sm, _ := monthStart(*p.StmtSince); sm.Equal(period) {
			x.Opening = p.StmtOpening
			any = true
		}
	}
	// 上期结转：最近一张未作废、早于本月的对账单的 carry_out
	if x.CarryIn, err = monthlyCarryIn(ctx, tx, p.ID, period); err != nil {
		return nil, err
	}
	x.RecoveryCredit = credit
	if !any && x.CarryIn == 0 && replaces == nil && credit == 0 {
		return nil, nil
	}
	x.PeriodStart, x.PeriodEnd = period, time.Date(period.Year(), period.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	if err := insertStatement(ctx, tx, p, &x, confirmDays, now); err != nil {
		return nil, err
	}
	return &x, nil
}

// monthlyCarryIn 是 period 那个月的月度单应有的上期结转：最近一张未作废、早于本月的对账单的 carry_out。
func monthlyCarryIn(ctx context.Context, q db.Querier, poID int64, period time.Time) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE((SELECT carry_out FROM po_statements WHERE po_id = $1 AND period_start < $2 AND status <> $3
		ORDER BY period_start DESC, created_at DESC LIMIT 1), 0)`, poID, period, enum.POStmtVoided).Scan(&v)
	return v, err
}

// stmtRaw 是对账单未舍入的金额：期初 + 成本 − 扣款 − 预付抵扣 + 其他应付 + 上期结转 + 已收回追偿抵入。
func stmtRaw(x *Statement) int64 {
	return x.Opening + x.Cost - x.Deductions - x.Offsets + x.Other + x.CarryIn + x.RecoveryCredit
}

// stmtNet 按算应付净额：raw = opening + cost − deductions − offsets + other + carry_in；
// raw > 0 时净额 = raw 四舍五入到分（money.DivRoundHalfUp：不足 0.5 分舍、满 0.5 分进，与平台其余金额舍入同一函数），
// rounding = 净额 − raw（−0.4999 分 ～ +0.5 分）；raw ≤ 0 时净额 0、raw 整笔作为 carry_out 结转下期，不舍入（结转到下期再一起舍入）。
func stmtNet(raw int64) (net, carryOut, rounding int64) {
	if raw <= 0 {
		return 0, raw, 0
	}
	net = roundFen(raw)
	return net, 0, net - raw
}

// roundFen 把金额四舍五入到分（half-up，负数按绝对值进位）。
func roundFen(v int64) int64 {
	return money.DivRoundHalfUp(v, int64(money.MicrosPerFen)) * int64(money.MicrosPerFen)
}

// insertStatement 算净额、写对账单与舍入差额（round_off 台账）、时间线和站内信。x 里已填好期间与各项金额。
func insertStatement(ctx context.Context, tx db.Querier, p *PO, x *Statement, confirmDays int64, now time.Time) error {
	x.NetPayable, x.CarryOut, x.Rounding = stmtNet(stmtRaw(x))
	if x.ID == 0 {
		x.ID = ids.New()
	}
	x.No, x.POID, x.SupplierID = ids.NewNo("PS"), p.ID, p.SupplierID
	x.Status = enum.POStmtPendingConfirm
	if x.ConfirmDeadline.IsZero() { // 并入迟到台账重出的期末单沿用原期限（mergeFinal）
		x.ConfirmDeadline = now.Add(time.Duration(confirmDays) * 24 * time.Hour)
	}
	if x.CreatedAt.IsZero() { // 月度单重出后链上的期末单跟着重出时沿用原单的时刻，保持链上次序（rechainAfter）
		x.CreatedAt = now
	}
	if _, err := tx.Exec(ctx, `INSERT INTO po_statements (id, statement_no, po_id, supplier_id, period_start, period_end, records, cost, deductions, offsets,
		other, carry_in, net_payable, carry_out, status, confirm_deadline, created_at, opening, rounding, is_final, cover_from, cover_to, recovery_credit)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)`,
		x.ID, x.No, x.POID, x.SupplierID, x.PeriodStart, x.PeriodEnd, x.Records, x.Cost, x.Deductions, x.Offsets, x.Other, x.CarryIn, x.NetPayable,
		x.CarryOut, x.Status, x.ConfirmDeadline, x.CreatedAt, x.Opening, x.Rounding, x.IsFinal, x.CoverFrom, x.CoverTo, x.RecoveryCredit); err != nil {
		return err
	}
	if x.RecoveryCredit > 0 {
		if err := adjustStmtRecovery(ctx, tx, p, enum.POLedRecoveryCredit, x.RecoveryCredit, x.ID,
			fmt.Sprintf("采购对账单 %s：原单作废时已收回的追偿 ¥%s 抵入本单（计入应付）", x.No, money.FormatYuan(money.Micros(x.RecoveryCredit), 2))); err != nil {
			return err
		}
	}
	if x.Rounding != 0 {
		if err := adjustPayableRounding(ctx, tx, p, x.Rounding, x.ID,
			fmt.Sprintf("采购对账单 %s 应付净额四舍五入到分的差额", x.No)); err != nil {
			return err
		}
	}
	label := x.PeriodStart.Format("2006-01") + " 采购对账单"
	if x.IsFinal {
		label = "期末采购对账单（" + x.CoverFrom.In(clock.Shanghai).Format("2006-01-02 15:04") + " ～ " + x.CoverTo.In(clock.Shanghai).Format("2006-01-02 15:04") + "）"
	}
	note := fmt.Sprintf("%s %s：应付净额 ¥%s", label, x.No, money.FormatYuan(money.Micros(x.NetPayable), 2))
	if x.Rounding != 0 {
		note += fmt.Sprintf("（四舍五入到分，尾差 %s 元记台账「尾差抹零」）", money.FormatYuan(money.Micros(x.Rounding), 6))
	}
	if err := event(ctx, tx, p.ID, 0, 0, "statement_generated", enum.ActorSystem, 0, note); err != nil {
		return err
	}
	_, err := notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOStatement, Title: "平台采购对账单待确认",
		Body: fmt.Sprintf("采购单 %s 的%s已生成，应付净额 ¥%s。请在 %s 前到卖家中心确认或提异议，逾期视为确认。", p.No, label,
			money.FormatYuan(money.Micros(x.NetPayable), 2), x.ConfirmDeadline.In(clock.Shanghai).Format("2006-01-02 15:04")),
		Target: "/sell/po-statements/" + ids.Format(ids.POStatement, x.ID)})
	return err
}

// statementsDue（任务）：到了生成日，补齐采购单从开始执行到上一个月缺的对账单；逾期未确认的视为确认。
func (s *Service) statementsDue(ctx context.Context, tx pgx.Tx, p *PO, now time.Time) (int, error) {
	n := 0
	confirmDays := settingInt(ctx, s.d.Settings, "po_statement_confirm_days", 7)
	// 逾期视为确认（不看 scope：已生成的单子照常收口）
	rows, err := tx.Query(ctx, `SELECT id FROM po_statements WHERE po_id = $1 AND status = $2 AND confirm_deadline < $3`, p.ID, enum.POStmtPendingConfirm, now)
	if err != nil {
		return 0, err
	}
	late, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	for _, id := range late {
		x, err := GetStatement(ctx, tx, id, true)
		if err != nil {
			return n, err
		}
		if err := confirmStatement(ctx, tx, p, x, true, now); err != nil {
			return n, err
		}
	}
	if !statementScope(p) || p.ActivatedAt == nil && p.GoingLiveAt == nil {
		return n, nil
	}
	// 终止 / 到期结清后只出期末对账单（含之后进来的台账补出的期末单），不再出月度单；关闭后（出过期末单的）也不再出
	if p.StmtFinalAt != nil || p.Status == enum.POSettling || p.Status == enum.POTerminated {
		m, err := finalDue(ctx, tx, p, confirmDays, now)
		if err != nil {
			return n + m, err
		}
		// 存量修复：升级前已确认、为负、链上最后一张的对账单补转追偿
		return n + m, legacyNegativeFix(ctx, tx, p, now)
	}
	day := statementDay(ctx, s)
	b := now.In(clock.Shanghai)
	if int64(b.Day()) < day {
		return n, nil
	}
	cur, _ := monthStart(now)
	m, _ := monthStart(stmtStart(p))
	for m.Before(cur) {
		x, err := generateStatement(ctx, tx, p, m, confirmDays, now, nil, 0)
		if err != nil {
			return n, err
		}
		if x != nil {
			n++
		}
		m = time.Date(m.Year(), m.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}
	return n, nil
}

// confirmStatement：待确认 → 已确认（auto = 逾期视为确认）；净额为 0 的直接已付款。
// 净额为负、后面没有下一张可结转的（期末单，或已终止 / 结清单子链上最后一张月度单）在这里转成追偿应收（convertNegative）。
func confirmStatement(ctx context.Context, q pgx.Tx, p *PO, x *Statement, auto bool, now time.Time) error {
	if x.Status != enum.POStmtPendingConfirm {
		return httpx.Conflict("对账单当前不在待确认状态")
	}
	to := enum.POStmtConfirmed
	var paid any
	if x.NetPayable == 0 {
		to, paid = enum.POStmtPaid, now
	}
	if _, err := q.Exec(ctx, `UPDATE po_statements SET status = $2, confirmed_at = $3, auto_confirmed = $4, paid_at = $5 WHERE id = $1`,
		x.ID, to, now, auto, paid); err != nil {
		return err
	}
	x.Status = to
	note := x.No + " 供应商已确认"
	if auto {
		note = x.No + " 逾期未确认，视为确认"
	}
	if err := event(ctx, q, p.ID, 0, 0, "statement_confirmed", enum.ActorSystem, 0, note); err != nil {
		return err
	}
	if x.CarryOut < 0 {
		tail, err := stmtTail(ctx, q, p, x)
		if err != nil {
			return err
		}
		if tail {
			if err := convertNegative(ctx, q, p, x, now); err != nil {
				return err
			}
		}
	}
	if to == enum.POStmtPaid {
		// 净额为 0 的（多见于期末对账单）确认即已付款：终止 / 结清中的单子可能就此可以关闭
		_, err := tryClose(ctx, q, p, now)
		return err
	}
	return nil
}

// markStatementPaid：应付结清批次带 statement_id 时，付款生效后对账单置已付款（apply 调）。
func markStatementPaid(ctx context.Context, q db.Querier, x *Payment, now time.Time) error {
	var sid *int64
	if err := q.QueryRow(ctx, `SELECT statement_id FROM po_payments WHERE id = $1`, x.ID).Scan(&sid); err != nil || sid == nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE po_statements SET status = $2, paid_at = $3 WHERE id = $1 AND status = $4`, *sid, enum.POStmtPaid, now, enum.POStmtInvoiced)
	return err
}

// ---- 管理端 ----

// GET /api/admin/po-statements?status=&po_id=&supplier_id=&period=YYYY-MM&page=&page_size=
func (s *Service) handleStatementList(w http.ResponseWriter, r *http.Request) error {
	return s.listStatements(w, r, 0)
}

func (s *Service) listStatements(w http.ResponseWriter, r *http.Request, supplier int64) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	conds := []string{"true"}
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	admin := supplier == 0
	if !admin {
		add("supplier_id = ?", supplier)
	}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParsePOStatementStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取值不对")
		}
		add("status = ?", st)
	}
	if v := q.Get("po_id"); v != "" {
		id, err := ids.Parse(ids.PurchaseOrder, v)
		if err != nil {
			return httpx.BadRequest("po_id 格式不对")
		}
		add("po_id = ?", id)
	}
	if v := q.Get("supplier_id"); v != "" && admin {
		id, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("supplier_id 格式不对")
		}
		add("supplier_id = ?", id)
	}
	if v := q.Get("period"); v != "" {
		t, err := time.Parse("2006-01", v)
		if err != nil {
			return httpx.BadRequest("period 格式为 YYYY-MM")
		}
		add("period_start = ?", t)
	}
	where := strings.Join(conds, " AND ")
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM po_statements WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+stmtCols+` FROM po_statements WHERE `+where+
		fmt.Sprintf(` ORDER BY period_start DESC, id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	var list []*Statement
	for rows.Next() {
		x, err := scanStatement(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := make([]StatementDTO, 0, len(list))
	for _, x := range list {
		out = append(out, stmtDTO(ctx, s.d.DB, x, admin))
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

// GET /api/admin/po-statements/{id}
func (s *Service) handleStatementGet(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	x, err := GetStatement(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	httpx.OK(w, stmtDTO(r.Context(), s.d.DB, x, true))
	return nil
}

// mutateStatement：锁采购单 → 锁对账单 → fn → 审计 → 返回对账单。
func (s *Service) mutateStatement(w http.ResponseWriter, r *http.Request, admin bool, action string,
	fn func(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, role int16, now time.Time) error) error {
	var actor int64
	var role int16
	if admin {
		st, err := staffOf(r)
		if err != nil {
			return err
		}
		actor, role = st.ID, st.Role
	} else {
		uid, err := userOf(r)
		if err != nil {
			return err
		}
		actor = uid
	}
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out StatementDTO
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x0, err := GetStatement(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !admin && x0.SupplierID != actor {
			return httpx.NotFound("采购对账单不存在")
		}
		p, err := GetPO(ctx, tx, x0.POID, true)
		if err != nil {
			return err
		}
		x, err := GetStatement(ctx, tx, id, true)
		if err != nil {
			return err
		}
		before := map[string]any{"status": enum.POStatementStatus(x.Status)}
		if err := fn(ctx, tx, p, x, actor, role, s.now()); err != nil {
			return err
		}
		x, err = GetStatement(ctx, tx, id, false)
		if err != nil {
			return err
		}
		out = stmtDTO(ctx, tx, x, admin)
		return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "po_statement", ObjectID: out.ID, Before: before,
			After: map[string]any{"status": out.Status, "net_payable_micros": out.NetPayable, "invoice_no": out.InvoiceNo}})
	})
	if err != nil {
		return mapErr(err)
	}
	httpx.OK(w, out)
	return nil
}

type resolveReq struct {
	Action string `json:"action"` // reissue 重出 / maintain 维持
	Note   string `json:"note"`
}

// POST /api/admin/po-statements/{id}/resolve（财务处理供应商异议；第二次及以后的异议由超管处理）
func (s *Service) handleStatementResolve(w http.ResponseWriter, r *http.Request) error {
	var req resolveReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	confirmDays := settingInt(r.Context(), s.d.Settings, "po_statement_confirm_days", 7)
	return s.mutateStatement(w, r, true, "po_statement.resolve", func(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, role int16, now time.Time) error {
		if x.Status != enum.POStmtDisputed {
			return httpx.Conflict("只有有异议的对账单需要处理")
		}
		if x.DisputeCount >= 2 && role != enum.RoleSuper {
			return httpx.E(httpx.CodeForbidden, "第二次及以后的异议由超管处理")
		}
		req.Note = strings.TrimSpace(req.Note)
		if req.Note == "" {
			return httpx.BadRequest("请写处理依据（note）")
		}
		dl := now.Add(time.Duration(confirmDays) * 24 * time.Hour)
		switch req.Action {
		case "maintain":
			if _, err := tx.Exec(ctx, `UPDATE po_statements SET status = $2, resolve_note = $3, confirm_deadline = $4 WHERE id = $1`,
				x.ID, enum.POStmtPendingConfirm, req.Note, dl); err != nil {
				return err
			}
			if err := event(ctx, tx, p.ID, 0, 0, "statement_maintained", enum.ActorStaff, actor, x.No+" 维持原单："+req.Note); err != nil {
				return err
			}
		case "reissue":
			credit, err := voidStatement(ctx, tx, p, x, req.Note, now)
			if err != nil {
				return err
			}
			var nx *Statement
			if x.IsFinal {
				nx, err = generateFinal(ctx, tx, p, x.CoverFrom, confirmDays, now, x, finalOpt{credit: credit})
			} else {
				nx, err = generateStatement(ctx, tx, p, x.PeriodStart, confirmDays, now, &x.ID, credit)
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE po_statements SET replaced_by = $2 WHERE id = $1`, x.ID, nx.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE po_statements SET dispute_count = $2, resolve_note = $3 WHERE id = $1`, nx.ID, x.DisputeCount, req.Note); err != nil {
				return err
			}
			if err := event(ctx, tx, p.ID, 0, 0, "statement_reissued", enum.ActorStaff, actor, x.No+" 作废重出 "+nx.No+"："+req.Note); err != nil {
				return err
			}
			// 月度单重出后，链上之后的对账单（更晚月份的月度单，再到期末单）按新的结转逐张核对，变了的跟着重出
			// （其中已转的追偿按 withdrawStmtRecovery 撤回；审查修正：以前只核对期末单，中间隔着的月度单会停在旧结转）
			if !x.IsFinal {
				if err := rechainAfter(ctx, tx, p, nx, confirmDays, now, actor); err != nil {
					return err
				}
			}
		default:
			return httpx.BadRequest("action 取 reissue、maintain")
		}
		_, err := notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOStatement, Title: "平台采购对账单异议已处理",
			Body: fmt.Sprintf("采购对账单 %s 的异议已处理（%s）：%s。请重新确认。", x.No, req.Action, req.Note), Target: "/sell/po-statements"})
		return err
	})
}

type invoiceReq struct {
	InvoiceNo  string `json:"invoice_no"`
	Amount     int64  `json:"amount_micros"` // 价税合计（= 对账单应付净额）
	TaxRatePPM int64  `json:"tax_rate_ppm"`
	IssuedOn   string `json:"invoice_date"` // YYYY-MM-DD
	FileKey    string `json:"file_key"`
	// 查验用。发票代码（数电票留空）、税额（不填按价税合计 × 税率 ÷ (1 + 税率) 四舍五入到分）、校验码后 6 位（专票可不填）；
	// 查验服务不可用时勾选 manual_checked 并写 manual_reason 才能登记。
	InvoiceCode   string `json:"invoice_code"`
	Tax           *int64 `json:"tax_micros"`
	CheckCode     string `json:"check_code"`
	ManualChecked bool   `json:"manual_checked"`
	ManualReason  string `json:"manual_reason"`
}

// taxFromTotal 按价税合计与税率算税额，四舍五入到分。
func taxFromTotal(total, ratePPM int64) int64 {
	if ratePPM <= 0 {
		return 0
	}
	// 税额 = total × rate / (1e6 + rate)，按分四舍五入
	fen := (total/10_000*ratePPM*2 + (1_000_000 + ratePPM)) / (2 * (1_000_000 + ratePPM))
	return fen * 10_000
}

// POST /api/admin/po-statements/{id}/invoice（财务登记供应商开来的增值税专用发票；登记前查验）
func (s *Service) handleStatementInvoice(w http.ResponseWriter, r *http.Request) error {
	var req invoiceReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	ctx := r.Context()
	req.InvoiceNo, req.FileKey = strings.TrimSpace(req.InvoiceNo), strings.TrimSpace(req.FileKey)
	req.InvoiceCode, req.CheckCode = strings.TrimSpace(req.InvoiceCode), strings.TrimSpace(req.CheckCode)
	if req.InvoiceNo == "" || len(req.InvoiceNo) > 64 || req.FileKey == "" || len(req.FileKey) > 256 {
		return httpx.BadRequest("发票号码、附件（file_key）必填")
	}
	if req.InvoiceCode != "" && !reInvCode.MatchString(req.InvoiceCode) {
		return httpx.BadRequest("发票代码是 10 位或 12 位数字（数电票没有代码，留空）")
	}
	if req.CheckCode != "" && !reCheckCode.MatchString(req.CheckCode) {
		return httpx.BadRequest("校验码填后 6 位数字（专票可不填）")
	}
	if !TaxRateAllowed(req.TaxRatePPM) {
		return httpx.BadRequest("tax_rate_ppm 取 60000（6%）、30000（3%）、10000（1%）或 0（免税）；9%、13% 须人工核实后登记")
	}
	if TaxRatesReview[req.TaxRatePPM] && (!req.ManualChecked || strings.TrimSpace(req.ManualReason) == "") {
		return httpx.BadRequest(TaxRateReviewNote(req.TaxRatePPM) + "；按这一税率登记须勾选「已人工查验」并写明原因")
	}
	d, err := time.Parse(time.DateOnly, req.IssuedOn)
	if err != nil {
		return httpx.BadRequest("invoice_date 格式为 YYYY-MM-DD")
	}
	tax := taxFromTotal(req.Amount, req.TaxRatePPM)
	if req.Tax != nil {
		tax = *req.Tax
		if tax < 0 || tax > req.Amount || !money.IsFenMultiple(money.Micros(tax)) {
			return httpx.BadRequest("税额不能为负、不能超过价税合计，精确到分")
		}
	}
	// 先在事务外查验（查验接口可能要几秒，不占着采购单的行锁）；登记事务里按最新状态再校验一遍
	x0, err := GetStatement(ctx, s.d.DB, id, false)
	if err != nil {
		return err
	}
	if x0.Status != enum.POStmtConfirmed {
		return httpx.Conflict("只有已确认的对账单可以登记发票")
	}
	if req.Amount != x0.NetPayable {
		return httpx.BadRequest(fmt.Sprintf("发票价税合计应等于对账单应付净额 ¥%s", money.FormatYuan(money.Micros(x0.NetPayable), 2)))
	}
	var pending0 int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM po_supplier_invoices WHERE statement_id = $1 AND status = $2`, x0.ID, enum.POInvPending).Scan(&pending0); err != nil {
		return err
	}
	if pending0 > 0 {
		return httpx.Conflict("供应商已上传发票、待财务核对，请先在「供应商发票」里确认或驳回")
	}
	// 没装配查验渠道（只有不经 wiring 的 Go 测试）时照不查验；生产、开发环境 wiring 一定装配（没配渠道的是 Unconfigured = 服务不可用）
	var verifyStatus *int16
	var verifyNote string
	var checkID *int64
	if v := invoiceChecker; v != nil {
		q := invoicecheck.Query{Code: req.InvoiceCode, Number: req.InvoiceNo, Date: d, Amount: req.Amount - tax, Tax: tax, Total: req.Amount, CheckCode: req.CheckCode}
		verdict := invoicecheck.Check(ctx, v, q, invoiceExpect(ctx, s.d.DB, s.settings(), x0.SupplierID, x0.NetPayable))
		actor := st.ID
		cid, err := recordCheck(ctx, s.d.DB, checkTargetRegister, x0.ID, x0.ID, q, verdict, &actor, s.now())
		if err != nil {
			return err
		}
		vs := verifyStatusOf(verdict.Outcome)
		checkID, verifyStatus, verifyNote = &cid, &vs, verdict.Summary()
		if err := blockedVerifyErr(vs, verifyNote, "登记"); err != nil {
			return err
		}
	}
	manualReason := ""
	if verifyStatus != nil && *verifyStatus != enum.POInvVerifyMatched {
		if err := manualReasonErr(req.ManualChecked, req.ManualReason); err != nil {
			if verifyNote != "" {
				return httpx.BadRequest(verifyNote + "。" + err.Error())
			}
			return err
		}
		manualReason = strings.TrimSpace(req.ManualReason)
	}
	// 9%、13% 登记前已要求勾选人工核实并写原因；查验相符或没装配查验渠道时也要留下这条复核记录
	if TaxRatesReview[req.TaxRatePPM] {
		manualReason = strings.TrimSpace(req.ManualReason)
	}
	return s.mutateStatement(w, r, true, "po_statement.invoice", func(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, role int16, now time.Time) error {
		if x.Status != enum.POStmtConfirmed {
			return httpx.Conflict("只有已确认的对账单可以登记发票")
		}
		var pending int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM po_supplier_invoices WHERE statement_id = $1 AND status = $2`, x.ID, enum.POInvPending).Scan(&pending); err != nil {
			return err
		}
		if pending > 0 {
			return httpx.Conflict("供应商已上传发票、待财务核对，请先在「供应商发票」里确认或驳回")
		}
		if req.Amount != x.NetPayable {
			return httpx.BadRequest(fmt.Sprintf("发票价税合计应等于对账单应付净额 ¥%s", money.FormatYuan(money.Micros(x.NetPayable), 2)))
		}
		if other, _, taken, err := invoiceTaken(ctx, tx, "", req.InvoiceNo, x.ID, 0); err != nil {
			return err
		} else if taken {
			return httpx.Conflict("这个发票号码已用在" + other + " 上（含供应商上传待核对的），同一张发票不能用两次")
		}
		if _, err := tx.Exec(ctx, `UPDATE po_statements SET status = $2, invoice_no = $3, invoice_amount = $4, invoice_tax_rate_ppm = $5, invoice_date = $6,
			invoice_file_key = $7, invoice_registered_by = $8, invoice_registered_at = $9, invoice_code = NULLIF($10, ''), invoice_tax = $11,
			invoice_verify_status = $12, invoice_verify_note = NULLIF($13, ''), invoice_manual_reason = NULLIF($14, ''), invoice_check_id = $15 WHERE id = $1`,
			x.ID, enum.POStmtInvoiced, req.InvoiceNo, req.Amount, req.TaxRatePPM, d, req.FileKey, actor, now, req.InvoiceCode, tax,
			verifyStatus, verifyNote, manualReason, checkID); err != nil {
			return err
		}
		if manualReason != "" {
			if err := audit.Write(ctx, tx, audit.Entry{Action: "po_statement.invoice_manual_check", ObjectType: "po_statement", ObjectID: ids.Format(ids.POStatement, x.ID),
				After: map[string]any{"invoice_no": req.InvoiceNo, "verify_status": verifyStatusLabel(verifyStatus), "verify_note": verifyNote,
					"tax_rate_ppm": req.TaxRatePPM, "manual_reason": manualReason}}); err != nil {
				return err
			}
		}
		if err := event(ctx, tx, p.ID, 0, 0, "statement_invoiced", enum.ActorStaff, actor, x.No+" 登记发票 "+req.InvoiceNo); err != nil {
			return err
		}
		_, err := s.autoPayment(ctx, tx, p, x.ID, now) // 同一事务生成应付结清批次（超应付余额的转人工）
		return err
	})
}

// POST /api/admin/po-statements/{id}/pay（财务：按已登记发票的对账单生成应付结清批次，之后在付款台账登记付款）
func (s *Service) handleStatementPay(w http.ResponseWriter, r *http.Request) error {
	return s.mutateStatement(w, r, true, "po_statement.pay", func(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, role int16, now time.Time) error {
		_, err := createStmtPayment(ctx, tx, p, x, actor, now)
		return err
	})
}

// ---- 卖家中心 ----

// GET /api/console/sell/po-statements?status=&po_id=&page=&page_size=
func (s *Service) handleSellerStatementList(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	return s.listStatements(w, r, uid)
}

// GET /api/console/sell/po-statements/{id}
func (s *Service) handleSellerStatementGet(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.POStatement)
	if err != nil {
		return err
	}
	x, err := GetStatement(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	if x.SupplierID != uid {
		return httpx.NotFound("采购对账单不存在")
	}
	httpx.OK(w, stmtDTO(r.Context(), s.d.DB, x, false))
	return nil
}

// POST /api/console/sell/po-statements/{id}/confirm
func (s *Service) handleSellerStatementConfirm(w http.ResponseWriter, r *http.Request) error {
	return s.mutateStatement(w, r, false, "po_statement.confirm", func(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, role int16, now time.Time) error {
		return confirmStatement(ctx, tx, p, x, false, now)
	})
}

// POST /api/console/sell/po-statements/{id}/dispute（供应商提异议，必填说明）
func (s *Service) handleSellerStatementDispute(w http.ResponseWriter, r *http.Request) error {
	var req reasonReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutateStatement(w, r, false, "po_statement.dispute", func(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, actor int64, role int16, now time.Time) error {
		if x.Status != enum.POStmtPendingConfirm {
			return httpx.Conflict("对账单当前不能提异议")
		}
		if now.After(x.ConfirmDeadline) {
			return httpx.Conflict("已超过确认期限（视为确认）")
		}
		req.Reason = strings.TrimSpace(req.Reason)
		if req.Reason == "" || len([]rune(req.Reason)) > 2000 {
			return httpx.BadRequest("异议说明必填，最多 2000 字")
		}
		if _, err := tx.Exec(ctx, `UPDATE po_statements SET status = $2, dispute_reason = $3, dispute_count = dispute_count + 1 WHERE id = $1`,
			x.ID, enum.POStmtDisputed, req.Reason); err != nil {
			return err
		}
		return event(ctx, tx, p.ID, 0, 0, "statement_disputed", enum.ActorUser, actor, x.No+" 供应商提异议")
	})
}

// verifyStatusLabel 是审计里的查验状态：没装配查验渠道（只有不经 wiring 的 Go 测试）时为空串。
func verifyStatusLabel(v *int16) any {
	if v == nil {
		return ""
	}
	return enum.POInvoiceVerify(*v)
}
