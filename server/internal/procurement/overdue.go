package procurement

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/wallet"
)

// 退款逾期从开放市场应结抵扣（方案 5.5）与追偿逾期。
//
//	（1）付款期限：「退还未用预付」批次自生成起 po_refund_pay_days（15 天）内到账（po_payments.deadline_at）；
//	     追偿应收自生效起 po_recovery_pay_days（15 天）内付清（po_deductions.pay_due_at）；到期前 po_overdue_remind_days（3 天）提醒一次。
//	     期限由任务补（生成退还批次、扣款生效、转追偿的路径都不改）：生成后的下一分钟内补上并通知。
//	     补期限时离生成 / 生效已超过 1 小时（上线前的存量、任务停过），期限从补上并通知的这一刻起算——
//	     先通知、再提醒、到期才逾期，不让供应商第一次收到的就是「已逾期」。迁移不回填存量期限。
//	（2）退还批次过期仍待到账（或登记失败）→ convertRefundOverdue：批次取消（金额改为转出额、overdue_deduction_id 回指），
//	     预付余额 − 转出额（台账 16 refund_overdue，采购单 refund_overdue 累计），生成 rule = 6 的扣款单（已生效、全额记追偿应收、
//	     不计入扣款合计、不能申辩、付款期限即当时 = 已逾期）。已登记待复核的批次不算逾期（钱可能已经到了，等复核）。
//	     追偿收回前采购单不关单（tryClose，与同），收回后照现有规则关单、退保证金。
//	（3）追偿逾期（过了 pay_due_at 仍未收回）→ 标 overdue_at 并通知；之后 autoOffset 按「逾期最早的先」自动抵扣，
//	     逾期当时一次、之后每 24 小时一次（auto_offset_at）：① 已暂挂的开放市场收入（holdOffset，按整条消耗，同财务手工的暂挂抵扣）；
//	     ② 该供应商已结束采购单上的履约保证金（depositOffset endedOnly；执行中采购单的保证金不自动动）；扣掉在途的追偿收款登记，不足一分不抵。
//	     未收回的都已有「已登记、待复核」的追偿收款时不标逾期（与退还批次同口径，钱可能已经到了）；
//	     结算申请、转入余额的拦截金额也扣掉待复核的登记（wallet.POOverdueOwed）。复核驳回后下一分钟照常标逾期。
//	     仍不足的记在追偿单上作为欠款：暂挂继续冻结新收入，第二天再抵；有逾期未收回的追偿时，settlement 拒绝新的结算申请、
//	     wallet 拒绝转入余额（两处直接按 po_deductions.overdue_at 查，见 settlement.riskChecks、wallet.precheck）。
//	（4）与追偿暂挂（recovery.go）的关系：暂挂 = 冻结，从追偿生效起就挂、不动钱；逾期抵扣 = 扣走，只从已暂挂的明细里扣，
//	     扣完按剩余未结金额重算暂挂。同一笔收入要么还挂着、要么已被整条消耗（暂挂位清掉），不会既挂着又被扣。
//	     不挪进卖家 debt 科目：debt 会被开放市场对账单的「欠款抵扣」自动扣，而暂挂同时冻结同一笔金额，会两边各扣一次。
//	锁顺序：追偿每项一个事务，先拿供应商级的事务锁（lockSupplierRecovery，财务手工处理扣款单同样先拿），再锁采购单、扣款单；
//	自动抵扣先按 ID 锁齐要动保证金的其他已结束采购单，再锁结算明细、卖家余额——与财务手工保证金抵扣「采购单都在卖家余额之前」一致。

const autoOffsetEvery = 24 * time.Hour

func (s *Service) refundPayDays(ctx context.Context) int64 {
	return min(max(settingInt(ctx, s.d.Settings, "po_refund_pay_days", 15), 1), 90)
}

func (s *Service) recoveryPayDays(ctx context.Context) int64 {
	return min(max(settingInt(ctx, s.d.Settings, "po_recovery_pay_days", 15), 1), 90)
}

func (s *Service) overdueRemindDays(ctx context.Context) int64 {
	return min(max(settingInt(ctx, s.d.Settings, "po_overdue_remind_days", 3), 0), 30)
}

func days(n int64) time.Duration { return time.Duration(n) * 24 * time.Hour }

func bjTime(t time.Time) string { return t.In(clock.Shanghai).Format("2006-01-02 15:04") }

// staleNotice：补期限时离生成 / 生效超过它，期限改从现在起算。任务每分钟跑，正常情况下差不到一分钟。
const staleNotice = time.Hour

// dueFrom 是付款期限：一般是起点 + n 天；起点已过去 staleNotice 以上（存量、任务停过）的从现在起算。
func dueFrom(base, now time.Time, n int64) time.Time {
	if now.Sub(base) > staleNotice {
		return now.Add(days(n))
	}
	return base.Add(days(n))
}

// lockSupplierRecovery 是供应商级的追偿事务锁：逾期任务、财务手工处理扣款单在锁任何采购单之前先拿它，
// 同一供应商的追偿处理串行，避免「本单 → 其他单」的保证金抵扣两边交叉加锁死锁。
func lockSupplierRecovery(ctx context.Context, tx pgx.Tx, supplierID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('po_supplier_recovery:' || ($1::bigint)::text))`, supplierID)
	return err
}

// recoveryReceiptsReviewing 是扣款单上「已登记、待复核」的追偿收款合计（这部分钱可能已经到了，不算逾期）。
func recoveryReceiptsReviewing(ctx context.Context, q db.Querier, deductionID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM po_payments WHERE deduction_id = $1 AND kind = $2 AND status = $3`,
		deductionID, enum.POPayRecovery, enum.POPayPendingReview).Scan(&v)
	return v, err
}

// runOverdue 是 RunMonitor 的部分（每项一个事务，单项失败只记日志）。
func (s *Service) runOverdue(ctx context.Context, res *MonitorResult, now time.Time) error {
	var firstErr error
	keep := func(err error, what string, id int64) {
		if err == nil {
			return
		}
		s.log().Error("procurement.monitor: "+what, "id", id, "err", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	payDays, recDays, remind := s.refundPayDays(ctx), s.recoveryPayDays(ctx), s.overdueRemindDays(ctx)
	// 1. 退还未用预付批次：补期限、到期前提醒、逾期转追偿
	rows, err := s.d.DB.Query(ctx, `SELECT id, po_id FROM po_payments WHERE kind = $1 AND status IN ($2, $3)
		AND (deadline_at IS NULL OR deadline_at < $4 OR ($5 > 0 AND reminded_at IS NULL AND deadline_at - make_interval(days => $5::int) <= $4))
		ORDER BY id`, enum.POPayRefund, enum.POPayDue, enum.POPayFailed, now, remind)
	if err != nil {
		return err
	}
	type pair struct{ id, po int64 }
	scan := func(r pgx.CollectableRow) (pair, error) {
		var x pair
		return x, r.Scan(&x.id, &x.po)
	}
	refunds, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return err
	}
	for _, x := range refunds {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			p, err := GetPO(ctx, tx, x.po, true)
			if err != nil {
				return err
			}
			pay, err := GetPayment(ctx, tx, x.id, true)
			if err != nil {
				return err
			}
			if pay.Kind != enum.POPayRefund || (pay.Status != enum.POPayDue && pay.Status != enum.POPayFailed) {
				return nil
			}
			switch {
			case pay.DeadlineAt == nil:
				dl := dueFrom(pay.CreatedAt, now, payDays)
				if _, err := tx.Exec(ctx, `UPDATE po_payments SET deadline_at = $2 WHERE id = $1`, pay.ID, dl); err != nil {
					return err
				}
				if err := event(ctx, tx, p.ID, 0, 0, "refund_deadline", enum.ActorSystem, 0,
					fmt.Sprintf("退还未用预付 ¥%s 的到账期限 %s", money.FormatYuan(money.Micros(pay.Amount), 2), bjTime(dl))); err != nil {
					return err
				}
				return notifySupplier(ctx, tx, p, "请按期退还平台采购未用预付",
					fmt.Sprintf("采购单 %s 有未用预付 ¥%s 需要退还，请在 %s 前付到平台对公账户。逾期未到账的，平台会转为追偿，从你的开放市场待结算收入和已结束采购单的保证金里抵扣，结清前不能发起结算申请、不能转入余额。",
						p.No, money.FormatYuan(money.Micros(pay.Amount), 2), bjTime(dl)))
			case now.After(*pay.DeadlineAt):
				if err := convertRefundOverdue(ctx, tx, p, pay, now); err != nil {
					return err
				}
				res.RefundsOverdue++
			default:
				var reminded bool
				if err := tx.QueryRow(ctx, `SELECT reminded_at IS NOT NULL FROM po_payments WHERE id = $1`, pay.ID).Scan(&reminded); err != nil {
					return err
				}
				if reminded || remind == 0 || now.Before(pay.DeadlineAt.Add(-days(remind))) {
					return nil
				}
				if _, err := tx.Exec(ctx, `UPDATE po_payments SET reminded_at = $2 WHERE id = $1`, pay.ID, now); err != nil {
					return err
				}
				res.OverdueReminders++
				return notifySupplier(ctx, tx, p, "平台采购未用预付即将到期",
					fmt.Sprintf("采购单 %s 的未用预付 ¥%s 请在 %s 前退还到平台对公账户；逾期将转为追偿并从开放市场收入抵扣。",
						p.No, money.FormatYuan(money.Micros(pay.Amount), 2), bjTime(*pay.DeadlineAt)))
			}
			return nil
		})
		keep(err, "退还批次逾期处理失败", x.id)
	}
	// 2. 追偿应收：补期限、到期前提醒、标逾期、逾期自动抵扣（逾期最早的先）
	rows, err = s.d.DB.Query(ctx, `SELECT id, po_id, supplier_id FROM po_deductions WHERE status = $1 AND recovered < to_receivable AND (
		    pay_due_at IS NULL
		 OR (overdue_at IS NULL AND (pay_due_at < $2 OR ($3 > 0 AND reminded_at IS NULL AND pay_due_at - make_interval(days => $3::int) <= $2)))
		 OR (overdue_at IS NOT NULL AND (auto_offset_at IS NULL OR auto_offset_at <= $4)))
		ORDER BY COALESCE(pay_due_at, effective_at), id`, enum.PODedEffective, now, remind, now.Add(-autoOffsetEvery))
	if err != nil {
		return err
	}
	type triple struct{ id, po, supplier int64 }
	deds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (triple, error) {
		var x triple
		return x, r.Scan(&x.id, &x.po, &x.supplier)
	})
	if err != nil {
		return err
	}
	for _, x := range deds {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			if err := lockSupplierRecovery(ctx, tx, x.supplier); err != nil {
				return err
			}
			p, err := GetPO(ctx, tx, x.po, true)
			if err != nil {
				return err
			}
			d, err := GetDeduction(ctx, tx, x.id, true)
			if err != nil {
				return err
			}
			if d.Status != enum.PODedEffective || d.Outstanding() <= 0 {
				return nil
			}
			return s.overdueOne(ctx, tx, p, d, recDays, remind, res, now)
		})
		keep(err, "追偿逾期处理失败", x.id)
	}
	return firstErr
}

// overdueOne 处理一张有未收回追偿的已生效扣款单（p、d 已加锁）。
func (s *Service) overdueOne(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, recDays, remind int64, res *MonitorResult, now time.Time) error {
	if d.PayDueAt == nil {
		base := d.CreatedAt
		if d.EffectiveAt != nil {
			base = *d.EffectiveAt
		}
		due := dueFrom(base, now, recDays)
		if _, err := tx.Exec(ctx, `UPDATE po_deductions SET pay_due_at = $2 WHERE id = $1`, d.ID, due); err != nil {
			return err
		}
		d.PayDueAt = &due
		if err := notifySupplier2(ctx, tx, p, d, "平台采购追偿付款期限",
			fmt.Sprintf("扣款单 %s 待你支付 ¥%s，请在 %s 前付到平台对公账户。逾期未付的，平台会从你的开放市场待结算收入和已结束采购单的保证金里抵扣，结清前不能发起结算申请、不能转入余额。",
				d.No, money.FormatYuan(money.Micros(d.Outstanding()), 2), bjTime(due))); err != nil {
			return err
		}
	}
	if d.OverdueAt == nil {
		if !now.After(*d.PayDueAt) {
			var reminded bool
			if err := tx.QueryRow(ctx, `SELECT reminded_at IS NOT NULL FROM po_deductions WHERE id = $1`, d.ID).Scan(&reminded); err != nil {
				return err
			}
			if reminded || remind == 0 || now.Before(d.PayDueAt.Add(-days(remind))) {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE po_deductions SET reminded_at = $2 WHERE id = $1`, d.ID, now); err != nil {
				return err
			}
			res.OverdueReminders++
			return notifySupplier2(ctx, tx, p, d, "平台采购追偿即将到期",
				fmt.Sprintf("扣款单 %s 待你支付的 ¥%s 请在 %s 前付清；逾期将从开放市场收入抵扣。", d.No, money.FormatYuan(money.Micros(d.Outstanding()), 2), bjTime(*d.PayDueAt)))
		}
		// 未收回的都已有待复核的收款登记：先等复核，不标逾期
		reviewing, err := recoveryReceiptsReviewing(ctx, tx, d.ID)
		if err != nil {
			return err
		}
		if d.Outstanding()-reviewing <= 0 {
			return nil
		}
		if err := markOverdue(ctx, tx, p, d, now); err != nil {
			return err
		}
		res.RecoveriesOverdue++
	}
	var last *time.Time
	if err := tx.QueryRow(ctx, `SELECT auto_offset_at FROM po_deductions WHERE id = $1`, d.ID).Scan(&last); err != nil {
		return err
	}
	if last != nil && now.Sub(*last) < autoOffsetEvery {
		return nil
	}
	got, err := autoOffset(ctx, tx, p, d, now)
	if err != nil {
		return err
	}
	if got > 0 {
		res.AutoOffsets++
	}
	return nil
}

// markOverdue：追偿过了付款期限仍有未收回 → 标逾期、写时间线与审计、通知供应商（d 已加锁）。
func markOverdue(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE po_deductions SET overdue_at = $2, version = version + 1 WHERE id = $1`, d.ID, now); err != nil {
		return err
	}
	d.OverdueAt = &now
	owed := money.FormatYuan(money.Micros(d.Outstanding()), 2)
	if err := event(ctx, tx, p.ID, 0, 0, "recovery_overdue", enum.ActorSystem, 0,
		fmt.Sprintf("%s 追偿 ¥%s 已过付款期限 %s，开始从开放市场收入与已结束采购单的保证金自动抵扣", d.No, owed, bjTime(*d.PayDueAt))); err != nil {
		return err
	}
	if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "po_deduction.overdue", ObjectType: "po_deduction",
		ObjectID: ids.Format(ids.PODeduction, d.ID), After: map[string]any{"outstanding_micros": d.Outstanding(), "pay_due_at": d.PayDueAt}}); err != nil {
		return err
	}
	return notifySupplier2(ctx, tx, p, d, "平台采购追偿已逾期",
		fmt.Sprintf("扣款单 %s 待你支付的 ¥%s 已过付款期限 %s。平台将从你的开放市场待结算收入和已结束采购单的保证金里自动抵扣，"+
			"结清前不能发起新的结算申请、不能把卖出收入转入余额。", d.No, owed, bjTime(*d.PayDueAt)))
}

// autoOffset：逾期自动抵扣一次（d 已加锁、已逾期）。返回实际抵扣额；不管抵没抵到都记 auto_offset_at（24 小时后再试）。
func autoOffset(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, now time.Time) (int64, error) {
	if _, err := tx.Exec(ctx, `UPDATE po_deductions SET auto_offset_at = $2 WHERE id = $1`, d.ID, now); err != nil {
		return 0, err
	}
	open, err := recoveryReceiptsOpen(ctx, tx, d.ID)
	if err != nil {
		return 0, err
	}
	want := floorFen(d.Outstanding() - open)
	if want <= 0 {
		return 0, nil
	}
	const note = "逾期自动抵扣"
	// 先按 ID 锁齐可能要动保证金的其他已结束采购单，再由暂挂抵扣锁卖家余额
	if _, err := tx.Exec(ctx, `SELECT id FROM purchase_orders WHERE supplier_id = $1 AND id <> $2 AND deposit_received - deposit_used - deposit_refunded > 0
		AND status IN ($3, $4, $5, $6) ORDER BY id FOR UPDATE`, d.SupplierID, p.ID, enum.POSettling, enum.POTerminated, enum.POClosed, enum.POCanceled); err != nil {
		return 0, err
	}
	// 上线前暂挂抵扣的人工核对清单已一次性清理（迁移 20261202000601），不再拦暂挂收入抵扣
	h, err := holdOffset(ctx, tx, p, d, want, false, true, 0, note, now)
	if err != nil {
		return 0, err
	}
	var dep int64
	if rest := floorFen(want - h); rest > 0 {
		if dep, err = depositOffset(ctx, tx, p, d, rest, false, true, 0, note, now); err != nil {
			return 0, err
		}
	}
	got := h + dep
	if got == 0 {
		return 0, nil
	}
	left := d.Outstanding()
	if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "po_deduction.auto_offset", ObjectType: "po_deduction",
		ObjectID: ids.Format(ids.PODeduction, d.ID), After: map[string]any{"hold_offset_micros": h, "deposit_micros": dep, "outstanding_micros": left}}); err != nil {
		return 0, err
	}
	body := fmt.Sprintf("扣款单 %s 已逾期，平台已自动抵扣 ¥%s（开放市场待结算收入 ¥%s、已结束采购单的保证金 ¥%s）。",
		d.No, money.FormatYuan(money.Micros(got), 2), money.FormatYuan(money.Micros(h), 2), money.FormatYuan(money.Micros(dep), 2))
	if left > 0 {
		body += fmt.Sprintf("还欠 ¥%s：新进来的开放市场收入会先冻结、每天再抵一次；结清前不能发起结算申请、不能转入余额。", money.FormatYuan(money.Micros(left), 2))
	} else {
		body += "已全部结清，结算与转入余额的限制随之解除。"
	}
	return got, notifySupplier2(ctx, tx, p, d, "平台采购逾期款已自动抵扣", body)
}

// convertRefundOverdue：退还批次过了到账期限仍未到账 → 取消批次、把这笔未用预付转成追偿应收（p、x 已加锁）。
func convertRefundOverdue(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, now time.Time) error {
	amt := min(x.Amount, floorFen(p.PrepayBalance))
	if amt <= 0 {
		// 期间在途调用或扣款把余额用到不足一分：没有可转的，批次取消，剩下的尾差随关单抹零
		if _, err := tx.Exec(ctx, `UPDATE po_payments SET status = $2, note = COALESCE(note || '；', '') || '到账期限已过，预付余额已不足一分，批次取消' WHERE id = $1`,
			x.ID, enum.POPayCanceled); err != nil {
			return err
		}
		_, err := tryClose(ctx, tx, p, now)
		return err
	}
	id := ids.New()
	no := ids.NewNo("DD")
	to := now
	if !to.After(x.CreatedAt) {
		to = x.CreatedAt.Add(time.Second)
	}
	basis, _ := json.Marshal(map[string]any{"payment_id": ids.Format(ids.POPayment, x.ID), "batch_no": x.BatchNo, "deadline_at": x.DeadlineAt,
		"batch_amount_micros": x.Amount, "prepay_balance_micros": p.PrepayBalance, "converted_micros": amt})
	reason := fmt.Sprintf("退还未用预付第 %d 批 ¥%s 的到账期限 %s 已过仍未到账，转为追偿应收", x.BatchNo, money.FormatYuan(money.Micros(amt), 2), bjTime(*x.DeadlineAt))
	if _, err := tx.Exec(ctx, `INSERT INTO po_deductions (id, deduction_no, po_id, supplier_id, rule, status, auto, period_from, period_to, basis, evidence,
		calc_amount, amount, reason, appeal_deadline, effective_at, accepted, to_receivable, refund_payment_id, pay_due_at, overdue_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8, $9, '{}', $10, $10, $11, $12, $12, true, $10, $13, $12, $12, $12)`,
		id, no, p.ID, p.SupplierID, enum.PODedRefundOverdue, enum.PODedEffective, x.CreatedAt, to, basis, amt, reason, now, x.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE po_payments SET status = $2, amount = $3, overdue_deduction_id = $4,
		note = COALESCE(note || '；', '') || $5 WHERE id = $1`, x.ID, enum.POPayCanceled, amt, id, "逾期未到账，已转追偿 "+no); err != nil {
		return err
	}
	bal := p.PrepayBalance - amt
	if err := ledger(ctx, tx, p.ID, enum.POLedRefundOverdue, -amt, 0, bal, p.PayableBalance, "po_payment", x.ID, 0,
		fmt.Sprintf("退还未用预付逾期未到账，¥%s 转为追偿应收（扣款单 %s）", money.FormatYuan(money.Micros(amt), 2), no)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET prepay_balance = $2, refund_overdue = refund_overdue + $3, version = version + 1 WHERE id = $1`,
		p.ID, bal, amt); err != nil {
		return err
	}
	p.PrepayBalance = bal
	d, err := GetDeduction(ctx, tx, id, true)
	if err != nil {
		return err
	}
	if err := recLedger(ctx, tx, d, enum.PORecReceivable, amt, "po_payment", x.ID, "退还未用预付逾期，转为追偿应收", 0); err != nil {
		return err
	}
	if err := event(ctx, tx, p.ID, 0, 0, "refund_overdue", enum.ActorSystem, 0,
		fmt.Sprintf("退还未用预付 ¥%s 过了到账期限 %s 仍未到账，转为追偿应收（扣款单 %s）", money.FormatYuan(money.Micros(amt), 2), bjTime(*x.DeadlineAt), no)); err != nil {
		return err
	}
	if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "po_payment.refund_overdue", ObjectType: "po_payment",
		ObjectID: ids.Format(ids.POPayment, x.ID), Before: map[string]any{"status": enum.POPaymentStatus(x.Status), "amount_micros": x.Amount},
		After: map[string]any{"status": enum.POPaymentStatus(enum.POPayCanceled), "amount_micros": amt, "deduction_id": ids.Format(ids.PODeduction, id)}}); err != nil {
		return err
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPODeduction, Title: "平台采购未用预付逾期，已转追偿",
		Body: fmt.Sprintf("采购单 %s 的未用预付 ¥%s 过了到账期限 %s 仍未到账，已转为追偿（扣款单 %s）。平台将从你的开放市场待结算收入和已结束采购单的保证金里自动抵扣，"+
			"结清前不能发起新的结算申请、不能把卖出收入转入余额；你也可以直接付款，财务登记后同样结清。", p.No, money.FormatYuan(money.Micros(amt), 2), bjTime(*x.DeadlineAt), no),
		Target: "/sell/po-deductions/" + ids.Format(ids.PODeduction, id)}); err != nil {
		return err
	}
	return syncRecoveryHolds(ctx, tx, p.SupplierID, now)
}

// OverdueSummary 是供应商的逾期款概况（卖家中心顶部提示、管理端对账单提示用）。
type OverdueSummary struct {
	Outstanding int64      `json:"outstanding_micros"` // 未结追偿应收合计（含未逾期的）
	Overdue     int64      `json:"overdue_micros"`     // 其中已逾期的
	Deductions  int64      `json:"overdue_deductions"` // 已逾期、未收回的扣款单数
	Blocked     bool       `json:"settlement_blocked"` // 有逾期未收回：不能发起结算申请、不能转入余额
	Held        int64      `json:"held_micros"`        // 被追偿暂挂的开放市场收入
	NextDue     *time.Time `json:"next_due_at"`        // 未逾期的最近一个付款期限
	RefundsDue  int64      `json:"refunds_due_micros"` // 待退还的未用预付（未逾期）
}

func overdueSummary(ctx context.Context, q db.Querier, uid int64) (OverdueSummary, error) {
	var o OverdueSummary
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(to_receivable - recovered), 0),
		COALESCE(sum(to_receivable - recovered) FILTER (WHERE overdue_at IS NOT NULL), 0),
		count(*) FILTER (WHERE overdue_at IS NOT NULL),
		min(pay_due_at) FILTER (WHERE overdue_at IS NULL)
		FROM po_deductions WHERE supplier_id = $1 AND status = $2 AND recovered < to_receivable`, uid, enum.PODedEffective).
		Scan(&o.Outstanding, &o.Overdue, &o.Deductions, &o.NextDue)
	if err != nil {
		return o, err
	}
	// 拦截与 settlement、wallet 同一口径：逾期未收回、扣掉待复核的收款登记
	owed, err := wallet.POOverdueOwed(ctx, q, uid)
	if err != nil {
		return o, err
	}
	o.Blocked = owed > 0
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(seller_income), 0) FROM settlement_entries WHERE seller_id = $1 AND (hold_flags & $2) <> 0 AND status <> $3`,
		uid, enum.HoldPORecovery, enum.EntryReversed).Scan(&o.Held); err != nil {
		return o, err
	}
	err = q.QueryRow(ctx, `SELECT COALESCE(sum(x.amount), 0) FROM po_payments x JOIN purchase_orders p ON p.id = x.po_id
		WHERE p.supplier_id = $1 AND x.kind = $2 AND x.status IN ($3, $4)`, uid, enum.POPayRefund, enum.POPayDue, enum.POPayFailed).Scan(&o.RefundsDue)
	return o, err
}

// GET /api/console/sell/po-recovery：供应商自己的逾期款概况
func (s *Service) handleSellerRecovery(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	o, err := overdueSummary(r.Context(), s.d.DB, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, o)
	return nil
}

// overdueInvariants 检查逾期退款与追偿状态：
//
//	a. refund_overdue = −台账 16 之和 = 本单 rule 6 已生效扣款单金额之和；
//	b. 每张 rule 6 单指向本单一个已取消的退还批次、金额相等、批次回指它；批次的 overdue_deduction_id 都指向回指它的扣款单；
//	c. overdue_at 非空必须有 pay_due_at 且不早于它；
//	d. 每条暂挂抵扣台账指向供应商自己的一条负数调整明细、扣出额 ≥ 抵扣额、同一明细不被两条台账引用；记了消耗明细的，
//	   消耗明细合计 = 扣出额（余额以带暂挂的正数明细补回；列入上线前人工核对清单的台账不比）；
//	   消耗掉的明细不能再带追偿暂挂、不能回到待结算（不会既挂着又被扣；别的暂挂挂上它也不动钱，见 settlement.AddHold）。
func (s *Service) overdueInvariants(ctx context.Context, poID int64) ([]string, error) {
	var col, led, ded, badRef, badFlag, badHold int64
	err := s.d.DB.QueryRow(ctx, `SELECT p.refund_overdue,
		COALESCE((SELECT -sum(amount) FROM po_ledger WHERE po_id = $1 AND kind = $2), 0),
		COALESCE((SELECT sum(amount) FROM po_deductions WHERE po_id = $1 AND rule = $3 AND status = $4), 0),
		(SELECT count(*) FROM po_deductions d WHERE d.po_id = $1 AND d.rule = $3 AND (d.status <> $4 OR d.amount <> d.to_receivable OR NOT EXISTS (
		    SELECT 1 FROM po_payments x WHERE x.id = d.refund_payment_id AND x.po_id = d.po_id AND x.kind = $5 AND x.status = $6
		      AND x.amount = d.amount AND x.overdue_deduction_id = d.id)))
		  + (SELECT count(*) FROM po_payments x WHERE x.po_id = $1 AND x.overdue_deduction_id IS NOT NULL
		      AND NOT EXISTS (SELECT 1 FROM po_deductions d WHERE d.id = x.overdue_deduction_id AND d.refund_payment_id = x.id)),
		(SELECT count(*) FROM po_deductions WHERE po_id = $1 AND overdue_at IS NOT NULL AND (pay_due_at IS NULL OR overdue_at < pay_due_at)),
		(SELECT count(*) FROM po_recovery_ledger r JOIN po_deductions d ON d.id = r.deduction_id WHERE d.po_id = $1 AND r.kind = $7 AND (
		    r.ref_type IS DISTINCT FROM 'settlement_entry'
		 OR NOT EXISTS (SELECT 1 FROM settlement_entries e WHERE e.id = r.ref_id AND e.seller_id = d.supplier_id AND e.type = $8 AND -e.seller_income >= -r.amount)
		 OR (SELECT count(*) FROM po_recovery_ledger r2 WHERE r2.kind = $7 AND r2.ref_type = 'settlement_entry' AND r2.ref_id = r.ref_id) > 1
		 OR (EXISTS (SELECT 1 FROM po_hold_consumed c WHERE c.recovery_ledger_id = r.id)
		     AND NOT EXISTS (SELECT 1 FROM po_hold_consumed_review v WHERE v.recovery_ledger_id = r.id)
		     AND (SELECT sum(c.amount) FROM po_hold_consumed c WHERE c.recovery_ledger_id = r.id)
		         <> -(SELECT e.seller_income FROM settlement_entries e WHERE e.id = r.ref_id))))
		  + (SELECT count(*) FROM po_hold_consumed c JOIN settlement_entries e ON e.id = c.entry_id JOIN po_deductions d ON d.id = c.deduction_id
		      WHERE d.po_id = $1 AND ((e.hold_flags & $9) <> 0 OR e.released_at IS NULL))
		FROM purchase_orders p WHERE p.id = $1`, poID, enum.POLedRefundOverdue, enum.PODedRefundOverdue, enum.PODedEffective,
		enum.POPayRefund, enum.POPayCanceled, enum.PORecHoldOffset, enum.EntryAdjustment, enum.HoldPORecovery).
		Scan(&col, &led, &ded, &badRef, &badFlag, &badHold)
	if err != nil {
		return nil, err
	}
	var bad []string
	if col != led || led != ded {
		bad = append(bad, "refund_overdue_vs_ledger")
	}
	if badRef > 0 {
		bad = append(bad, fmt.Sprintf("refund_overdue_batch:%d", badRef))
	}
	if badFlag > 0 {
		bad = append(bad, fmt.Sprintf("overdue_flag:%d", badFlag))
	}
	if badHold > 0 {
		bad = append(bad, fmt.Sprintf("hold_offset_entry:%d", badHold))
	}
	return bad, nil
}
