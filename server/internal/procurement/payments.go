package procurement

import (
	"context"
	"fmt"
	"speedtoken/server/internal/bankfile/guard"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 付款登记（方案 5.1、5.3、11）：
//
//	预付批次在供应商签署后生成：全额预付一批（待付款）；分批预付按 tranche_amount 切成若干批，第一批待付款、其余「计划中」，
//	已付预付的消耗（含抵扣应付）达到 tranche_trigger_ppm 时下一批转「待付款」（任务 procurement.monitor）。
//	财务对公转账后登记银行流水号与凭证（或导入网银回单 / 流水由系统按单号 + 金额 + 账号配上直接登记）；
//	单管理员模式下登记即生效；多人模式单笔超过 po_payment_review_threshold 的进「待复核」，由另一位财务（或超管）复核后生效。
//	预付到账：+预付余额（先抵扣应付：穿透、超额）；PAYING → GOING_LIVE；EXHAUSTED → ACTIVE。
//	退还未用预付：到期结清、终止时生成，金额跟随预付余额；到账登记后 −预付余额。
//	应付结清：财务新建（金额 ≤ 应付余额），付款登记后 −应付余额。
//	付错账户、退票：登记失败（写原因），修正后重新登记；不影响已完成的批次。

// Payment 是 po_payments 的一行。
type Payment struct {
	ID           int64
	POID         int64
	BatchNo      int
	Kind         int16
	Amount       int64
	Status       int16
	DueAt        *time.Time
	BankRef      *string
	VoucherKey   *string
	PaidOn       *time.Time
	Note         *string
	FailReason   *string
	RequestedBy  *int64
	ApprovedBy   *int64
	ApprovedAt   *time.Time
	RegisteredBy *int64
	RegisteredAt *time.Time
	ReviewedBy   *int64
	ReviewedAt   *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// 退还未用预付批次的到账期限；逾期转成的追偿扣款单
	DeadlineAt         *time.Time
	OverdueDeductionID *int64
}

const payCols = `id, po_id, batch_no, kind, amount, status, due_at, bank_ref, voucher_key, paid_on, note, fail_reason, requested_by, approved_by,
	approved_at, registered_by, registered_at, reviewed_by, reviewed_at, created_at, updated_at, deadline_at, overdue_deduction_id`

func scanPayment(row scanner) (*Payment, error) {
	var x Payment
	if err := row.Scan(&x.ID, &x.POID, &x.BatchNo, &x.Kind, &x.Amount, &x.Status, &x.DueAt, &x.BankRef, &x.VoucherKey, &x.PaidOn, &x.Note,
		&x.FailReason, &x.RequestedBy, &x.ApprovedBy, &x.ApprovedAt, &x.RegisteredBy, &x.RegisteredAt, &x.ReviewedBy, &x.ReviewedAt,
		&x.CreatedAt, &x.UpdatedAt, &x.DeadlineAt, &x.OverdueDeductionID); err != nil {
		return nil, err
	}
	return &x, nil
}

// GetPayment 读一个付款批次；forUpdate 时加行锁。
func GetPayment(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*Payment, error) {
	sql := `SELECT ` + payCols + ` FROM po_payments WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	x, err := scanPayment(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("付款批次不存在")
	}
	return x, err
}

// Payments 读采购单的全部付款批次。
func Payments(ctx context.Context, q db.Querier, poID int64) ([]*Payment, error) {
	rows, err := q.Query(ctx, `SELECT `+payCols+` FROM po_payments WHERE po_id = $1 ORDER BY kind, batch_no`, poID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Payment{}
	for rows.Next() {
		x, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func insertPayment(ctx context.Context, q db.Querier, poID int64, kind int16, amount int64, status int16, due *time.Time, note string, requestedBy int64) error {
	_, err := insertPaymentID(ctx, q, poID, kind, amount, status, due, note, requestedBy)
	return err
}

// insertPaymentID 同 insertPayment，返回新批次 ID。
func insertPaymentID(ctx context.Context, q db.Querier, poID int64, kind int16, amount int64, status int16, due *time.Time, note string, requestedBy int64) (int64, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT COALESCE(max(batch_no), 0) + 1 FROM po_payments WHERE po_id = $1 AND kind = $2`, poID, kind).Scan(&n); err != nil {
		return 0, err
	}
	var nt, rb any
	if note != "" {
		nt = note
	}
	if requestedBy != 0 {
		rb = requestedBy
	}
	id := ids.New()
	_, err := q.Exec(ctx, `INSERT INTO po_payments (id, po_id, batch_no, kind, amount, status, due_at, note, requested_by) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		id, poID, n, kind, amount, status, due, nt, rb)
	return id, err
}

// createPrepayBatches 在供应商签署后生成预付批次。
func createPrepayBatches(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	if !p.Prepay() || p.PrepayTotal <= 0 {
		return nil
	}
	size := p.PrepayTotal
	if p.Terms == enum.POPrepayTranche && p.TrancheAmount != nil && *p.TrancheAmount < p.PrepayTotal {
		size = *p.TrancheAmount
	}
	left := p.PrepayTotal
	for i := 0; left > 0; i++ {
		amt := min(size, left)
		left -= amt
		st, due := enum.POPayPlanned, (*time.Time)(nil)
		if i == 0 {
			st, due = enum.POPayDue, &now
		}
		note := fmt.Sprintf("第 %d 批预付", i+1)
		if size == p.PrepayTotal {
			note = "全额预付"
		}
		if err := insertPayment(ctx, q, p.ID, enum.POPayPrepay, amt, st, due, note, 0); err != nil {
			return err
		}
	}
	return nil
}

// RegisterInput 是付款登记。
type RegisterInput struct {
	BankRef    string `json:"bank_ref"`
	VoucherKey string `json:"voucher_key"`
	PaidOn     string `json:"paid_on"` // YYYY-MM-DD
	Note       string `json:"note"`
}

// register 登记一笔付款 / 到账（p、x 已加锁）。单管理员模式下立即生效（超阈值的另记 approval.one_step）；多人模式超阈值进待复核。返回是否已生效。
func register(ctx context.Context, q db.Querier, p *PO, x *Payment, staff int64, in RegisterInput, threshold int64, now time.Time) (bool, error) {
	if x.Status != enum.POPayDue && x.Status != enum.POPayFailed {
		return false, httpx.Conflict("只有待付款、登记失败的批次可以登记")
	}
	if x.RequestedBy != nil && x.ApprovedAt == nil {
		return false, httpx.Conflict("追加预付尚未审批")
	}
	in.BankRef, in.VoucherKey = strings.TrimSpace(in.BankRef), strings.TrimSpace(in.VoucherKey)
	if in.BankRef == "" || in.PaidOn == "" {
		return false, httpx.BadRequest("bank_ref、paid_on 必填")
	}
	if len(in.BankRef) > 128 || len(in.VoucherKey) > 256 || len([]rune(in.Note)) > 500 {
		return false, httpx.BadRequest("流水号、凭证或备注过长")
	}
	paidOn, err := time.Parse("2006-01-02", in.PaidOn)
	if err != nil {
		return false, httpx.BadRequest("paid_on 格式为 YYYY-MM-DD")
	}
	if err := checkApplicable(p, x, false); err != nil {
		return false, err
	}
	if err := bankMismatch(ctx, q, x); err != nil {
		return false, err
	}
	if x.Kind == enum.POPayPrepay && depositPending(p) {
		return false, httpx.Conflict(fmt.Sprintf("履约保证金 ¥%s 尚未到账，到账后才能登记预付付款", money.FormatYuan(money.Micros(p.DepositRequired), 2)))
	}
	var vk, nt any
	if in.VoucherKey != "" {
		vk = in.VoucherKey
	}
	if in.Note != "" {
		nt = in.Note
	}
	review := threshold > 0 && x.Amount > threshold
	if review && approval.OneStep(ctx, q) {
		// 登记人就是唯一的员工，复核那一步省掉（登记时的硬校验照旧）
		if err := approval.RecordOneStep(ctx, q, "po_payment.review", "po_payment", ids.Format(ids.POPayment, x.ID)); err != nil {
			return false, err
		}
		review = false
	}
	st := enum.POPayDone
	if review {
		st = enum.POPayPendingReview
	}
	if _, err := q.Exec(ctx, `UPDATE po_payments SET status = $2, bank_ref = $3, voucher_key = $4, paid_on = $5, note = COALESCE($6, note),
		registered_by = $7, registered_at = $8, reviewed_by = NULL, reviewed_at = NULL, fail_reason = NULL WHERE id = $1`,
		x.ID, st, in.BankRef, vk, paidOn, nt, staff, now); err != nil {
		return false, err
	}
	rb := staff
	x.Status, x.RegisteredBy = st, &rb
	if review {
		return false, event(ctx, q, p.ID, 0, 0, "payment_registered", enum.ActorStaff, staff, paymentLabel(x)+"，待复核")
	}
	return true, apply(ctx, q, p, x, now)
}

// checkApplicable 核对付款批次与采购单当前状态是否还能生效。reviewing 为真时是复核一笔已登记（钱已经付了 / 到了）的批次：
//
//	预付：到期或终止前登记、待复核的，到期结清 / 终止后仍可复核生效（钱已付出，记进预付再按余额退还；wind 保留了它）；
//	退还：复核期间余额可能被在途调用抵扣而变化，按实际到账金额生效（多退部分记应付，见 apply），不再要求等于当前余额。
func checkApplicable(p *PO, x *Payment, reviewing bool) error {
	switch x.Kind {
	case enum.POPayPrepay:
		switch p.Status {
		case enum.POPaying, enum.POGoingLive, enum.POActive, enum.POExhausted:
		case enum.POSettling, enum.POTerminated:
			if !reviewing {
				return httpx.Conflict("采购单当前状态不接受预付登记")
			}
		default:
			return httpx.Conflict("采购单当前状态不接受预付登记")
		}
	case enum.POPayRefund:
		if reviewing {
			return nil
		}
		if x.Amount != refundTarget(p) {
			return httpx.Conflict(fmt.Sprintf("退还金额应等于当前预付余额取整到分 ¥%s（余额已变化，任务会自动更新批次金额，请稍后重试）",
				money.FormatYuan(money.Micros(refundTarget(p)), 2)))
		}
	case enum.POPayPayableSettle:
		if x.Amount > p.PayableBalance {
			return httpx.Conflict("结清金额超过当前应付余额")
		}
	case enum.POPayDepositIn:
		switch p.Status {
		case enum.POPaying, enum.POGoingLive, enum.POActive, enum.POExhausted:
		case enum.POSettling, enum.POTerminated, enum.POClosed, enum.POCanceled:
			if !reviewing {
				return httpx.Conflict("采购单已结束，不再收取保证金")
			}
		default:
			return httpx.Conflict("采购单当前状态不收取保证金")
		}
	case enum.POPayDepositRefund:
		if x.Amount > p.DepositHeld() {
			return httpx.Conflict("退还金额超过本单剩余保证金")
		}
	}
	return nil
}

// review 复核一笔待复核的登记（复核人 ≠ 登记人）。approve=false 退回待付款。
func review(ctx context.Context, q db.Querier, p *PO, x *Payment, staff int64, approve bool, note string, now time.Time) error {
	if x.Status != enum.POPayPendingReview {
		return httpx.Conflict("只有待复核的登记可以复核")
	}
	if x.RegisteredBy != nil && *x.RegisteredBy == staff {
		if err := approval.Self(ctx, q, httpx.E(httpx.CodeForbidden, "复核人不能是登记人"), "po_payment.review", "po_payment", ids.Format(ids.POPayment, x.ID)); err != nil {
			return err
		}
	}
	if !approve {
		if strings.TrimSpace(note) == "" {
			return httpx.BadRequest("驳回请写原因")
		}
		// 退回待付款；采购单已到期结清 / 终止的预付批次不会再付，直接取消（否则 DUE 挡住关单，wind 也不会再跑）
		to := enum.POPayDue
		if x.Kind == enum.POPayPrepay && (p.Status == enum.POSettling || p.Status == enum.POTerminated || p.Status == enum.POClosed) {
			to = enum.POPayCanceled
		}
		if _, err := q.Exec(ctx, `UPDATE po_payments SET status = $2, fail_reason = $3 WHERE id = $1`, x.ID, to, nullIfEmpty(note)); err != nil {
			return err
		}
		if err := event(ctx, q, p.ID, 0, 0, "payment_review_rejected", enum.ActorStaff, staff, paymentLabel(x)+"："+note); err != nil {
			return err
		}
		if to == enum.POPayCanceled {
			_, err := tryClose(ctx, q, p, now)
			return err
		}
		return nil
	}
	if err := checkApplicable(p, x, true); err != nil {
		return err
	}
	if err := bankMismatch(ctx, q, x); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE po_payments SET status = $2, reviewed_by = $3, reviewed_at = $4 WHERE id = $1`, x.ID, enum.POPayDone, staff, now); err != nil {
		return err
	}
	x.Status = enum.POPayDone
	if strings.TrimSpace(note) != "" {
		if err := event(ctx, q, p.ID, 0, 0, "approval_note", enum.ActorStaff, staff, paymentLabel(x)+"："+note); err != nil {
			return err
		}
	}
	return apply(ctx, q, p, x, now)
}

// fail 把待付款、待复核的批次标为失败（付错账户、退票）。
func fail(ctx context.Context, q db.Querier, p *PO, x *Payment, staff int64, reason string) error {
	if x.Status != enum.POPayDue && x.Status != enum.POPayPendingReview {
		return httpx.Conflict("只有待付款、待复核的批次可以登记失败")
	}
	if strings.TrimSpace(reason) == "" {
		return httpx.BadRequest("请填写失败原因")
	}
	if _, err := q.Exec(ctx, `UPDATE po_payments SET status = $2, fail_reason = $3 WHERE id = $1`, x.ID, enum.POPayFailed, reason); err != nil {
		return err
	}
	// 移出有效代发批次（重试后可单独重新导出，不用作废整批）
	if err := guard.Release(ctx, q, guard.SourcePOPayment, x.ID, staff); err != nil {
		return err
	}
	return event(ctx, q, p.ID, 0, 0, "payment_failed", enum.ActorStaff, staff, paymentLabel(x)+"："+reason)
}

// bankMismatch：导入的回单显示这一批的收款账号全号或户名与记录不符时，原页面也不能登记已付、复核通过。
// 只有平台付出去的批次（预付、结清应付、退还保证金）会出现在回单里。
func bankMismatch(ctx context.Context, q db.Querier, x *Payment) error {
	why, err := guard.MismatchBlock(ctx, q, guard.SourcePOPayment, x.ID)
	if err != nil {
		return err
	}
	if why != "" {
		return httpx.Conflict(why)
	}
	return nil
}

func paymentLabel(x *Payment) string {
	return fmt.Sprintf("%s 第 %d 批 ¥%s", enum.POPaymentKind(x.Kind).Code(), x.BatchNo, money.FormatYuan(money.Micros(x.Amount), 2))
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// apply 让一笔已完成的付款生效：记台账、改余额、推进状态。
func apply(ctx context.Context, q db.Querier, p *PO, x *Payment, now time.Time) error {
	switch x.Kind {
	case enum.POPayPrepay:
		bal, pay := p.PrepayBalance+x.Amount, p.PayableBalance
		if err := ledger(ctx, q, p.ID, enum.POLedPrepay, x.Amount, 0, bal, pay, "po_payment", x.ID, 0, ""); err != nil {
			return err
		}
		// 先抵扣应付，但已建好、待付 / 待复核 / 登记失败的应付结清批次对应的那部分不抵扣（财务按批次付现金，避免同一笔应付付两次）
		// 还没付款的采购对账单净额同样不抵扣（已确认 / 已开票的对账单要按票面付款）
		committed, err := payableReserved(ctx, q, p.ID)
		if err != nil {
			return err
		}
		off := min(bal, max(pay-committed, 0))
		if off > 0 {
			bal, pay = bal-off, pay-off
			if err := ledger(ctx, q, p.ID, enum.POLedOffset, -off, -off, bal, pay, "po_payment", x.ID, 0, "预付到账先抵扣应付（穿透、超额）"); err != nil {
				return err
			}
		}
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET prepay_paid = prepay_paid + $2, prepay_balance = $3, payable_offset = payable_offset + $4,
			payable_balance = $5, low_balance_alerted_at = CASE WHEN $3 >= low_balance_alert THEN NULL ELSE low_balance_alerted_at END WHERE id = $1`,
			p.ID, x.Amount, bal, off, pay); err != nil {
			return err
		}
		p.PrepayPaid += x.Amount
		p.PrepayBalance, p.PayableBalance = bal, pay
		if err := event(ctx, q, p.ID, 0, 0, "prepay_paid", enum.ActorSystem, 0, paymentLabel(x)); err != nil {
			return err
		}
		if _, err := notify.Send(ctx, q, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOPayment, Title: "已收到平台采购预付",
			Body:   fmt.Sprintf("采购单 %s：平台已登记向你的对公账户付款 ¥%s（流水号 %s）。", p.No, money.FormatYuan(money.Micros(x.Amount), 2), deref(x.BankRef)),
			Target: poTarget(p)}); err != nil {
			return err
		}
		switch p.Status {
		case enum.POPaying:
			if err := moveStatus(ctx, q, p, enum.POGoingLive, "going_live", enum.ActorSystem, 0, "首笔预付已到账", now); err != nil {
				return err
			}
		case enum.POExhausted:
			if bal > 0 {
				return resumeActive(ctx, q, p, "下一批预付到账", now)
			}
			return nil
		case enum.POSettling, enum.POTerminated:
			// 到期 / 终止前登记、之后才复核通过的预付：记进余额后按余额退还（退还批次金额跟着变）
			if err := ensureRefund(ctx, q, p, now); err != nil {
				return err
			}
		default:
			return nil
		}
	case enum.POPayRefund:
		// 复核期间在途调用可能已抵扣掉一部分余额：按余额记退还，多退的部分是平台欠供应商的，记应付（refund_excess，不计采购成本）
		r := min(x.Amount, p.PrepayBalance)
		excess := x.Amount - r
		bal := p.PrepayBalance - r
		if r > 0 {
			if err := ledger(ctx, q, p.ID, enum.POLedRefund, -r, 0, bal, p.PayableBalance, "po_payment", x.ID, 0, ""); err != nil {
				return err
			}
		}
		pay := p.PayableBalance + excess
		if excess > 0 {
			if err := ledger(ctx, q, p.ID, enum.POLedRefundExcess, 0, excess, bal, pay, "po_payment", x.ID, 0,
				fmt.Sprintf("实际退还 ¥%s 超过当前预付余额，多退部分记应付", money.FormatYuan(money.Micros(x.Amount), 2))); err != nil {
				return err
			}
		}
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET refunded = refunded + $2, prepay_balance = $3, payable_total = payable_total + $4,
			payable_balance = $5 WHERE id = $1`, p.ID, r, bal, excess, pay); err != nil {
			return err
		}
		p.Refunded += r
		p.PrepayBalance, p.PayableBalance = bal, pay
		p.PayableTotal += excess
		if err := event(ctx, q, p.ID, 0, 0, "refund_received", enum.ActorSystem, 0, paymentLabel(x)); err != nil {
			return err
		}
	case enum.POPayDepositIn, enum.POPayDepositRefund, enum.POPayRecovery:
		tx, ok := q.(pgx.Tx)
		if !ok {
			return fmt.Errorf("procurement: 保证金、追偿收款要在事务里生效")
		}
		if x.Kind == enum.POPayRecovery {
			return applyRecoveryReceipt(ctx, tx, p, x, now)
		}
		return applyDeposit(ctx, tx, p, x, now)
	case enum.POPayPayableSettle:
		pay := p.PayableBalance - x.Amount
		if err := ledger(ctx, q, p.ID, enum.POLedPayableSettle, 0, -x.Amount, p.PrepayBalance, pay, "po_payment", x.ID, 0, ""); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET payable_settled = payable_settled + $2, payable_balance = $3 WHERE id = $1`, p.ID, x.Amount, pay); err != nil {
			return err
		}
		p.PayableSettled += x.Amount
		p.PayableBalance = pay
		if err := event(ctx, q, p.ID, 0, 0, "payable_settled", enum.ActorSystem, 0, paymentLabel(x)); err != nil {
			return err
		}
		if _, err := notify.Send(ctx, q, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOPayment, Title: "平台采购应付已付款",
			Body: fmt.Sprintf("采购单 %s：平台已登记付款 ¥%s（后付 / 超额部分）。", p.No, money.FormatYuan(money.Micros(x.Amount), 2)), Target: poTarget(p)}); err != nil {
			return err
		}
		if err := markStatementPaid(ctx, q, x, now); err != nil {
			return err
		}
	}
	_, err := tryClose(ctx, q, p, now)
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// dueNextTranche 分批预付：已付预付的消耗达到触发线、没有在途批次时，把下一批计划中的预付转为待付款。返回是否转了。
func dueNextTranche(ctx context.Context, q db.Querier, p *PO, now time.Time) (bool, error) {
	if p.Terms != enum.POPrepayTranche || p.PrepayPaid <= 0 {
		return false, nil
	}
	switch p.Status {
	case enum.POGoingLive, enum.POActive, enum.POExhausted:
	default:
		return false, nil
	}
	used := p.PrepayPaid - p.PrepayBalance // 已抵扣（含抵扣应付）的部分
	if p.Status != enum.POExhausted && used*1_000_000 < p.PrepayPaid*p.TrancheTriggerPPM {
		return false, nil
	}
	var inflight bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5))`,
		p.ID, enum.POPayPrepay, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed).Scan(&inflight); err != nil || inflight {
		return false, err
	}
	tag, err := q.Exec(ctx, `UPDATE po_payments SET status = $3, due_at = $4 WHERE id = (SELECT id FROM po_payments
		WHERE po_id = $1 AND kind = $2 AND status = $5 AND (requested_by IS NULL OR approved_at IS NOT NULL) ORDER BY batch_no LIMIT 1)`,
		p.ID, enum.POPayPrepay, enum.POPayDue, now, enum.POPayPlanned)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	return true, event(ctx, q, p.ID, 0, 0, "tranche_due", enum.ActorSystem, 0, "已付预付消耗达到触发线，下一批转待付款")
}
