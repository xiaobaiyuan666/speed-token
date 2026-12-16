package procurement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 质量扣款单（方案第 8、11 节）：
//
//	运营发起（附证据与计算；系统按采购单 quality_rules 算出 calc_amount，运营可填更低的金额并写原因，不能更高）
//	  → 财务复核（复核人 ≠ 发起人；金额超 po_deduction_super_threshold 再经超管，审批人 ≠ 发起人、复核人）
//	  → 通知供应商，申辩期 po_deduction_appeal_days（7 天）：供应商可在卖家中心「申辩」（写理由、附件）或「确认」
//	  → 无申辩到期、或供应商确认：生效；有申辩：财务裁定（维持 / 改金额 / 撤销，裁定人 ≠ 发起人），维持与改金额即生效。
//	验真 / 抽检认定掉包（身份组失败，或灰区经人工不予放行）时系统自动生成扣款单（auto，认定时段采购成本全额扣回）。
//	单管理员模式下运营发起即通知供应商（复核、审批记同一人，审计 approval.one_step）；系统起草的可用率扣款单、灰区经人工不予放行的
//	掉包扣款单直接通知；只有身份组失败（没人判断过）的掉包、超门槛或 30 天内第 3 次起的可用率扣款单留「待财务复核」确认一次。
//
// 生效时按顺序分摊（金额都到分）：
//  1. 预付余额：预付单在上线验真～终止期间、预付余额 > 0 时，最多扣到与当前余额相同的金额；记台账 deduct_prepay、预付余额 + x、
//     recovered + x（「+ 扣款追回」：供应商要多履约或在结清时多退还 x；分录「借 预付账款」）；结清 / 终止中的单子退还批次随之变大。
//  2. 冲抵平台应付：剩余部分冲抵应付余额（扣掉已建未付的应付结清批次），记台账 deduct_payable、应付余额 − y、payable_deducted + y。
//  3. 追偿应收：还不够的记追偿应收 z（po_recovery_ledger +z），供应商开放市场应结收入按金额暂挂（hold_flags po_recovery），
//     收回途径：供应商付款（追偿收款批次）、履约保证金抵扣、财务把暂挂收入直接抵扣。
//
// 生效后：掉包 / 降级 → 采购单标「建议发起终止」；90 天内生效的故障超时扣款满两次 → 同样标记。终止仍走超管终止。

// Deduction 是 po_deductions 的一行。
type Deduction struct {
	ID             int64
	No             string
	POID           int64
	SupplierID     int64
	Rule           int16
	Status         int16
	Auto           bool
	SourceReportID *int64
	PeriodFrom     time.Time
	PeriodTo       time.Time
	Basis          json.RawMessage
	Evidence       json.RawMessage
	CalcAmount     int64
	Amount         int64
	Reason         string
	CreatedBy      *int64
	NeedsSuper     bool
	ReviewedBy     *int64
	ReviewedAt     *time.Time
	ReviewNote     *string
	ApprovedBy     *int64
	ApprovedAt     *time.Time
	AppealDeadline *time.Time
	AppealReason   *string
	AppealFiles    json.RawMessage
	AppealedAt     *time.Time
	DecidedBy      *int64
	DecidedAt      *time.Time
	DecisionNote   *string
	EffectiveAt    *time.Time
	Accepted       bool
	FromPrepay     int64
	FromPayable    int64
	ToReceivable   int64
	Recovered      int64
	Version        int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	StatementID    *int64 // rule = statement 时，净额为负、转成这笔追偿的采购对账单
	// rule = refund_overdue 时逾期转成这笔追偿的退还批次；追偿付款期限、标逾期的时刻
	RefundPaymentID *int64
	PayDueAt        *time.Time
	OverdueAt       *time.Time
	RemindSentAt    *time.Time // 申辩期满前 24 小时提醒的时刻
}

// systemRecovery 报告扣款单是不是系统把别的欠款转成的追偿（对账单负净额、退款逾期）：
// 不算扣款、不计入 deduction_total、不能申辩，收回前采购单不关单。
func (d *Deduction) systemRecovery() bool { return d.StatementID != nil || d.RefundPaymentID != nil }

// Outstanding 是追偿应收未收回的部分。
func (d *Deduction) Outstanding() int64 { return d.ToReceivable - d.Recovered }

const dedCols = `id, deduction_no, po_id, supplier_id, rule, status, auto, source_report_id, period_from, period_to, basis, evidence, calc_amount, amount,
	reason, created_by, needs_super, reviewed_by, reviewed_at, review_note, approved_by, approved_at, appeal_deadline, appeal_reason, appeal_files,
	appealed_at, decided_by, decided_at, decision_note, effective_at, accepted, from_prepay, from_payable, to_receivable, recovered, version, created_at, updated_at, statement_id,
	refund_payment_id, pay_due_at, overdue_at, remind_sent_at`

func scanDeduction(row scanner) (*Deduction, error) {
	var d Deduction
	err := row.Scan(&d.ID, &d.No, &d.POID, &d.SupplierID, &d.Rule, &d.Status, &d.Auto, &d.SourceReportID, &d.PeriodFrom, &d.PeriodTo, &d.Basis, &d.Evidence,
		&d.CalcAmount, &d.Amount, &d.Reason, &d.CreatedBy, &d.NeedsSuper, &d.ReviewedBy, &d.ReviewedAt, &d.ReviewNote, &d.ApprovedBy, &d.ApprovedAt,
		&d.AppealDeadline, &d.AppealReason, &d.AppealFiles, &d.AppealedAt, &d.DecidedBy, &d.DecidedAt, &d.DecisionNote, &d.EffectiveAt, &d.Accepted,
		&d.FromPrepay, &d.FromPayable, &d.ToReceivable, &d.Recovered, &d.Version, &d.CreatedAt, &d.UpdatedAt, &d.StatementID,
		&d.RefundPaymentID, &d.PayDueAt, &d.OverdueAt, &d.RemindSentAt)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// GetDeduction 读扣款单；forUpdate 时加行锁。
func GetDeduction(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*Deduction, error) {
	sql := `SELECT ` + dedCols + ` FROM po_deductions WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	d, err := scanDeduction(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("扣款单不存在")
	}
	return d, err
}

// DeductionDTO 是扣款单（管理端与卖家中心共用，卖家中心不含内部审批人与备注）。
type DeductionDTO struct {
	ID              string                 `json:"id"`
	DeductionNo     string                 `json:"deduction_no"`
	PurchaseOrderID string                 `json:"purchase_order_id"`
	PONo            string                 `json:"po_no"`
	Supplier        *SupplierBrief         `json:"supplier,omitempty"`
	Rule            enum.PODeductionRule   `json:"rule"`
	Status          enum.PODeductionStatus `json:"status"`
	Auto            bool                   `json:"auto"`
	PeriodFrom      time.Time              `json:"period_from"`
	PeriodTo        time.Time              `json:"period_to"`
	Basis           json.RawMessage        `json:"basis"`
	Evidence        json.RawMessage        `json:"evidence"`
	CalcAmount      int64                  `json:"calc_amount_micros"`
	Amount          int64                  `json:"amount_micros"`
	Reason          string                 `json:"reason"`
	AppealDeadline  *time.Time             `json:"appeal_deadline"`
	AppealReason    *string                `json:"appeal_reason"`
	AppealFiles     json.RawMessage        `json:"appeal_files"`
	AppealedAt      *time.Time             `json:"appealed_at"`
	DecisionNote    *string                `json:"decision_note"`
	DecidedAt       *time.Time             `json:"decided_at"`
	EffectiveAt     *time.Time             `json:"effective_at"`
	Accepted        bool                   `json:"accepted"`
	FromPrepay      int64                  `json:"from_prepay_micros"`
	FromPayable     int64                  `json:"from_payable_micros"`
	ToReceivable    int64                  `json:"to_receivable_micros"`
	Recovered       int64                  `json:"recovered_micros"`   // 计入已收回的合计（含对账单作废重出时撤回的部分，见 withdrawn_micros）
	Withdrawn       int64                  `json:"withdrawn_micros"`   // 对账单作废重出时撤回、不再追偿的部分（不是供应商付的钱）
	Outstanding     int64                  `json:"outstanding_micros"` // 追偿应收未收回
	SourceReportID  *string                `json:"source_report_id,omitempty"`
	CreatedBy       *string                `json:"created_by,omitempty"`
	CreatedByName   *string                `json:"created_by_name,omitempty"`
	ReviewedByName  *string                `json:"reviewed_by_name,omitempty"`
	ApprovedByName  *string                `json:"approved_by_name,omitempty"`
	DecidedByName   *string                `json:"decided_by_name,omitempty"`
	NeedsSuper      *bool                  `json:"needs_super,omitempty"`
	ReviewedBy      *string                `json:"reviewed_by,omitempty"`
	ReviewedAt      *time.Time             `json:"reviewed_at,omitempty"`
	ReviewNote      *string                `json:"review_note,omitempty"`
	ApprovedBy      *string                `json:"approved_by,omitempty"`
	ApprovedAt      *time.Time             `json:"approved_at,omitempty"`
	DecidedBy       *string                `json:"decided_by,omitempty"`
	Recovery        []RecoveryDTO          `json:"recovery,omitempty"` // 详情：追偿台账
	StatementID     *string                `json:"statement_id"`       // rule = statement 时转成这笔追偿的采购对账单
	StatementNo     *string                `json:"statement_no"`
	RefundPaymentID *string                `json:"refund_payment_id"` // rule = refund_overdue 时逾期转成这笔追偿的退还批次
	PayDueAt        *time.Time             `json:"pay_due_at"`        // 追偿付款期限
	OverdueAt       *time.Time             `json:"overdue_at"`        // 已逾期（未收回前不能发起结算申请、不能转入余额，逾期后自动抵扣）
	CreatedAt       time.Time              `json:"created_at"`
	UpdatedAt       time.Time              `json:"updated_at"`
}

// RecoveryDTO 是追偿台账一行。
type RecoveryDTO struct {
	Kind      enum.PORecoveryKind `json:"kind"`
	Amount    int64               `json:"amount_micros"`
	RefType   *string             `json:"ref_type"`
	RefID     *string             `json:"ref_id"`
	Note      *string             `json:"note"`
	CreatedAt time.Time           `json:"created_at"`
}

func dedDTO(ctx context.Context, q db.Querier, d *Deduction, admin, withRecovery bool) (DeductionDTO, error) {
	o := DeductionDTO{ID: ids.Format(ids.PODeduction, d.ID), DeductionNo: d.No, PurchaseOrderID: ids.Format(ids.PurchaseOrder, d.POID),
		Rule: enum.PODeductionRule(d.Rule), Status: enum.PODeductionStatus(d.Status), Auto: d.Auto, PeriodFrom: d.PeriodFrom, PeriodTo: d.PeriodTo,
		Basis: d.Basis, Evidence: d.Evidence, CalcAmount: d.CalcAmount, Amount: d.Amount, Reason: d.Reason, AppealDeadline: d.AppealDeadline,
		AppealReason: d.AppealReason, AppealFiles: d.AppealFiles, AppealedAt: d.AppealedAt, DecisionNote: d.DecisionNote, DecidedAt: d.DecidedAt,
		EffectiveAt: d.EffectiveAt, Accepted: d.Accepted, FromPrepay: d.FromPrepay, FromPayable: d.FromPayable, ToReceivable: d.ToReceivable,
		Recovered: d.Recovered, Outstanding: d.Outstanding(), CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt, PayDueAt: d.PayDueAt, OverdueAt: d.OverdueAt}
	if d.RefundPaymentID != nil {
		v := ids.Format(ids.POPayment, *d.RefundPaymentID)
		o.RefundPaymentID = &v
	}
	_ = q.QueryRow(ctx, `SELECT po_no FROM purchase_orders WHERE id = $1`, d.POID).Scan(&o.PONo)
	if d.StatementID != nil {
		_ = q.QueryRow(ctx, `SELECT COALESCE(-sum(amount), 0) FROM po_recovery_ledger WHERE deduction_id = $1 AND kind = $2`, d.ID, enum.PORecWithdrawn).Scan(&o.Withdrawn)
		v := ids.Format(ids.POStatement, *d.StatementID)
		o.StatementID = &v
		var no string
		if q.QueryRow(ctx, `SELECT statement_no FROM po_statements WHERE id = $1`, *d.StatementID).Scan(&no) == nil {
			o.StatementNo = &no
		}
	}
	if len(o.AppealFiles) == 0 {
		o.AppealFiles = json.RawMessage(`[]`)
	}
	if admin {
		sb := supplierBrief(ctx, q, d.SupplierID)
		o.Supplier = &sb
		if d.SourceReportID != nil {
			v := ids.Format(ids.VerifyReport, *d.SourceReportID)
			o.SourceReportID = &v
		}
		ns := d.NeedsSuper
		o.CreatedBy, o.NeedsSuper, o.ReviewedBy, o.ReviewedAt, o.ReviewNote = staffRef(d.CreatedBy), &ns, staffRef(d.ReviewedBy), d.ReviewedAt, d.ReviewNote
		o.ApprovedBy, o.ApprovedAt, o.DecidedBy = staffRef(d.ApprovedBy), d.ApprovedAt, staffRef(d.DecidedBy)
		if err := fillStaffNames(ctx, q, nameRef{o.CreatedBy, &o.CreatedByName}, nameRef{o.ReviewedBy, &o.ReviewedByName},
			nameRef{o.ApprovedBy, &o.ApprovedByName}, nameRef{o.DecidedBy, &o.DecidedByName}); err != nil {
			return o, err
		}
	}
	if withRecovery {
		rows, err := q.Query(ctx, `SELECT kind, amount, ref_type, ref_id, note, created_at FROM po_recovery_ledger WHERE deduction_id = $1 ORDER BY created_at, id`, d.ID)
		if err != nil {
			return o, err
		}
		defer rows.Close()
		o.Recovery = []RecoveryDTO{}
		for rows.Next() {
			var x RecoveryDTO
			var k int16
			var ref *int64
			if err := rows.Scan(&k, &x.Amount, &x.RefType, &ref, &x.Note, &x.CreatedAt); err != nil {
				return o, err
			}
			x.Kind = enum.PORecoveryKind(k)
			if ref != nil && x.RefType != nil && admin {
				v := fmt.Sprint(*ref)
				switch *x.RefType {
				case "po_payment":
					v = ids.Format(ids.POPayment, *ref)
				case "settlement_entry":
					v = ids.Format(ids.SettlementEntry, *ref)
				case "po_deposit":
					v = ids.Format(ids.PurchaseOrder, *ref)
				case "po_statement":
					v = ids.Format(ids.POStatement, *ref)
				}
				x.RefID = &v
			}
			o.Recovery = append(o.Recovery, x)
		}
		if err := rows.Err(); err != nil {
			return o, err
		}
	}
	return o, nil
}

// ---- 发起 ----

// DeductionInput 是运营发起扣款（或预览）的请求体。
type DeductionInput struct {
	Rule       string          `json:"rule"` // availability / response / substitution / other
	PeriodFrom *time.Time      `json:"period_from"`
	PeriodTo   *time.Time      `json:"period_to"`
	Inputs     DeductionInputs `json:"inputs"`
	Amount     *int64          `json:"amount_micros"` // 可选：低于计算值时写原因；other 必填
	Reason     string          `json:"reason"`
	Evidence   struct {
		Text  string   `json:"text"`
		Files []string `json:"files"`
	} `json:"evidence"`
}

func (in *DeductionInput) resolve(ctx context.Context, q db.Querier, p *PO, now time.Time) (int16, Calc, int64, error) {
	rule, err := enum.ParsePODeductionRule(in.Rule)
	if err != nil || rule == enum.PODedStatement || rule == enum.PODedRefundOverdue {
		return 0, Calc{}, 0, httpx.BadRequest("rule 取 availability、response、substitution、other")
	}
	var from, to time.Time
	if in.PeriodFrom != nil {
		from = *in.PeriodFrom
	}
	if in.PeriodTo != nil {
		to = *in.PeriodTo
	}
	if rule != enum.PODedResponse {
		if in.PeriodFrom == nil || in.PeriodTo == nil {
			return 0, Calc{}, 0, httpx.BadRequest("period_from、period_to 必填（认定时段）")
		}
		if to.After(now.Add(time.Minute)) {
			return 0, Calc{}, 0, httpx.BadRequest("认定时段不能晚于现在")
		}
	}
	c, err := calcDeduction(ctx, q, p, rule, from, to, in.Inputs, now)
	if err != nil {
		return 0, c, 0, err
	}
	amount := c.Amount
	if in.Amount != nil {
		a := *in.Amount
		if a <= 0 || !money.IsFenMultiple(money.Micros(a)) {
			return 0, c, 0, httpx.BadRequest("amount_micros 必须为正且精确到分")
		}
		if rule != enum.PODedOther && a > c.Amount {
			return 0, c, 0, httpx.BadRequest(fmt.Sprintf("扣款金额不能高于按合同规则算出的 ¥%s", money.FormatYuan(money.Micros(c.Amount), 2)))
		}
		amount = a
	} else if rule == enum.PODedOther {
		return 0, c, 0, httpx.BadRequest("其他约定的扣款要填 amount_micros")
	}
	if amount <= 0 {
		return 0, c, 0, httpx.BadRequest("按合同规则算出的扣款为 0（认定时段没有采购成本），不需要发起")
	}
	return rule, c, amount, nil
}

// POST /api/admin/purchase-orders/{id}/deductions/preview（运营：按规则试算，不落库）
func (s *Service) handleDeductionPreview(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	var in DeductionInput
	if err := httpx.ReadJSON(w, r, &in, 64<<10); err != nil {
		return err
	}
	ctx := r.Context()
	p, err := GetPO(ctx, s.d.DB, id, false)
	if err != nil {
		return mapErr(err)
	}
	rule, err := enum.ParsePODeductionRule(in.Rule)
	if err != nil || rule == enum.PODedStatement || rule == enum.PODedRefundOverdue {
		return httpx.BadRequest("rule 取 availability、response、substitution、other")
	}
	var from, to time.Time
	if in.PeriodFrom != nil {
		from = *in.PeriodFrom
	}
	if in.PeriodTo != nil {
		to = *in.PeriodTo
	}
	c, err := calcDeduction(ctx, s.d.DB, p, rule, from, to, in.Inputs, s.now())
	if err != nil {
		return err
	}
	httpx.OK(w, c)
	return nil
}

func deductableStatus(st int16) bool {
	switch st {
	case enum.POGoingLive, enum.POActive, enum.POExhausted, enum.POSettling, enum.POTerminated, enum.POClosed:
		return true
	}
	return false
}

// insertDeduction 写一张待财务复核的扣款单并记时间线。createdBy 为 0 表示系统生成。
func insertDeduction(ctx context.Context, q db.Querier, p *PO, rule int16, c Calc, amount int64, reason string, evidence any, createdBy int64,
	reportID *int64, now time.Time) (int64, error) {
	basis, _ := json.Marshal(c)
	ev, _ := json.Marshal(evidence)
	id := ids.New()
	var cb any
	if createdBy != 0 {
		cb = createdBy
	}
	tag, err := q.Exec(ctx, `INSERT INTO po_deductions (id, deduction_no, po_id, supplier_id, rule, status, auto, source_report_id, period_from, period_to,
		basis, evidence, calc_amount, amount, reason, created_by, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT (source_report_id, po_id) DO NOTHING`,
		id, ids.NewNo("DD"), p.ID, p.SupplierID, rule, enum.PODedPendingReview, createdBy == 0, reportID, c.PeriodFrom, c.PeriodTo, basis, ev,
		c.Amount, amount, reason, cb, now)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, errDupReport
	}
	actor, aid := enum.ActorStaff, createdBy
	if createdBy == 0 {
		actor = enum.ActorSystem
	}
	return id, event(ctx, q, p.ID, 0, 0, "deduction_created", actor, aid,
		fmt.Sprintf("%s 扣款 ¥%s：%s", enum.PODeductionRule(rule).Code(), money.FormatYuan(money.Micros(amount), 2), reason))
}

// ruleCovered：采购单上已有的同类扣款单（rule 相同；驳回、撤销的除外）与 [from, to) 重叠时，返回它们覆盖到的最晚时刻；不重叠返回 nil。
// 掉包与可用率都是按认定时段的采购成本算，同一段成本不能扣两次。
func ruleCovered(ctx context.Context, q db.Querier, poID int64, rule int16, from, to time.Time) (*time.Time, error) {
	var until *time.Time
	err := q.QueryRow(ctx, `SELECT max(period_to) FROM po_deductions WHERE po_id = $1 AND rule = $2 AND status NOT IN ($3, $4)
		AND period_from < $6 AND period_to > $5`, poID, rule, enum.PODedRejected, enum.PODedWithdrawn, from, to).Scan(&until)
	return until, err
}

// errDupReport 表示同一份验真报告已生成过扣款单。
var errDupReport = errors.New("procurement: 该验真报告已生成过扣款单")

// POST /api/admin/purchase-orders/{id}/deductions（运营发起扣款单；返回扣款单）
//
// 单管理员模式（approval.OneStep）下发起即决定——同一事务里记复核（超阈值再记审批）为发起人、直接通知供应商进申辩期，
// 审计另记 approval.one_step；多人模式照旧进「待财务复核」。
func (s *Service) handleDeductionCreate(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PurchaseOrder)
	if err != nil {
		return err
	}
	var in DeductionInput
	if err := httpx.ReadJSON(w, r, &in, 64<<10); err != nil {
		return err
	}
	ctx := r.Context()
	var out DeductionDTO
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		p, err := GetPO(ctx, tx, id, true)
		if err != nil {
			return err
		}
		now := s.now()
		if !deductableStatus(p.Status) {
			return httpx.Conflict("只有已上线（上线验真起）的采购单可以发起质量扣款")
		}
		in.Reason = strings.TrimSpace(in.Reason)
		if in.Reason == "" || len([]rune(in.Reason)) > 1000 {
			return httpx.BadRequest("reason 必填（低于计算值时写明原因），最多 1000 字")
		}
		if strings.TrimSpace(in.Evidence.Text) == "" && len(in.Evidence.Files) == 0 {
			return httpx.BadRequest("请附证据（evidence.text 或 evidence.files）")
		}
		if len(in.Evidence.Files) > 20 || len([]rune(in.Evidence.Text)) > 5000 {
			return httpx.BadRequest("证据最多 20 个文件、5000 字")
		}
		if in.Evidence.Files == nil {
			in.Evidence.Files = []string{}
		}
		rule, c, amount, err := in.resolve(ctx, tx, p, now)
		if err != nil {
			return err
		}
		if rule == enum.PODedSubstitution || rule == enum.PODedAvailability {
			// 掉包是认定时段采购成本全额扣回、可用率按认定时段采购成本的比例扣，同一段成本不能扣两次：
			// 与本单已有的同类扣款单（含系统生成 / 起草的，驳回、撤销的除外）时段不能重叠
			if until, err := ruleCovered(ctx, tx, p.ID, rule, c.PeriodFrom, c.PeriodTo); err != nil {
				return err
			} else if until != nil {
				return httpx.Conflict(fmt.Sprintf("认定时段与本单已有的%s扣款单重叠（已覆盖到 %s），请从之后开始",
					map[int16]string{enum.PODedSubstitution: "掉包", enum.PODedAvailability: "可用率"}[rule], until.In(clock.Shanghai).Format("2006-01-02 15:04")))
			}
		}
		did, err := insertDeduction(ctx, tx, p, rule, c, amount, in.Reason, in.Evidence, st.ID, nil, now)
		if err != nil {
			return err
		}
		d, err := GetDeduction(ctx, tx, did, true)
		if err != nil {
			return err
		}
		if approval.OneStep(ctx, tx) {
			if err := s.oneStepDeduction(ctx, tx, p, d, st.ID, now); err != nil {
				return err
			}
			if d, err = GetDeduction(ctx, tx, did, false); err != nil {
				return err
			}
		}
		out, err = dedDTO(ctx, tx, d, true, true)
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "po_deduction.create", ObjectType: "po_deduction", ObjectID: out.ID,
			After: map[string]any{"po_id": out.PurchaseOrderID, "rule": out.Rule, "amount_micros": amount, "calc_amount_micros": c.Amount,
				"period_from": c.PeriodFrom, "period_to": c.PeriodTo}})
	})
	if err != nil {
		return mapErr(err)
	}
	httpx.OK(w, out)
	return nil
}

// ---- 列表、详情 ----

// GET /api/admin/po-deductions?status=&po_id=&supplier_id=&todo=review|approve|appealed|recovery&page=&page_size=
func (s *Service) handleDeductionList(w http.ResponseWriter, r *http.Request) error {
	return s.listDeductions(w, r, 0)
}

func (s *Service) listDeductions(w http.ResponseWriter, r *http.Request, supplier int64) error {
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
		add("appeal_deadline IS NOT NULL AND status <> ?", enum.PODedPendingReview) // 复核通过、发给供应商之后才可见（通知时写申辩期限）
	}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParsePODeductionStatus(v)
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
	if admin {
		switch q.Get("todo") {
		case "":
		case "review":
			add("status = ?", enum.PODedPendingReview)
		case "approve":
			add("status = ?", enum.PODedPendingSuper)
		case "decide": // 单管理员模式：待复核与待超管审批合并为一个队列
			add(fmt.Sprintf("status IN (?, %d)", enum.PODedPendingSuper), enum.PODedPendingReview)
		case "appealed":
			add("status = ?", enum.PODedAppealed)
		case "recovery":
			add("status = ? AND recovered < to_receivable", enum.PODedEffective)
		case "overdue": // 已逾期、未收回
			add("status = ? AND recovered < to_receivable AND overdue_at IS NOT NULL", enum.PODedEffective)
		case "expired": // 申辩期满未申辩、还没生效（自动生效开关关着时由财务点生效）
			add("status = ?", enum.PODedNotified)
			add("appeal_deadline < ?", s.now())
		default:
			return httpx.BadRequest("todo 取 review、approve、appealed、recovery、overdue、expired")
		}
		if q.Get("for_me") == "1" {
			st, err := staffOf(r)
			if err != nil {
				return err
			}
			if st.Role != enum.RoleSuper && (st.Role != enum.RoleFinance || q.Get("todo") == "approve") {
				conds = append(conds, "false")
			}
			add("created_by IS DISTINCT FROM ?", st.ID)
			if q.Get("todo") == "approve" {
				add("reviewed_by IS DISTINCT FROM ?", st.ID)
			}
		}
	}
	where := strings.Join(conds, " AND ")
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM po_deductions WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+dedCols+` FROM po_deductions WHERE `+where+
		fmt.Sprintf(` ORDER BY updated_at DESC, id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	var list []*Deduction
	for rows.Next() {
		d, err := scanDeduction(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := make([]DeductionDTO, 0, len(list))
	for _, d := range list {
		o, err := dedDTO(ctx, s.d.DB, d, admin, false)
		if err != nil {
			return err
		}
		out = append(out, o)
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

// GET /api/admin/po-deductions/{id}
func (s *Service) handleDeductionGet(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.PODeduction)
	if err != nil {
		return err
	}
	d, err := GetDeduction(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	o, err := dedDTO(r.Context(), s.d.DB, d, true, true)
	if err != nil {
		return err
	}
	httpx.OK(w, o)
	return nil
}

// mutateDeduction 是扣款单写操作的骨架：先锁采购单再锁扣款单（与入账、付款同序）→ fn → 审计 → 返回扣款单详情。
func (s *Service) mutateDeduction(w http.ResponseWriter, r *http.Request, admin bool, action string,
	fn func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error) error {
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
	id, err := httpx.PathID(r, "id", ids.PODeduction)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out DeductionDTO
	var models []string
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		d0, err := GetDeduction(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !admin && (d0.SupplierID != actor || d0.AppealDeadline == nil) {
			return httpx.NotFound("扣款单不存在")
		}
		// 先拿供应商级的追偿锁，再锁采购单（与逾期任务同序）
		if err := lockSupplierRecovery(ctx, tx, d0.SupplierID); err != nil {
			return err
		}
		p, err := GetPO(ctx, tx, d0.POID, true)
		if err != nil {
			return err
		}
		d, err := GetDeduction(ctx, tx, id, true)
		if err != nil {
			return err
		}
		before := map[string]any{"status": enum.PODeductionStatus(d.Status), "amount_micros": d.Amount}
		if err := fn(ctx, tx, p, d, actor, role, s.now()); err != nil {
			return err
		}
		d, err = GetDeduction(ctx, tx, id, false)
		if err != nil {
			return err
		}
		out, err = dedDTO(ctx, tx, d, admin, true)
		if err != nil {
			return err
		}
		items, _ := Items(ctx, tx, p.ID)
		for _, it := range items {
			models = append(models, it.ModelCode)
		}
		ae := audit.Entry{Action: action, ObjectType: "po_deduction", ObjectID: ids.Format(ids.PODeduction, id), Before: before,
			After: map[string]any{"status": out.Status, "amount_micros": out.Amount, "from_prepay_micros": out.FromPrepay,
				"from_payable_micros": out.FromPayable, "to_receivable_micros": out.ToReceivable, "recovered_micros": out.Recovered}}
		return audit.Write(ctx, tx, ae)
	})
	if err != nil {
		return mapErr(err)
	}
	listingsync.RefreshMarket(ctx, s.d, models...)
	httpx.OK(w, out)
	return nil
}

// ---- 复核、审批 ----

// POST /api/admin/po-deductions/{id}/review（财务复核；approve=false 驳回）
func (s *Service) handleDeductionReview(w http.ResponseWriter, r *http.Request) error {
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	th := settingInt(r.Context(), s.d.Settings, "po_deduction_super_threshold", 50_000_000_000)
	days := settingInt(r.Context(), s.d.Settings, "po_deduction_appeal_days", 7)
	return s.mutateDeduction(w, r, true, "po_deduction.review", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedPendingReview {
			return httpx.Conflict("只有待财务复核的扣款单可以复核")
		}
		if d.CreatedBy != nil && *d.CreatedBy == actor {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "po_deduction.review", "po_deduction", ids.Format(ids.PODeduction, d.ID)); err != nil {
				return err
			}
		}
		if !req.Approve {
			if strings.TrimSpace(req.Note) == "" {
				return httpx.BadRequest("驳回请写原因")
			}
			if _, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2, reviewed_by = $3, reviewed_at = $4, review_note = $5, version = version + 1 WHERE id = $1`,
				d.ID, enum.PODedRejected, actor, now, req.Note); err != nil {
				return err
			}
			return event(ctx, tx, p.ID, 0, 0, "deduction_rejected", enum.ActorStaff, actor, d.No+"："+req.Note)
		}
		needs := d.Amount > th
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET reviewed_by = $2, reviewed_at = $3, review_note = $4, needs_super = $5, version = version + 1 WHERE id = $1`,
			d.ID, actor, now, nullIfEmpty(req.Note), needs); err != nil {
			return err
		}
		if needs && approval.OneStep(ctx, tx) {
			// 单管理员模式下复核即审批（没有更高一级的人），审批人记同一人
			if _, err := tx.Exec(ctx, `UPDATE po_deductions SET approved_by = $2, approved_at = $3 WHERE id = $1`, d.ID, actor, now); err != nil {
				return err
			}
			if err := approval.RecordOneStep(ctx, tx, "po_deduction.approve", "po_deduction", ids.Format(ids.PODeduction, d.ID)); err != nil {
				return err
			}
			needs = false
		}
		if needs {
			_, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2 WHERE id = $1`, d.ID, enum.PODedPendingSuper)
			if err != nil {
				return err
			}
			return event(ctx, tx, p.ID, 0, 0, "deduction_reviewed", enum.ActorStaff, actor, d.No+" 财务复核通过，待超管审批")
		}
		return notifyDeduction(ctx, tx, p, d, days, now)
	})
}

// oneStepDeduction 是单管理员模式下「发起即决定」：复核人记发起人，超阈值的审批人也记发起人，然后直接通知供应商。
func (s *Service) oneStepDeduction(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, now time.Time) error {
	th := settingInt(ctx, s.d.Settings, "po_deduction_super_threshold", 50_000_000_000)
	needs := d.Amount > th
	var ab, at any
	if needs {
		ab, at = actor, now
	}
	if _, err := tx.Exec(ctx, `UPDATE po_deductions SET reviewed_by = $2, reviewed_at = $3, needs_super = $4, approved_by = $5, approved_at = $6,
		version = version + 1 WHERE id = $1`, d.ID, actor, now, needs, ab, at); err != nil {
		return err
	}
	if err := notifyDeduction(ctx, tx, p, d, settingInt(ctx, s.d.Settings, "po_deduction_appeal_days", 7), now); err != nil {
		return err
	}
	return approval.RecordOneStep(ctx, tx, "po_deduction.review", "po_deduction", ids.Format(ids.PODeduction, d.ID))
}

// POST /api/admin/po-deductions/{id}/approve（超管审批超阈值的扣款单；approve=false 驳回）
func (s *Service) handleDeductionApprove(w http.ResponseWriter, r *http.Request) error {
	var req decideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	days := settingInt(r.Context(), s.d.Settings, "po_deduction_appeal_days", 7)
	return s.mutateDeduction(w, r, true, "po_deduction.approve", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedPendingSuper {
			return httpx.Conflict("只有待超管审批的扣款单可以审批")
		}
		if (d.CreatedBy != nil && *d.CreatedBy == actor) || (d.ReviewedBy != nil && *d.ReviewedBy == actor) {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "审批人不能是发起人或复核人"), "po_deduction.approve", "po_deduction", ids.Format(ids.PODeduction, d.ID)); err != nil {
				return err
			}
		}
		if !req.Approve {
			if strings.TrimSpace(req.Note) == "" {
				return httpx.BadRequest("驳回请写原因")
			}
			if _, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2, approved_by = $3, approved_at = $4, review_note = COALESCE(review_note || '；', '') || $5,
				version = version + 1 WHERE id = $1`, d.ID, enum.PODedRejected, actor, now, req.Note); err != nil {
				return err
			}
			return event(ctx, tx, p.ID, 0, 0, "deduction_rejected", enum.ActorStaff, actor, d.No+"："+req.Note)
		}
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET approved_by = $2, approved_at = $3, version = version + 1 WHERE id = $1`, d.ID, actor, now); err != nil {
			return err
		}
		if strings.TrimSpace(req.Note) != "" {
			if err := event(ctx, tx, p.ID, 0, 0, "approval_note", enum.ActorStaff, actor, d.No+"："+req.Note); err != nil {
				return err
			}
		}
		return notifyDeduction(ctx, tx, p, d, days, now)
	})
}

// notifyDeduction：审批全部通过 → 待供应商回应（申辩期 days 天）并发站内信。
func notifyDeduction(ctx context.Context, q db.Querier, p *PO, d *Deduction, days int64, now time.Time) error {
	dl := now.Add(time.Duration(days) * 24 * time.Hour)
	if _, err := q.Exec(ctx, `UPDATE po_deductions SET status = $2, appeal_deadline = $3 WHERE id = $1`, d.ID, enum.PODedNotified, dl); err != nil {
		return err
	}
	d.Status, d.AppealDeadline = enum.PODedNotified, &dl
	if err := event(ctx, q, p.ID, 0, 0, "deduction_notified", enum.ActorSystem, 0, fmt.Sprintf("%s 已通知供应商，申辩期至 %s", d.No, dl.Format(time.RFC3339))); err != nil {
		return err
	}
	_, err := notify.Send(ctx, q, notify.Message{UserID: p.SupplierID, Kind: notify.KindPODeduction, Title: "平台采购质量扣款通知",
		Body: fmt.Sprintf("采购单 %s 有一笔质量扣款 ¥%s（%s）。如有异议请在 %s 前到卖家中心「平台采购单」申辩，逾期未申辩自动生效。", p.No,
			money.FormatYuan(money.Micros(d.Amount), 2), enum.PODeductionRule(d.Rule).Code(), dl.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")),
		Target: "/sell/po-deductions/" + ids.Format(ids.PODeduction, d.ID)})
	return err
}

// ---- 申辩、确认、裁定、撤销 ----

type appealReq struct {
	Reason string   `json:"reason"`
	Files  []string `json:"files"`
}

// POST /api/console/sell/po-deductions/{id}/appeal（供应商申辩：申辩期内、写理由，可附文件对象键）
func (s *Service) handleSellerDeductionAppeal(w http.ResponseWriter, r *http.Request) error {
	var req appealReq
	if err := httpx.ReadJSON(w, r, &req, 32<<10); err != nil {
		return err
	}
	return s.mutateDeduction(w, r, false, "po_deduction.appeal", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedNotified {
			return httpx.Conflict("该扣款单当前不在申辩期")
		}
		if d.AppealDeadline != nil && now.After(*d.AppealDeadline) {
			return httpx.Conflict("已超过申辩期限")
		}
		req.Reason = strings.TrimSpace(req.Reason)
		if req.Reason == "" || len([]rune(req.Reason)) > 2000 || len(req.Files) > 10 {
			return httpx.BadRequest("申辩理由必填（最多 2000 字），附件最多 10 个")
		}
		files, _ := json.Marshal(nonNil(req.Files))
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2, appeal_reason = $3, appeal_files = $4, appealed_at = $5, version = version + 1 WHERE id = $1`,
			d.ID, enum.PODedAppealed, req.Reason, files, now); err != nil {
			return err
		}
		return event(ctx, tx, p.ID, 0, 0, "deduction_appealed", enum.ActorUser, actor, d.No+" 供应商申辩")
	})
}

// POST /api/console/sell/po-deductions/{id}/accept（供应商确认扣款，立即生效）
func (s *Service) handleSellerDeductionAccept(w http.ResponseWriter, r *http.Request) error {
	return s.mutateDeduction(w, r, false, "po_deduction.accept", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedNotified {
			return httpx.Conflict("该扣款单当前不能确认")
		}
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET accepted = true WHERE id = $1`, d.ID); err != nil {
			return err
		}
		return s.makeEffective(ctx, tx, p, d, "供应商确认", now)
	})
}

type decisionReq struct {
	Decision string `json:"decision"` // uphold 维持 / amend 改金额 / withdraw 撤销
	Amount   *int64 `json:"amount_micros"`
	Note     string `json:"note"`
}

// POST /api/admin/po-deductions/{id}/decide（财务裁定供应商申辩；裁定人 ≠ 发起人）。
// 已通知供应商、还没申辩的扣款单，财务（≠ 发起人）也可以在这里撤销（decision = withdraw）；运营的撤销接口只管自己发起、还没复核的单。
func (s *Service) handleDeductionDecide(w http.ResponseWriter, r *http.Request) error {
	var req decisionReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutateDeduction(w, r, true, "po_deduction.decide", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedAppealed && !(d.Status == enum.PODedNotified && req.Decision == "withdraw") {
			return httpx.Conflict("只有供应商已申辩的扣款单可以裁定（已通知未申辩的只能撤销）")
		}
		if d.CreatedBy != nil && *d.CreatedBy == actor {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "裁定人不能是发起人"), "po_deduction.decide", "po_deduction", ids.Format(ids.PODeduction, d.ID)); err != nil {
				return err
			}
		}
		req.Note = strings.TrimSpace(req.Note)
		if req.Note == "" {
			return httpx.BadRequest("裁定须写依据（note）")
		}
		set := func(st int16) error {
			_, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2, decided_by = $3, decided_at = $4, decision_note = $5, version = version + 1 WHERE id = $1`,
				d.ID, st, actor, now, req.Note)
			return err
		}
		switch req.Decision {
		case "withdraw":
			if err := set(enum.PODedWithdrawn); err != nil {
				return err
			}
			what := " 申辩成立，撤销："
			if d.Status == enum.PODedNotified {
				what = " 财务撤销："
			}
			if err := event(ctx, tx, p.ID, 0, 0, "deduction_withdrawn", enum.ActorStaff, actor, d.No+what+req.Note); err != nil {
				return err
			}
			return notifySupplier2(ctx, tx, p, d, "平台采购扣款已撤销", fmt.Sprintf("采购单 %s 的扣款 %s 经复核撤销：%s", p.No, d.No, req.Note))
		case "amend":
			if req.Amount == nil || *req.Amount <= 0 || *req.Amount >= d.Amount || !money.IsFenMultiple(money.Micros(*req.Amount)) {
				return httpx.BadRequest("改金额须填 amount_micros（精确到分，大于 0、小于原金额）")
			}
			if _, err := tx.Exec(ctx, `UPDATE po_deductions SET amount = $2 WHERE id = $1`, d.ID, *req.Amount); err != nil {
				return err
			}
			d.Amount = *req.Amount
		case "uphold":
		default:
			return httpx.BadRequest("decision 取 uphold、amend、withdraw")
		}
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET decided_by = $2, decided_at = $3, decision_note = $4 WHERE id = $1`, d.ID, actor, now, req.Note); err != nil {
			return err
		}
		return s.makeEffective(ctx, tx, p, d, "申辩裁定："+req.Note, now)
	})
}

// POST /api/admin/po-deductions/{id}/withdraw（运营撤销自己发起、财务还没复核的扣款单）。
// 复核之后（待超管、已通知、已申辩）以及系统自动生成的掉包扣款，运营都不能独自撤销——
// 待复核的由财务驳回、待超管的由超管驳回、已通知 / 已申辩的由财务裁定撤销（≠ 发起人），保持「发起人不能裁定」的职责分离。
func (s *Service) handleDeductionWithdraw(w http.ResponseWriter, r *http.Request) error {
	var req reasonReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutateDeduction(w, r, true, "po_deduction.withdraw", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedPendingReview {
			return httpx.Conflict("财务复核之后的扣款单不能由运营撤销：待超管的由超管驳回，已通知供应商的由财务裁定撤销")
		}
		if d.CreatedBy == nil || *d.CreatedBy != actor {
			return httpx.E(httpx.CodeForbidden, "只能撤销自己发起的扣款单；系统生成的、他人发起的请由财务复核时驳回")
		}
		if strings.TrimSpace(req.Reason) == "" {
			return httpx.BadRequest("请写撤销原因")
		}
		notified := d.Status >= enum.PODedNotified
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2, decision_note = $3, decided_by = $4, decided_at = $5, version = version + 1 WHERE id = $1`,
			d.ID, enum.PODedWithdrawn, req.Reason, actor, now); err != nil {
			return err
		}
		action := "deduction_withdrawn"
		if !notified {
			action = "deduction_discarded" // 通知供应商之前撤销：只在管理端时间线（供应商从没见过这张扣款单）
		}
		if err := event(ctx, tx, p.ID, 0, 0, action, enum.ActorStaff, actor, d.No+"："+req.Reason); err != nil {
			return err
		}
		if notified {
			return notifySupplier2(ctx, tx, p, d, "平台采购扣款已撤销", fmt.Sprintf("采购单 %s 的扣款 %s 已撤销。", p.No, d.No))
		}
		return nil
	})
}

func notifySupplier2(ctx context.Context, q db.Querier, p *PO, d *Deduction, title, body string) error {
	_, err := notify.Send(ctx, q, notify.Message{UserID: p.SupplierID, Kind: notify.KindPODeduction, Title: title, Body: body,
		Target: "/sell/po-deductions/" + ids.Format(ids.PODeduction, d.ID)})
	return err
}

// ---- 生效与分摊 ----

// makeEffective 让扣款单生效：按「预付余额 → 冲抵应付 → 追偿应收」分摊（p、d 已加锁）。
func (s *Service) makeEffective(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, note string, now time.Time) error {
	if d.Status != enum.PODedNotified && d.Status != enum.PODedAppealed {
		return httpx.Conflict("扣款单当前不能生效")
	}
	rest := d.Amount
	var fp, fpay int64
	if p.Prepay() {
		switch p.Status {
		case enum.POGoingLive, enum.POActive, enum.POExhausted:
			// 未用完作废（forfeit）的单子到期时余额整笔作废、不退回平台：从预付余额「扣」等于没扣，跳过这一步。
			// 终止时 forfeit 单也全额退还，所以已终止的照常从预付扣。
			if p.UnusedPolicy != enum.POForfeit {
				fp = min(rest, floorFen(p.PrepayBalance))
			}
		case enum.POSettling, enum.POTerminated:
			fp = min(rest, floorFen(p.PrepayBalance))
		}
	}
	rest -= fp
	if rest > 0 && p.PayableBalance > 0 {
		// 已被占用的应付不冲抵：已建未付的结清批次、还没付款的采购对账单净额（否则已确认 / 已开票的对账单付不出去）
		committed, err := payableReserved(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		fpay = min(rest, floorFen(p.PayableBalance-committed))
		fpay = max(fpay, 0)
	}
	rest -= fpay
	rec := rest
	bal, pay := p.PrepayBalance+fp, p.PayableBalance-fpay
	if fp > 0 {
		if err := ledger(ctx, tx, p.ID, enum.POLedDeductPrepay, fp, 0, bal, p.PayableBalance, "po_deduction", d.ID, 0, d.No+" 质量扣款从预付余额扣"); err != nil {
			return err
		}
	}
	if fpay > 0 {
		if err := ledger(ctx, tx, p.ID, enum.POLedDeductPayable, 0, -fpay, bal, pay, "po_deduction", d.ID, 0, d.No+" 质量扣款冲抵平台应付"); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET recovered = recovered + $2, prepay_balance = $3, payable_deducted = payable_deducted + $4,
		payable_balance = $5, deduction_total = deduction_total + $6, version = version + 1 WHERE id = $1`, p.ID, fp, bal, fpay, pay, d.Amount); err != nil {
		return err
	}
	p.Recovered += fp
	p.PrepayBalance, p.PayableBalance = bal, pay
	p.PayableDeducted += fpay
	p.DeductionTotal += d.Amount
	if _, err := tx.Exec(ctx, `UPDATE po_deductions SET status = $2, effective_at = $3, from_prepay = $4, from_payable = $5, to_receivable = $6,
		version = version + 1 WHERE id = $1`, d.ID, enum.PODedEffective, now, fp, fpay, rec); err != nil {
		return err
	}
	d.Status, d.EffectiveAt, d.FromPrepay, d.FromPayable, d.ToReceivable = enum.PODedEffective, &now, fp, fpay, rec
	if rec > 0 {
		if err := recLedger(ctx, tx, d, enum.PORecReceivable, rec, "po", p.ID, "扣款生效，预付与应付不足部分记追偿应收", 0); err != nil {
			return err
		}
	}
	if fp > 0 && (p.Status == enum.POSettling || p.Status == enum.POTerminated) {
		if err := ensureRefund(ctx, tx, p, now); err != nil { // 结清 / 终止中：退还批次随余额变大
			return err
		}
	}
	if err := event(ctx, tx, p.ID, 0, 0, "deduction_effective", enum.ActorSystem, 0, fmt.Sprintf("%s 生效（%s）：预付 ¥%s、冲抵应付 ¥%s、追偿应收 ¥%s",
		d.No, note, money.FormatYuan(money.Micros(fp), 2), money.FormatYuan(money.Micros(fpay), 2), money.FormatYuan(money.Micros(rec), 2))); err != nil {
		return err
	}
	if err := notifySupplier2(ctx, tx, p, d, "平台采购扣款已生效", fmt.Sprintf("采购单 %s 的扣款 %s ¥%s 已生效：从预付余额扣 ¥%s（需多履约或结清时多退还）、冲抵平台应付 ¥%s、待你支付 ¥%s。",
		p.No, d.No, money.FormatYuan(money.Micros(d.Amount), 2), money.FormatYuan(money.Micros(fp), 2), money.FormatYuan(money.Micros(fpay), 2),
		money.FormatYuan(money.Micros(rec), 2))); err != nil {
		return err
	}
	// 终止建议：掉包 / 降级；或 90 天内生效的故障超时满两次
	switch d.Rule {
	case enum.PODedSubstitution:
		if err := suggestTerminate(ctx, tx, p, "掉包 / 降级扣款 "+d.No+" 已生效", now); err != nil {
			return err
		}
	case enum.PODedResponse:
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = $2 AND status = $3 AND effective_at >= $4`,
			p.ID, enum.PODedResponse, enum.PODedEffective, now.Add(-90*24*time.Hour)).Scan(&n); err != nil {
			return err
		}
		if n >= 2 {
			if err := suggestTerminate(ctx, tx, p, fmt.Sprintf("90 天内故障超时扣款已生效 %d 次", n), now); err != nil {
				return err
			}
		}
	}
	if rec > 0 {
		return syncRecoveryHolds(ctx, tx, p.SupplierID, now)
	}
	return nil
}

// recLedger 追加一条追偿台账并更新扣款单的已收回金额（收回类 amount 传正数，这里记负数）。
func recLedger(ctx context.Context, q db.Querier, d *Deduction, kind int16, amount int64, refType string, refID int64, note string, actor int64) error {
	_, err := recLedgerID(ctx, q, d, kind, amount, refType, refID, note, actor)
	return err
}

// recLedgerID 同 recLedger，返回台账行 ID（保证金抵扣时作 seller_ledgers 的 ref_id）。
func recLedgerID(ctx context.Context, q db.Querier, d *Deduction, kind int16, amount int64, refType string, refID int64, note string, actor int64) (int64, error) {
	if amount <= 0 {
		return 0, fmt.Errorf("procurement: 追偿台账金额必须为正")
	}
	signed := amount
	if kind != enum.PORecReceivable {
		if amount > d.Outstanding() {
			return 0, httpx.Conflict("收回金额超过追偿应收未收回部分")
		}
		signed = -amount
		if _, err := q.Exec(ctx, `UPDATE po_deductions SET recovered = recovered + $2, version = version + 1 WHERE id = $1`, d.ID, amount); err != nil {
			return 0, err
		}
		d.Recovered += amount
	}
	var rt, ri, nt, ac any
	if refType != "" {
		rt, ri = refType, refID
	}
	if note != "" {
		nt = note
	}
	if actor != 0 {
		ac = actor
	}
	id := ids.New()
	_, err := q.Exec(ctx, `INSERT INTO po_recovery_ledger (id, deduction_id, supplier_id, kind, amount, ref_type, ref_id, note, actor_id) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		id, d.ID, d.SupplierID, kind, signed, rt, ri, nt, ac)
	return id, err
}

// ---- 卖家中心 ----

// GET /api/console/sell/po-deductions?status=&po_id=&page=&page_size=（复核通过、发给供应商之后的扣款单）
func (s *Service) handleSellerDeductionList(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	return s.listDeductions(w, r, uid)
}

// GET /api/console/sell/po-deductions/{id}
func (s *Service) handleSellerDeductionGet(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PODeduction)
	if err != nil {
		return err
	}
	d, err := GetDeduction(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	if d.SupplierID != uid || d.AppealDeadline == nil {
		return httpx.NotFound("扣款单不存在")
	}
	o, err := dedDTO(r.Context(), s.d.DB, d, false, true)
	if err != nil {
		return err
	}
	httpx.OK(w, o)
	return nil
}
