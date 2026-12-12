package procurement

import (
	"context"
	"encoding/json"
	"fmt"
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
)

// 对账单净额为负转追偿应收。
//
//	净额为负 = 本期扣款（及上期结转的负数）多于成本，供应商反欠平台。
//	（1）还在执行中、还有下期的月度单：照旧 carry_out 结转下期。之后单子终止 / 结清，结转进期末对账单。
//	（2）没有下一张可结转的——期末对账单，或已终止 / 到期结清单子链上最后一张月度单（stmtTail）——在供应商确认（含逾期视为确认）时
//	     转成追偿应收（convertNegative）：负数部分四舍五入到分（与同一函数，满半分进一分），差额照记 round_off；
//	     生成一张 rule = statement 的扣款单（已生效、全额记追偿应收、statement_id 指回对账单，不计入 deduction_total——
//	     扣款早已在对账单「质量扣款」里算过，这里只是把应付侧的负数挪到追偿侧），然后走现有追偿流程：开放市场收入暂挂、
//	     暂挂 / 保证金抵扣、登记收款。采购单台账记 stmt_recovery（payable_delta = +转出金额），应付余额回到「未付对账单净额」，
//	     以前出的、因为这笔负数一直付不出去的对账单可以正常付款。对账单 carry_out 归 0、净额 0、已付款（结清）。
//	     追偿收回之前采购单不关单（tryClose），收回后按现有规则关单；保证金照旧等追偿结清才退。
//	（3）作废重出（异议重出、迟到台账并入、月度单重出后链上之后的月度单与期末单跟着重出——rechainAfter）时撤回已转的追偿（withdrawStmtRecovery）：
//	     未收回部分记追偿台账 withdrawn（−，计入已收回，扣款单不再有未结金额，暂挂随之解除）；已收回部分（现金、保证金、暂挂抵扣）
//	     是平台多收的，抵入重出的新单（recovery_credit，计入应付，台账 recovery_credit）：新单仍为负就少转这么多追偿，
//	     转正就作为应付付回给供应商。原单抵入过的也一并冲回、转给新单。扣款单有在途的追偿收款登记时不能撤回（先处理登记）。
//	（4）守恒：对账单 opening + cost − deductions − offsets + other + carry_in + recovery_credit + rounding = net_payable + carry_out − to_recovery；
//	     台账 stmt_recovery 之和 = 未作废对账单 to_recovery 之和、recovery_credit 之和 = 未作废对账单 recovery_credit 之和，两者合计 = payable_stmt_recovery；
//	     每张转了追偿的对账单有一张金额相等的已生效 statement 扣款单；作废对账单的 statement 扣款单没有未结金额，
//	     其中真正收回的合计 = 未作废对账单 recovery_credit 之和（见 stmtRecoveryInvariants）。

// stmtTail 报告对账单 x 后面有没有下一张能接它结转的对账单：单子已终止 / 结清 / 关闭，且链上它之后没有未作废的对账单
// （期末单：没有之后出的期末单；月度单：没有期末单、也没有更晚月份的月度单）。
func stmtTail(ctx context.Context, q db.Querier, p *PO, x *Statement) (bool, error) {
	switch p.Status {
	case enum.POSettling, enum.POTerminated, enum.POClosed:
	default:
		return false, nil
	}
	var later bool
	var err error
	if x.IsFinal {
		err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_statements WHERE po_id = $1 AND id <> $2 AND status <> $3 AND is_final AND created_at > $4)`,
			p.ID, x.ID, enum.POStmtVoided, x.CreatedAt).Scan(&later)
	} else {
		err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_statements WHERE po_id = $1 AND id <> $2 AND status <> $3 AND (is_final OR period_start > $4))`,
			p.ID, x.ID, enum.POStmtVoided, x.PeriodStart).Scan(&later)
	}
	return !later, err
}

// adjustStmtRecovery 记一笔 stmt_recovery / recovery_credit 台账（只动应付余额），累计进 payable_stmt_recovery。
func adjustStmtRecovery(ctx context.Context, q db.Querier, p *PO, kind int16, delta, stmtID int64, note string) error {
	pay := p.PayableBalance + delta
	if err := ledger(ctx, q, p.ID, kind, 0, delta, p.PrepayBalance, pay, "po_statement", stmtID, 0, note); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET payable_balance = $2, payable_stmt_recovery = payable_stmt_recovery + $3, version = version + 1 WHERE id = $1`,
		p.ID, pay, delta); err != nil {
		return err
	}
	p.PayableBalance = pay
	p.PayableStmtRecovery += delta
	return nil
}

// stmtLabel 是对账单在时间线、站内信里的称呼。
func stmtLabel(x *Statement) string {
	if x.IsFinal && x.CoverFrom != nil && x.CoverTo != nil {
		return "期末采购对账单（" + x.CoverFrom.In(clock.Shanghai).Format("2006-01-02 15:04") + " ～ " + x.CoverTo.In(clock.Shanghai).Format("2006-01-02 15:04") + "）"
	}
	return x.PeriodStart.Format("2006-01") + " 采购对账单"
}

// convertNegative 把确认时仍为负的对账单转成追偿应收（p、x 已加锁，x 刚确认为已付款、净额 0、carry_out < 0）。
func convertNegative(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, now time.Time) error {
	exact := -x.CarryOut
	amt := roundFen(exact)
	rounding := exact - amt // 净额（−转追偿）与未舍入金额之差，同口径
	var did *int64
	if amt > 0 {
		id := ids.New()
		from, to := x.PeriodStart, x.PeriodEnd
		if x.CoverFrom != nil && x.CoverTo != nil {
			from, to = *x.CoverFrom, *x.CoverTo
		}
		if !to.After(from) {
			to = from.Add(time.Second)
		}
		basis, _ := json.Marshal(map[string]any{"statement_id": ids.Format(ids.POStatement, x.ID), "statement_no": x.No,
			"carry_out_micros": x.CarryOut, "rounded_micros": amt, "rounding_micros": rounding})
		reason := fmt.Sprintf("%s %s 净额为负（扣款多于成本），供应商反欠平台 ¥%s，转为追偿应收", stmtLabel(x), x.No, money.FormatYuan(money.Micros(amt), 2))
		if _, err := tx.Exec(ctx, `INSERT INTO po_deductions (id, deduction_no, po_id, supplier_id, rule, status, auto, period_from, period_to, basis, evidence,
			calc_amount, amount, reason, appeal_deadline, effective_at, accepted, to_receivable, statement_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8, $9, '{}', $10, $10, $11, $12, $12, true, $10, $13, $12)`,
			id, ids.NewNo("DD"), p.ID, p.SupplierID, enum.PODedStatement, enum.PODedEffective, from, to, basis, amt, reason, now, x.ID); err != nil {
			return err
		}
		d, err := GetDeduction(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if err := recLedger(ctx, tx, d, enum.PORecReceivable, amt, "po_statement", x.ID, "对账单 "+x.No+" 净额为负，转为追偿应收", 0); err != nil {
			return err
		}
		did = &id
	}
	if _, err := tx.Exec(ctx, `UPDATE po_statements SET carry_out = 0, rounding = rounding + $2, to_recovery = $3, recovery_deduction_id = $4 WHERE id = $1`,
		x.ID, rounding, amt, did); err != nil {
		return err
	}
	if rounding != 0 {
		if err := adjustPayableRounding(ctx, tx, p, rounding, x.ID,
			fmt.Sprintf("采购对账单 %s 负净额转追偿，四舍五入到分的差额", x.No)); err != nil {
			return err
		}
	}
	note := fmt.Sprintf("%s %s 净额为负 %s 元、后面没有可结转的对账单", stmtLabel(x), x.No, money.FormatYuan(money.Micros(x.CarryOut), 6))
	if amt > 0 {
		if err := adjustStmtRecovery(ctx, tx, p, enum.POLedStmtRecovery, amt, x.ID, fmt.Sprintf("采购对账单 %s 负净额 ¥%s 转为追偿应收", x.No, money.FormatYuan(money.Micros(amt), 2))); err != nil {
			return err
		}
		note += fmt.Sprintf("，转为追偿应收 ¥%s（扣款单 %s），对账单结清", money.FormatYuan(money.Micros(amt), 2), ids.Format(ids.PODeduction, *did))
	} else {
		note += "，不足半分，随尾差抹零，对账单结清"
	}
	x.CarryOut, x.Rounding, x.ToRecovery, x.RecoveryDeductionID = 0, x.Rounding+rounding, amt, did
	if err := event(ctx, tx, p.ID, 0, 0, "statement_to_recovery", enum.ActorSystem, 0, note); err != nil {
		return err
	}
	if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "po_statement.to_recovery", ObjectType: "po_statement",
		ObjectID: ids.Format(ids.POStatement, x.ID), Before: map[string]any{"carry_out_micros": -exact},
		After: map[string]any{"carry_out_micros": 0, "to_recovery_micros": amt, "rounding_micros": x.Rounding}}); err != nil {
		return err
	}
	if amt == 0 {
		return nil
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: p.SupplierID, Kind: notify.KindPODeduction, Title: "平台采购对账单负数转追偿",
		Body: fmt.Sprintf("采购单 %s 的%s %s 本期为负（扣款多于成本），已结清；负数部分 ¥%s 转为追偿应收，请按追偿页面的说明支付，"+
			"平台也可能用暂挂的开放市场收入或履约保证金抵扣。", p.No, stmtLabel(x), x.No, money.FormatYuan(money.Micros(amt), 2)),
		Target: "/sell/po-deductions/" + ids.Format(ids.PODeduction, *did)}); err != nil {
		return err
	}
	return syncRecoveryHolds(ctx, tx, p.SupplierID, now)
}

// withdrawStmtRecovery：作废对账单 x 时撤回它转出的追偿、冲回它抵入的已收回追偿（p、x 已加锁）。
// 返回要抵入重出新单的已收回追偿 = x 原来抵入的 + x 转出的追偿里真正收回的（现金、保证金、暂挂抵扣）。
func withdrawStmtRecovery(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, note string, now time.Time) (int64, error) {
	credit := x.RecoveryCredit
	if x.RecoveryCredit > 0 {
		if err := adjustStmtRecovery(ctx, tx, p, enum.POLedRecoveryCredit, -x.RecoveryCredit, x.ID,
			fmt.Sprintf("采购对账单 %s 作废，冲回抵入的已收回追偿（转给重出的新单）", x.No)); err != nil {
			return 0, err
		}
	}
	if x.ToRecovery == 0 || x.RecoveryDeductionID == nil {
		return credit, nil
	}
	d, err := GetDeduction(ctx, tx, *x.RecoveryDeductionID, true)
	if err != nil {
		return 0, err
	}
	open, err := recoveryReceiptsOpen(ctx, tx, d.ID)
	if err != nil {
		return 0, err
	}
	if open > 0 {
		return 0, httpx.Conflict(fmt.Sprintf("对账单 %s 转出的追偿（扣款单 %s）还有在途的收款登记 ¥%s，请先处理那些登记再重出",
			x.No, d.No, money.FormatYuan(money.Micros(open), 2)))
	}
	var got int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(-sum(amount), 0) FROM po_recovery_ledger WHERE deduction_id = $1 AND kind IN ($2, $3, $4)`,
		d.ID, enum.PORecCash, enum.PORecDeposit, enum.PORecHoldOffset).Scan(&got); err != nil {
		return 0, err
	}
	left := d.Outstanding()
	if left > 0 {
		if err := recLedger(ctx, tx, d, enum.PORecWithdrawn, left, "po_statement", x.ID, "对账单 "+x.No+" 作废重出，撤回未收回的追偿", 0); err != nil {
			return 0, err
		}
	}
	if err := adjustStmtRecovery(ctx, tx, p, enum.POLedStmtRecovery, -x.ToRecovery, x.ID,
		fmt.Sprintf("采购对账单 %s 作废，冲回负净额转追偿的 ¥%s", x.No, money.FormatYuan(money.Micros(x.ToRecovery), 2))); err != nil {
		return 0, err
	}
	msg := fmt.Sprintf("%s 作废重出：撤回它转出的追偿 %s（¥%s）——未收回的 ¥%s 不再追偿", x.No, d.No,
		money.FormatYuan(money.Micros(x.ToRecovery), 2), money.FormatYuan(money.Micros(left), 2))
	if got > 0 {
		msg += fmt.Sprintf("，已收回的 ¥%s 抵入重出的新单", money.FormatYuan(money.Micros(got), 2))
	}
	if err := event(ctx, tx, p.ID, 0, 0, "statement_recovery_withdrawn", enum.ActorSystem, 0, msg+"（"+note+"）"); err != nil {
		return 0, err
	}
	if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "po_deduction.withdraw_statement", ObjectType: "po_deduction",
		ObjectID: ids.Format(ids.PODeduction, d.ID), Before: map[string]any{"outstanding_micros": left},
		After: map[string]any{"outstanding_micros": 0, "withdrawn_micros": left, "credited_micros": got}}); err != nil {
		return 0, err
	}
	if err := notifySupplier2(ctx, tx, p, d, "平台采购对账单重出，追偿已撤回", msg+"。请到卖家中心查看重出的对账单。"); err != nil {
		return 0, err
	}
	if err := syncRecoveryHolds(ctx, tx, p.SupplierID, now); err != nil {
		return 0, err
	}
	return credit + got, nil
}

// rechainAfter：月度单 x（刚重出的新单）改变了结转额后，链上它之后的对账单按新的结转逐张核对（审查修正）：
// 先是更晚月份的月度单（按月份），再是期末对账单（按出单先后）。上期结转与链上前一张的 carry_out 一致就停（后面的都不受影响）；
// 不一致的作废重出（月度单按台账重算同一个月；期末单沿用原出单时刻保持链上次序；已转的追偿按 withdrawStmtRecovery 撤回、
// 已收回的抵入新单；异议次数、处理意见照抄）。已开票、已建付款批次或已付款（净额 > 0）的不能再改，返回冲突（整笔回滚）。
func rechainAfter(ctx context.Context, tx pgx.Tx, p *PO, x *Statement, confirmDays int64, now time.Time, actor int64) error {
	rows, err := tx.Query(ctx, `SELECT id FROM po_statements WHERE po_id = $1 AND status <> $2 AND id <> $3 AND (is_final OR period_start > $4)
		ORDER BY is_final, CASE WHEN is_final THEN created_at END, period_start, created_at, id`, p.ID, enum.POStmtVoided, x.ID, x.PeriodStart)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range list {
		f, err := GetStatement(ctx, tx, id, true)
		if err != nil {
			return err
		}
		var want int64
		if f.IsFinal {
			want, err = chainCarryIn(ctx, tx, p.ID, &f.CreatedAt)
		} else {
			want, err = monthlyCarryIn(ctx, tx, p.ID, f.PeriodStart)
		}
		if err != nil {
			return err
		}
		if want == f.CarryIn {
			return nil
		}
		switch {
		case f.Status == enum.POStmtPendingConfirm, f.Status == enum.POStmtDisputed:
		case f.Status == enum.POStmtConfirmed && f.PaymentID == nil:
		case f.Status == enum.POStmtPaid && f.NetPayable == 0:
		default:
			return httpx.Conflict(fmt.Sprintf("月度单重出会改变%s %s 的上期结转，但它已开票或已付款，不能再重出；请改用「维持原单」并线下处理差额", stmtLabel(f), f.No))
		}
		credit, err := voidStatement(ctx, tx, p, f, "月度对账单重出，上期结转变了，跟着重出", now)
		if err != nil {
			return err
		}
		var nx *Statement
		if f.IsFinal {
			nx, err = generateFinal(ctx, tx, p, f.CoverFrom, confirmDays, now, f, finalOpt{keepCreated: true, credit: credit})
		} else {
			nx, err = generateStatement(ctx, tx, p, f.PeriodStart, confirmDays, now, &f.ID, credit)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE po_statements SET replaced_by = $2 WHERE id = $1`, f.ID, nx.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE po_statements SET dispute_count = $2, resolve_note = $3 WHERE id = $1`, nx.ID, f.DisputeCount, f.ResolveNote); err != nil {
			return err
		}
		if err := event(ctx, tx, p.ID, 0, 0, "statement_rechained", enum.ActorStaff, actor,
			fmt.Sprintf("月度对账单重出后，%s %s 的上期结转由 ¥%s 变为 ¥%s，作废重出 %s（应付净额 ¥%s）", stmtLabel(f), f.No,
				money.FormatYuan(money.Micros(f.CarryIn), 6), money.FormatYuan(money.Micros(nx.CarryIn), 6), nx.No, money.FormatYuan(money.Micros(nx.NetPayable), 2))); err != nil {
			return err
		}
	}
	return nil
}

// legacyNegativeFix（任务，存量修复）：升级前，期末对账单（或终止后链上最后一张月度单）净额为负时确认即记已付款、
// carry_out 停在负数，之后不会再走确认，也就永远不会转追偿——以前出的、因为这笔负数付不出去的对账单一直卡着，采购单关不掉。
// 这里对已终止 / 到期结清、出过期末对账单的单子，把「已付款、carry_out < 0、链上最后一张」的对账单补一次 convertNegative（p 已加锁，
// 对账单加锁），时间线写一条说明。转过之后 carry_out = 0，不会重复处理；升级后的单子确认时就转了，这里找不到。
func legacyNegativeFix(ctx context.Context, tx pgx.Tx, p *PO, now time.Time) error {
	if (p.Status != enum.POSettling && p.Status != enum.POTerminated) || p.StmtFinalAt == nil {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM po_statements WHERE po_id = $1 AND status = $2 AND carry_out < 0 AND to_recovery = 0 ORDER BY created_at, id`,
		p.ID, enum.POStmtPaid)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range list {
		x, err := GetStatement(ctx, tx, id, true)
		if err != nil {
			return err
		}
		tail, err := stmtTail(ctx, tx, p, x)
		if err != nil {
			return err
		}
		if !tail {
			continue
		}
		if err := event(ctx, tx, p.ID, 0, 0, "legacy_negative_fix", enum.ActorSystem, 0,
			fmt.Sprintf("%s %s 净额为负 %s 元且无后续可结转的对账单，已转为追偿", stmtLabel(x), x.No,
				money.FormatYuan(money.Micros(x.CarryOut), 6))); err != nil {
			return err
		}
		if err := convertNegative(ctx, tx, p, x, now); err != nil {
			return err
		}
	}
	return nil
}

// payableSlack 是应付余额可以合法低于「未付对账单净额」的部分（修正不变式 9）：链上最后一张对账单的负数结转，
// 加上还没出单的台账（期末单起点之后、没被期末单认领的）净额为负的部分——扣款冲抵的是还没出单的应付，之后出的对账单
// 才把它作为扣减项算进去，在这之前已出、未付的上期对账单净额会暂时高于应付余额。
func payableSlack(ctx context.Context, q db.Querier, p *PO) (int64, error) {
	if !statementScope(p) {
		return 0, nil
	}
	tail, err := chainCarryIn(ctx, q, p.ID, nil)
	if err != nil {
		return 0, err
	}
	from, err := finalFrom(ctx, q, p)
	if err != nil {
		return 0, err
	}
	var u int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(l.payable_delta), 0) FROM po_ledger l WHERE l.po_id = $1 AND l.created_at >= $2 AND l.kind = ANY($3)
		AND NOT EXISTS (SELECT 1 FROM po_stmt_claims c WHERE c.ledger_id = l.id)`, p.ID, from, stmtKinds).Scan(&u); err != nil {
		return 0, err
	}
	return -min(tail, 0) - min(u, 0), nil
}

// stmtRecoveryInvariants 检查负净额转追偿后的账务一致性（见文件头第 4 点）。
func (s *Service) stmtRecoveryInvariants(ctx context.Context, poID int64) ([]string, error) {
	var led14, led15, col, sumTo, sumCredit, badLink, badShape, voidOpen, voidGot, negTail int64
	err := s.d.DB.QueryRow(ctx, `SELECT
		COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = $1 AND kind = $2), 0),
		COALESCE((SELECT sum(payable_delta) FROM po_ledger WHERE po_id = $1 AND kind = $3), 0),
		p.payable_stmt_recovery,
		COALESCE((SELECT sum(to_recovery) FROM po_statements WHERE po_id = $1 AND status <> $4), 0),
		COALESCE((SELECT sum(recovery_credit) FROM po_statements WHERE po_id = $1 AND status <> $4), 0),
		(SELECT count(*) FROM po_statements st WHERE st.po_id = $1 AND st.status <> $4 AND st.to_recovery > 0 AND NOT EXISTS (
		   SELECT 1 FROM po_deductions d WHERE d.id = st.recovery_deduction_id AND d.statement_id = st.id AND d.rule = $5 AND d.status = $6
		   AND d.amount = st.to_recovery AND d.to_receivable = st.to_recovery)),
		(SELECT count(*) FROM po_statements st WHERE st.po_id = $1 AND st.status <> $4 AND st.to_recovery > 0
		   AND (st.net_payable <> 0 OR st.carry_out <> 0 OR st.status <> $7)),
		(SELECT count(*) FROM po_deductions d JOIN po_statements st ON st.id = d.statement_id WHERE d.po_id = $1 AND st.status = $4 AND d.recovered < d.to_receivable),
		COALESCE((SELECT -sum(r.amount) FROM po_recovery_ledger r JOIN po_deductions d ON d.id = r.deduction_id JOIN po_statements st ON st.id = d.statement_id
		   WHERE d.po_id = $1 AND st.status = $4 AND r.kind IN ($8, $9, $10)), 0),
		(SELECT count(*) FROM po_statements st WHERE st.po_id = $1 AND p.status IN ($11, $12, $13) AND p.stmt_final_at IS NOT NULL
		   AND st.status = $7 AND st.carry_out < 0 AND NOT EXISTS (SELECT 1 FROM po_statements o WHERE o.po_id = st.po_id AND o.id <> st.id AND o.status <> $4
		     AND CASE WHEN st.is_final THEN o.is_final AND o.created_at > st.created_at ELSE o.is_final OR o.period_start > st.period_start END))
		FROM purchase_orders p WHERE p.id = $1`, poID, enum.POLedStmtRecovery, enum.POLedRecoveryCredit, enum.POStmtVoided, enum.PODedStatement,
		enum.PODedEffective, enum.POStmtPaid, enum.PORecCash, enum.PORecDeposit, enum.PORecHoldOffset, enum.POSettling, enum.POTerminated, enum.POClosed).
		Scan(&led14, &led15, &col, &sumTo, &sumCredit, &badLink, &badShape, &voidOpen, &voidGot, &negTail)
	if err != nil {
		return nil, err
	}
	var bad []string
	if led14+led15 != col {
		bad = append(bad, "stmt_recovery_vs_ledger")
	}
	if led14 != sumTo {
		bad = append(bad, "stmt_recovery_vs_statements")
	}
	if led15 != sumCredit {
		bad = append(bad, "recovery_credit_vs_statements")
	}
	if badLink > 0 {
		bad = append(bad, fmt.Sprintf("stmt_recovery_without_deduction:%d", badLink))
	}
	if badShape > 0 {
		bad = append(bad, fmt.Sprintf("stmt_recovery_not_settled:%d", badShape))
	}
	if voidOpen > 0 {
		bad = append(bad, fmt.Sprintf("voided_stmt_recovery_open:%d", voidOpen))
	}
	if voidGot != sumCredit {
		bad = append(bad, "recovery_credit_vs_recovered")
	}
	// 已终止 / 结清 / 关闭的单子，链上最后一张已付款对账单的结转不能还是负数（应已转追偿；存量的由 legacyNegativeFix 补转）
	if negTail > 0 {
		bad = append(bad, fmt.Sprintf("negative_tail_not_recovered:%d", negTail))
	}
	return bad, nil
}
