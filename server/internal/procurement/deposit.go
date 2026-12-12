package procurement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
	"speedtoken/server/internal/settlement"
)

// 履约保证金（方案 9.2）：
//
//	要求条件（提交审批时算定，写进 deposit_required，随审批、签署成为合同条款）：
//	  全额预付且预付总额 > po_deposit_full_threshold（5 万元）；或 po_deposit_relay 开着、采购行里有中转类挂牌（source_tag = relay）且有预付。
//	  金额 = 预付总额 × po_deposit_ratio_ppm（20%），向上取整到分。后付月结没有预付，不收保证金（钱在平台手里）。
//	供应商签署后生成「保证金收取」批次（待到账）；保证金没到账前不能登记预付付款，因而也进不了上线。
//	到账登记（超 po_payment_review_threshold 第二人复核）后记入卖家现有的 deposit 科目（seller_balances.deposit，流水 type = 保证金缴纳，
//	  ref_type = po_deposit）。可用于抵扣追偿（见 recovery.go）。
//	退还：采购单关闭（或签署后取消）、且供应商没有未结追偿应收、也没有未生效的扣款单时，任务生成「保证金退还」批次（金额 = 本单剩余保证金，不超过卖家保证金科目当前余额），
//	  财务付款登记后扣减 deposit 科目（type = 保证金退还）。卖家保证金科目被开放市场冲正按 10.6 顺序扣用过的，按实际余额退，差额记风控告警交财务处理。

// depositRequired 算采购单要求的保证金（p 的付款方式、预付总额已定；items 是采购行）。
func depositRequired(ctx context.Context, q db.Querier, st *settings.Store, p *PO, items []*Item) (int64, string, error) {
	if !p.Prepay() || p.PrepayTotal <= 0 {
		return 0, "", nil
	}
	reason := ""
	if p.Terms == enum.POPrepayFull && p.PrepayTotal > settingInt(ctx, st, "po_deposit_full_threshold", 50_000_000_000) {
		reason = "全额预付超过阈值"
	}
	relay := true
	if st != nil {
		if v, err := st.Bool(ctx, "po_deposit_relay"); err == nil {
			relay = v
		}
	}
	if reason == "" && relay && len(items) > 0 {
		srcs := make([]int64, 0, len(items))
		for _, it := range items {
			srcs = append(srcs, it.SourceListingID)
		}
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM listings WHERE id = ANY($1) AND source_tag = $2`, srcs, enum.SourceRelay).Scan(&n); err != nil {
			return 0, "", err
		}
		if n > 0 {
			reason = "供应商为中转类"
		}
	}
	if reason == "" {
		return 0, "", nil
	}
	ratio := settingInt(ctx, st, "po_deposit_ratio_ppm", 200_000)
	if ratio <= 0 {
		return 0, "", nil
	}
	v, err := money.MulPPM(money.Micros(p.PrepayTotal), money.PPM(ratio))
	if err != nil {
		return 0, "", err
	}
	fen := int64(money.MicrosPerFen)
	amt := (int64(v) + fen - 1) / fen * fen
	return amt, reason, nil
}

// createDepositBatch 在供应商签署后生成保证金收取批次。
func createDepositBatch(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	if p.DepositRequired <= 0 {
		return nil
	}
	if err := insertPayment(ctx, q, p.ID, enum.POPayDepositIn, p.DepositRequired, enum.POPayDue, &now, "履约保证金（到账后才能登记预付付款）", 0); err != nil {
		return err
	}
	_, err := notify.Send(ctx, q, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOPayment, Title: "请缴纳平台采购履约保证金",
		Body:   fmt.Sprintf("采购单 %s 按协议需缴纳履约保证金 ¥%s，平台确认到账后再付预付款。", p.No, money.FormatYuan(money.Micros(p.DepositRequired), 2)),
		Target: poTarget(p)})
	return err
}

// topUpDeposit（追加预付审批通过后）：按追加后的预付总额重算保证金要求；比原要求多的部分补一个保证金收取批次，
// 补收到账前这张单的预付批次（含这笔追加）都不能登记付款（depositPending）。保证金要求只增不减，追加不会让已收的保证金变少。
func (s *Service) topUpDeposit(ctx context.Context, tx pgx.Tx, p *PO, now time.Time) error {
	items, err := Items(ctx, tx, p.ID)
	if err != nil {
		return err
	}
	dep, reason, err := depositRequired(ctx, tx, s.d.Settings, p, items)
	if err != nil {
		return err
	}
	if dep <= p.DepositRequired {
		return nil
	}
	diff := dep - p.DepositRequired
	if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET deposit_required = $2, version = version + 1 WHERE id = $1`, p.ID, dep); err != nil {
		return err
	}
	p.DepositRequired = dep
	if err := insertPayment(ctx, tx, p.ID, enum.POPayDepositIn, diff, enum.POPayDue, &now, "追加预付后补收履约保证金（到账后才能登记预付付款）", 0); err != nil {
		return err
	}
	if err := event(ctx, tx, p.ID, 0, 0, "deposit_required", enum.ActorSystem, 0,
		fmt.Sprintf("追加预付后%s，保证金要求提高到 ¥%s，补收 ¥%s", reason, money.FormatYuan(money.Micros(dep), 2), money.FormatYuan(money.Micros(diff), 2))); err != nil {
		return err
	}
	_, err = notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOPayment, Title: "请补缴平台采购履约保证金",
		Body:   fmt.Sprintf("采购单 %s 追加预付后，按协议需补缴履约保证金 ¥%s，平台确认到账后再付追加的预付款。", p.No, money.FormatYuan(money.Micros(diff), 2)),
		Target: poTarget(p)})
	return err
}

// depositPending 报告保证金还没收齐。
func depositPending(p *PO) bool {
	return p.DepositRequired > 0 && p.DepositReceived < p.DepositRequired
}

// applyDeposit 让一笔已完成的保证金收取 / 退还生效。
func applyDeposit(ctx context.Context, tx pgx.Tx, p *PO, x *Payment, now time.Time) error {
	switch x.Kind {
	case enum.POPayDepositIn:
		if _, err := settlement.PostDeposit(ctx, tx, p.SupplierID, x.Amount, enum.RefPODeposit, x.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET deposit_received = deposit_received + $2, version = version + 1 WHERE id = $1`, p.ID, x.Amount); err != nil {
			return err
		}
		p.DepositReceived += x.Amount
		return event(ctx, tx, p.ID, 0, 0, "deposit_received", enum.ActorSystem, 0, paymentLabel(x))
	case enum.POPayDepositRefund:
		if x.Amount > p.DepositHeld() {
			return httpx.Conflict("退还金额超过本单剩余保证金")
		}
		if _, err := settlement.PostDeposit(ctx, tx, p.SupplierID, -x.Amount, enum.RefPODeposit, x.ID); err != nil {
			if errors.Is(err, settlement.ErrInsufficient) {
				return httpx.Conflict("卖家保证金科目余额不足（可能已被开放市场冲正扣用），请核对后调整退还金额")
			}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET deposit_refunded = deposit_refunded + $2, version = version + 1 WHERE id = $1`, p.ID, x.Amount); err != nil {
			return err
		}
		p.DepositRefunded += x.Amount
		if err := event(ctx, tx, p.ID, 0, 0, "deposit_refunded", enum.ActorSystem, 0, paymentLabel(x)); err != nil {
			return err
		}
		_, err := notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPOPayment, Title: "平台采购履约保证金已退还",
			Body: fmt.Sprintf("采购单 %s：平台已登记退还履约保证金 ¥%s。", p.No, money.FormatYuan(money.Micros(x.Amount), 2)), Target: poTarget(p)})
		return err
	}
	return nil
}

// ensureDepositRefund（任务）：已关闭 / 取消的单子有剩余保证金、供应商没有未结追偿应收、没有在途的退还批次时，生成退还批次。
func ensureDepositRefund(ctx context.Context, tx pgx.Tx, p *PO, now time.Time) (bool, error) {
	if p.DepositHeld() <= 0 || (p.Status != enum.POClosed && p.Status != enum.POCanceled) {
		return false, nil
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_payments WHERE po_id = $1 AND kind = $2 AND status IN ($3, $4, $5))`,
		p.ID, enum.POPayDepositRefund, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed).Scan(&open); err != nil || open {
		return false, err
	}
	owed, err := recoveryOutstanding(ctx, tx, p.SupplierID)
	if err != nil || owed > 0 {
		return false, err // 先抵扣追偿（保证金抵扣或其他方式收回）再退
	}
	// 供应商还有没生效的扣款单（复核中、待超管、申辩期内、已申辩）也先不退——生效后可能要用保证金抵扣
	var pendingDed bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_deductions WHERE supplier_id = $1 AND status IN ($2, $3, $4, $5))`,
		p.SupplierID, enum.PODedPendingReview, enum.PODedPendingSuper, enum.PODedNotified, enum.PODedAppealed).Scan(&pendingDed); err != nil || pendingDed {
		return false, err
	}
	bal, err := settlement.Ledger{}.Lock(ctx, tx, p.SupplierID)
	if err != nil {
		return false, err
	}
	amt := floorFen(min(p.DepositHeld(), bal.Deposit))
	if amt < p.DepositHeld() {
		if _, _, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{RuleCode: RuleDepositShort, SubjectType: enum.SubjectUser, SubjectID: p.SupplierID,
			Action: enum.RiskAlert, DedupeKey: fmt.Sprintf("po:%d:%d", p.ID, p.DepositHeld()),
			Evidence: map[string]any{"po_no": p.No, "deposit_held_micros": p.DepositHeld(), "seller_deposit_micros": bal.Deposit}}); err != nil {
			return false, err
		}
	}
	if amt <= 0 {
		return false, nil
	}
	if err := insertPayment(ctx, tx, p.ID, enum.POPayDepositRefund, amt, enum.POPayDue, &now, "采购单结束，退还履约保证金", 0); err != nil {
		return false, err
	}
	return true, event(ctx, tx, p.ID, 0, 0, "deposit_refund_due", enum.ActorSystem, 0, "退还履约保证金 ¥"+money.FormatYuan(money.Micros(amt), 2))
}

// depositRefundOpen 是各采购单在途（待付、待复核、登记失败）的保证金退还批次金额。在途的那部分保证金已经许给供应商，
// 不能再拿去抵扣追偿（否则同一笔保证金既退了又抵了，登记退还时 409、钱付出去了却记不进账）。
func depositRefundOpen(ctx context.Context, q db.Querier, poIDs []int64) (map[int64]int64, error) {
	rows, err := q.Query(ctx, `SELECT po_id, sum(amount) FROM po_payments WHERE po_id = ANY($1) AND kind = $2 AND status IN ($3, $4, $5) GROUP BY po_id`,
		poIDs, enum.POPayDepositRefund, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[int64]int64{}
	for rows.Next() {
		var id, v int64
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		m[id] = v
	}
	return m, rows.Err()
}

// RuleDepositShort 是风控规则码：要退还的采购保证金多于卖家保证金科目余额（被开放市场冲正扣用过）。
const RuleDepositShort = "po_deposit_short"
