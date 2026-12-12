package procurement

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 尾差抹零与期末对账单。
//
//	尾差：采购成本按微元记账，付款、开票只能到分。
//	  （1）采购对账单的应付净额四舍五入到分（stmtNet），差额记一笔台账「尾差抹零」（round_off，payable_delta = 净额 − 未舍入金额），
//	       对账单 rounding 列同额；对账单作废重出时冲回原单的差额，新单再记自己的。应付余额因此始终等于「未付对账单净额 + 还没出单的部分」。
//	  （2）退还未用预付的批次按预付余额向下取到分（退款只能付整分）；供应商退还后剩下的不足一分留在余额里。
//	  （3）关单（tryClose）：到期结清 / 已终止的单子，付款批次都已完成、对账单都已付款，预付余额与应付余额都不足一分时，
//	       记一笔 round_off 把两者抹到 0（amount = −预付余额，payable_delta = −应付余额），写审计与时间线，然后关单；
//	       本单生效扣款里不足一分的追偿应收同样抹零（追偿台账 round_off，计入已收回）。按现有口径追偿应收都是整分，这一条是兜底。
//	期末对账单：对账单范围内（后付、打开过超额）的单子终止或到期结清时，立即出一张期末对账单，覆盖「上一张月度对账单截止 → 现在」
//	  （没有月度单的从起算时刻起），按 po_stmt_claims 认领这段时间里还没被期末对账单算过的台账；之后月度任务不再给这张单出月度对账单。
//	  终止之后才进来的台账（在途调用、迟到生效的扣款、复核后的退还多退）（审查修正）：最近一张期末单还在待确认的，并入它（作废重出、
//	  确认期限不变）；还有已确认 / 异议中 / 已开票没付的，先等，付清后合成一张补出；单笔都不足一分且应付不足一分的，关单时随尾差抹零，
//	  单笔达到一分的一定会出单（tryClose 不抹它）。作废重出的期初、上期结转按它在链上的位置算，不取它之后补出的期末单。
//	  期末对账单走与月度单相同的确认 / 异议（期限同 po_statement_confirm_days）→ 发票 → 付款；全部付清后单子关闭、释放资产 × 模型的采购占用。

// fen 是一分钱（微元）。
const fen = int64(money.MicrosPerFen)

// subFen 报告金额是否不足一分（含 0）。
func subFen(v int64) bool { return v > -fen && v < fen }

// adjustPayableRounding 记一笔对账单舍入差额（round_off，只动应付余额）。
func adjustPayableRounding(ctx context.Context, q db.Querier, p *PO, delta, stmtID int64, note string) error {
	pay := p.PayableBalance + delta
	if err := ledger(ctx, q, p.ID, enum.POLedRoundOff, 0, delta, p.PrepayBalance, pay, "po_statement", stmtID, 0, note); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET payable_balance = $2, payable_round_off = payable_round_off + $3 WHERE id = $1`,
		p.ID, pay, delta); err != nil {
		return err
	}
	p.PayableBalance = pay
	p.PayableRoundOff += delta
	return nil
}

// voidStatement 作废一张对账单（重出前）：冲回它的舍入差额；期末对账单还要放开它认领的台账，供重出时重新认领。
// 已转追偿的撤回未收回部分、冲回转追偿的应付（withdrawStmtRecovery），本单抵入的已收回追偿也冲回；
// 返回要抵入重出新单的已收回追偿（本单原来抵入的 + 本单转出的追偿里已收回的）。
func voidStatement(ctx context.Context, q pgx.Tx, p *PO, x *Statement, note string, now time.Time) (int64, error) {
	if _, err := q.Exec(ctx, `UPDATE po_statements SET status = $2, resolve_note = $3 WHERE id = $1`, x.ID, enum.POStmtVoided, note); err != nil {
		return 0, err
	}
	if x.Rounding != 0 {
		if err := adjustPayableRounding(ctx, q, p, -x.Rounding, x.ID, fmt.Sprintf("采购对账单 %s 作废，冲回四舍五入差额", x.No)); err != nil {
			return 0, err
		}
	}
	if x.IsFinal {
		if _, err := q.Exec(ctx, `DELETE FROM po_stmt_claims WHERE statement_id = $1`, x.ID); err != nil {
			return 0, err
		}
	}
	if err := closePendingUploads(ctx, q, x, note, now); err != nil {
		return 0, err
	}
	return withdrawStmtRecovery(ctx, q, p, x, note, now)
}

// stmtKinds 是计入对账单的台账类型（与 stmtAmounts 一致）。
var stmtKinds = []int16{enum.POLedPayable, enum.POLedOvershoot, enum.POLedDeductPayable, enum.POLedOffset, enum.POLedRefundExcess}

// finalFrom 是期末对账单的起点：最后一张未作废月度对账单的截止（北京自然月末），没有月度单时取起算时刻。
func finalFrom(ctx context.Context, q db.Querier, p *PO) (time.Time, error) {
	from := stmtStart(p)
	var end *time.Time
	if err := q.QueryRow(ctx, `SELECT max(period_end) FROM po_statements WHERE po_id = $1 AND status <> $2 AND NOT is_final`,
		p.ID, enum.POStmtVoided).Scan(&end); err != nil {
		return from, err
	}
	if end != nil {
		e := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, clock.Shanghai).UTC()
		if e.After(from) {
			from = e
		}
	}
	return from, nil
}

// unclaimedSince 报告 from 之后有没有还没被期末对账单算过的台账。
func unclaimedSince(ctx context.Context, q db.Querier, poID int64, from time.Time) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_ledger l WHERE l.po_id = $1 AND l.created_at >= $2 AND l.kind = ANY($3)
		AND NOT EXISTS (SELECT 1 FROM po_stmt_claims c WHERE c.ledger_id = l.id))`, poID, from, stmtKinds).Scan(&ok)
	return ok, err
}

// generateFinal 出一张期末对账单（p 已加锁）：认领 from 之后还没被期末对账单算过的台账。from 为 nil 时按 finalFrom 算。
// prev 非空 = 作废重出（异议重出，或待确认时并入迟到台账）：prev 已作废、认领已放开；没有台账也照出。
// 期初、上期结转按 prev 在链上的位置算（审查修正）：只看 prev 之前出的期末单与全部月度单，不会取到 prev 之后补出的期末单。
// opt.keepDeadline：沿用 prev 的确认期限（并入迟到台账时用，不因迟到账一再顺延）；opt.keepCreated：沿用 prev 的出单时刻（链上次序不变，
// 月度单重出后期末单跟着重出时用，见 rechainAfter）；opt.credit：原单已收回、要抵入新单的追偿。
func generateFinal(ctx context.Context, q db.Querier, p *PO, from *time.Time, confirmDays int64, now time.Time, prev *Statement, opt finalOpt) (*Statement, error) {
	var start time.Time
	if from != nil {
		start = *from
	} else {
		f, err := finalFrom(ctx, q, p)
		if err != nil {
			return nil, err
		}
		start = f
	}
	rows, err := q.Query(ctx, `SELECT l.id, l.kind, l.record_n, l.payable_delta FROM po_ledger l
		WHERE l.po_id = $1 AND l.created_at >= $2 AND l.kind = ANY($3) AND NOT EXISTS (SELECT 1 FROM po_stmt_claims c WHERE c.ledger_id = l.id)
		ORDER BY l.created_at, l.id`, p.ID, start, stmtKinds)
	if err != nil {
		return nil, err
	}
	var x Statement
	var claim []int64
	for rows.Next() {
		var id, pd int64
		var kind int16
		var n int64
		if err := rows.Scan(&id, &kind, &n, &pd); err != nil {
			rows.Close()
			return nil, err
		}
		claim = append(claim, id)
		switch kind {
		case enum.POLedPayable, enum.POLedOvershoot:
			x.Records += n
			x.Cost += pd
		case enum.POLedDeductPayable:
			x.Deductions -= pd
		case enum.POLedOffset:
			x.Offsets -= pd
		case enum.POLedRefundExcess:
			x.Other += pd
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 链上位于本单之前的对账单：全部未作废的月度单 + 重出时 prev 之前出的期末单（新出时 = 全部未作废的）
	var before *time.Time
	if prev != nil {
		before = &prev.CreatedAt
	}
	const earlier = stmtEarlier
	// 期初：对账单范围内的第一张对账单才带（打开超额时已有的应付）
	var others bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_statements WHERE `+earlier+`)`, p.ID, enum.POStmtVoided, before).Scan(&others); err != nil {
		return nil, err
	}
	if !others && p.StmtSince != nil {
		x.Opening = p.StmtOpening
	}
	// 上期结转：链上前一张的 carry_out（有期末单时取最近出的那张期末单，否则取最近一期月度单）
	ci, err := chainCarryIn(ctx, q, p.ID, before)
	if err != nil {
		return nil, err
	}
	x.CarryIn = ci
	x.RecoveryCredit = opt.credit
	if len(claim) == 0 && x.Opening == 0 && x.CarryIn == 0 && prev == nil && opt.credit == 0 {
		return nil, nil
	}
	cf, ct := start, now
	x.IsFinal, x.CoverFrom, x.CoverTo = true, &cf, &ct
	x.PeriodStart = dateOf(start)
	x.PeriodEnd = dateOf(now).AddDate(0, 0, 1) // 不含，与月度单「下月 1 日」同口径
	if !x.PeriodEnd.After(x.PeriodStart) {
		x.PeriodEnd = x.PeriodStart.AddDate(0, 0, 1)
	}
	if opt.keepDeadline && prev != nil {
		x.ConfirmDeadline = prev.ConfirmDeadline
	}
	if opt.keepCreated && prev != nil {
		x.CreatedAt = prev.CreatedAt
	}
	x.ID = ids.New()
	if err := insertStatement(ctx, q, p, &x, confirmDays, now); err != nil {
		return nil, err
	}
	if len(claim) > 0 {
		if _, err := q.Exec(ctx, `INSERT INTO po_stmt_claims (ledger_id, statement_id, po_id) SELECT unnest($1::bigint[]), $2, $3`, claim, x.ID, p.ID); err != nil {
			return nil, err
		}
	}
	return &x, nil
}

// finalOpt 是 generateFinal 重出时的选项。
type finalOpt struct {
	keepDeadline bool
	keepCreated  bool
	credit       int64
}

// stmtEarlier 是「链上位于某时刻之前出的对账单」：全部未作废的月度单 + 早于 $3 出的期末单（$3 为空 = 全部未作废的）。$1 = 采购单，$2 = 已作废。
const stmtEarlier = `po_id = $1 AND status <> $2 AND ($3::timestamptz IS NULL OR NOT is_final OR created_at < $3)`

// chainCarryIn 是链上位于 before 之前最后一张对账单的 carry_out（有期末单时取最近出的那张期末单，否则取最近一期月度单）。
func chainCarryIn(ctx context.Context, q db.Querier, poID int64, before *time.Time) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE((SELECT carry_out FROM po_statements WHERE `+stmtEarlier+`
		ORDER BY is_final DESC, CASE WHEN is_final THEN created_at END DESC, period_start DESC, created_at DESC LIMIT 1), 0)`,
		poID, enum.POStmtVoided, before).Scan(&v)
	return v, err
}

// mergeFinal：最近一张期末对账单还在待确认时，把终止后迟到的台账并进去（作废重出，沿用原确认期限和异议次数），
// 而不是每来一笔迟到账就单独出一张小额期末单（审查修正）。
func mergeFinal(ctx context.Context, q pgx.Tx, p *PO, old *Statement, confirmDays int64, now time.Time) (*Statement, error) {
	credit, err := voidStatement(ctx, q, p, old, "并入终止后迟到的台账，作废重出", now)
	if err != nil {
		return nil, err
	}
	nx, err := generateFinal(ctx, q, p, old.CoverFrom, confirmDays, now, old, finalOpt{keepDeadline: true, credit: credit})
	if err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `UPDATE po_statements SET replaced_by = $2 WHERE id = $1`, old.ID, nx.ID); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `UPDATE po_statements SET dispute_count = $2, resolve_note = $3 WHERE id = $1`, nx.ID, old.DisputeCount, old.ResolveNote); err != nil {
		return nil, err
	}
	return nx, event(ctx, q, p.ID, 0, 0, "statement_merged", enum.ActorSystem, 0,
		fmt.Sprintf("期末采购对账单 %s 还在待确认，终止后迟到的台账并入，作废重出 %s（应付净额 ¥%s，确认期限不变）",
			old.No, nx.No, money.FormatYuan(money.Micros(nx.NetPayable), 2)))
}

// dateOf 返回 t 在北京时间的日期（DATE 语义，UTC 零点表示）。
func dateOf(t time.Time) time.Time {
	b := t.In(clock.Shanghai)
	return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
}

// issueFinal：对账单范围内的单子在终止、到期结清（及之后有新台账进来）时出期末对账单，并记下 stmt_final_at（之后不再出月度单）。
// 范围外的单子什么都不做。返回出的对账单（没有要出的返回 nil）。
func issueFinal(ctx context.Context, q db.Querier, p *PO, confirmDays int64, now time.Time) (*Statement, error) {
	if !statementScope(p) {
		return nil, nil
	}
	x, err := generateFinal(ctx, q, p, nil, confirmDays, now, nil, finalOpt{})
	if err != nil {
		return nil, err
	}
	if x != nil || p.StmtFinalAt == nil {
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET stmt_final_at = $2 WHERE id = $1`, p.ID, now); err != nil {
			return nil, err
		}
		p.StmtFinalAt = &now
	}
	return x, nil
}

// finalDue（任务）：终止 / 结清时还没出期末对账单的（存量）单子出一张；已出过的，有新台账进来时（审查修正）：
//   - 最近一张期末对账单还在待确认 → 并入它（作废重出，确认期限不变）；
//   - 还有没付清的对账单（已确认、异议中、已开票，或待确认的月度单）→ 先不出，等付清后再合成一张补出；
//   - 都付清了 → 补出一张期末对账单（单笔都不足一分、应付也不足一分的，在这之前已由 tryClose 随尾差抹零关单）。
//
// 返回出的张数（并入重出也算一张）。
func finalDue(ctx context.Context, q pgx.Tx, p *PO, confirmDays int64, now time.Time) (int, error) {
	if p.Status != enum.POSettling && p.Status != enum.POTerminated {
		return 0, nil
	}
	if p.StmtFinalAt != nil {
		from, err := finalFrom(ctx, q, p)
		if err != nil {
			return 0, err
		}
		if ok, err := unclaimedSince(ctx, q, p.ID, from); err != nil || !ok {
			return 0, err
		}
		var lastID int64
		var lastStatus int16
		err = q.QueryRow(ctx, `SELECT id, status FROM po_statements WHERE po_id = $1 AND is_final AND status <> $2 ORDER BY created_at DESC LIMIT 1`,
			p.ID, enum.POStmtVoided).Scan(&lastID, &lastStatus)
		if err != nil && !db.IsNoRows(err) {
			return 0, err
		}
		if err == nil && lastStatus == enum.POStmtPendingConfirm {
			old, err := GetStatement(ctx, q, lastID, true)
			if err != nil {
				return 0, err
			}
			if _, err := mergeFinal(ctx, q, p, old, confirmDays, now); err != nil {
				return 0, err
			}
			return 1, nil
		}
		var unpaid bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_statements WHERE po_id = $1 AND status IN ($2, $3, $4, $5))`,
			p.ID, enum.POStmtPendingConfirm, enum.POStmtConfirmed, enum.POStmtDisputed, enum.POStmtInvoiced).Scan(&unpaid); err != nil || unpaid {
			return 0, err
		}
	}
	x, err := issueFinal(ctx, q, p, confirmDays, now)
	if err != nil || x == nil {
		return 0, err
	}
	return 1, nil
}

// wholeFenUnclaimed 报告对账单范围内的单子在 finalFrom 之后有没有单笔达到一分、还没被期末对账单算过的台账。
// 有的话不能随尾差抹零了结（供应商要在对账单上看到它），tryClose 不关单，交给 finalDue 出期末对账单（审查修正）。
func wholeFenUnclaimed(ctx context.Context, q db.Querier, p *PO) (bool, error) {
	if !statementScope(p) {
		return false, nil
	}
	from, err := finalFrom(ctx, q, p)
	if err != nil {
		return false, err
	}
	var ok bool
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM po_ledger l WHERE l.po_id = $1 AND l.created_at >= $2 AND l.kind = ANY($3)
		AND abs(l.payable_delta) >= $4 AND NOT EXISTS (SELECT 1 FROM po_stmt_claims c WHERE c.ledger_id = l.id))`, p.ID, from, stmtKinds, fen).Scan(&ok)
	return ok, err
}

// roundOffTails 关单前把不足一分的预付余额、应付余额、追偿应收抹到 0（调用方已确认都不足一分、付款批次和对账单都已结清）。
// 对账单范围内的单子，还没被期末对账单算过的台账一并记认领（statement_id 为空 = 随抹零了结），之后补出的期末对账单不再算它们；
// 调用方（tryClose）已用 wholeFenUnclaimed 确认这些台账单笔都不足一分，整分的往来一定会出现在某张对账单上。
func roundOffTails(ctx context.Context, q db.Querier, p *PO, now time.Time) error {
	if statementScope(p) {
		from, err := finalFrom(ctx, q, p)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO po_stmt_claims (ledger_id, statement_id, po_id)
			SELECT l.id, NULL, l.po_id FROM po_ledger l WHERE l.po_id = $1 AND l.created_at >= $2 AND l.kind = ANY($3)
			AND NOT EXISTS (SELECT 1 FROM po_stmt_claims c WHERE c.ledger_id = l.id)`, p.ID, from, stmtKinds); err != nil {
			return err
		}
	}
	if p.PrepayBalance != 0 || p.PayableBalance != 0 {
		a, pd := -p.PrepayBalance, -p.PayableBalance
		note := fmt.Sprintf("关单尾差抹零：预付余额 %s 元、应付余额 %s 元（不足一分）",
			money.FormatYuan(money.Micros(p.PrepayBalance), 6), money.FormatYuan(money.Micros(p.PayableBalance), 6))
		if err := ledger(ctx, q, p.ID, enum.POLedRoundOff, a, pd, 0, 0, "po", p.ID, 0, note); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE purchase_orders SET prepay_balance = 0, payable_balance = 0, prepay_round_off = prepay_round_off + $2,
			payable_round_off = payable_round_off + $3 WHERE id = $1`, p.ID, a, pd); err != nil {
			return err
		}
		before := map[string]any{"prepay_balance_micros": p.PrepayBalance, "payable_balance_micros": p.PayableBalance}
		p.PrepayBalance, p.PayableBalance = 0, 0
		p.PrepayRoundOff += a
		p.PayableRoundOff += pd
		if err := event(ctx, q, p.ID, 0, 0, "tail_round_off", enum.ActorSystem, 0, note); err != nil {
			return err
		}
		if err := audit.Write(ctx, q, audit.Entry{ActorType: enum.ActorSystem, Action: "purchase_order.round_off", ObjectType: "purchase_order",
			ObjectID: ids.Format(ids.PurchaseOrder, p.ID), Before: before,
			After: map[string]any{"prepay_balance_micros": 0, "payable_balance_micros": 0, "prepay_delta_micros": a, "payable_delta_micros": pd}}); err != nil {
			return err
		}
	}
	// 生效扣款里不足一分的追偿应收（兜底；扣款、收回都按整分记，正常不会出现）
	rows, err := q.Query(ctx, `SELECT id, deduction_no, to_receivable - recovered FROM po_deductions WHERE po_id = $1 AND status = $2
		AND to_receivable - recovered > 0 AND to_receivable - recovered < $3 ORDER BY id FOR UPDATE`, p.ID, enum.PODedEffective, fen)
	if err != nil {
		return err
	}
	type tail struct {
		id  int64
		no  string
		amt int64
	}
	var tails []tail
	for rows.Next() {
		var t tail
		if err := rows.Scan(&t.id, &t.no, &t.amt); err != nil {
			rows.Close()
			return err
		}
		tails = append(tails, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range tails {
		if _, err := q.Exec(ctx, `INSERT INTO po_recovery_ledger (id, deduction_id, supplier_id, kind, amount, ref_type, ref_id, note)
			VALUES ($1, $2, $3, $4, $5, 'po', $6, $7)`, ids.New(), t.id, p.SupplierID, enum.PORecRoundOff, -t.amt, p.ID, "关单尾差抹零（不足一分）"); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE po_deductions SET recovered = recovered + $2 WHERE id = $1`, t.id, t.amt); err != nil {
			return err
		}
		note := fmt.Sprintf("扣款单 %s 追偿应收尾差 %s 元抹零（不足一分）", t.no, money.FormatYuan(money.Micros(t.amt), 6))
		if err := event(ctx, q, p.ID, 0, 0, "tail_round_off", enum.ActorSystem, 0, note); err != nil {
			return err
		}
		if err := audit.Write(ctx, q, audit.Entry{ActorType: enum.ActorSystem, Action: "po_deduction.round_off", ObjectType: "po_deduction",
			ObjectID: ids.Format(ids.PODeduction, t.id), Before: map[string]any{"outstanding_micros": t.amt},
			After: map[string]any{"outstanding_micros": 0}}); err != nil {
			return err
		}
	}
	_ = now
	return nil
}

// legacyTailFix（任务，一次性）：迁移时已结清 / 已终止的存量单子在这一轮按新规则处理完后（monitorOne 里先跑了关单与期末对账单），
// 在时间线写一条说明，清掉标记。
func legacyTailFix(ctx context.Context, q db.Querier, p *PO, finals int) error {
	if !p.LegacyTailFix {
		return nil
	}
	var note string
	switch {
	case p.Status == enum.POClosed:
		note = "不足一分的尾差已抹零，采购单已关闭"
	case finals > 0:
		note = "已补出期末采购对账单，付清后关闭"
	default:
		note = fmt.Sprintf("预付余额 ¥%s、应付余额 ¥%s 按原流程结清后关闭",
			money.FormatYuan(money.Micros(p.PrepayBalance), 6), money.FormatYuan(money.Micros(p.PayableBalance), 6))
	}
	if _, err := q.Exec(ctx, `UPDATE purchase_orders SET legacy_tail_fix = false WHERE id = $1`, p.ID); err != nil {
		return err
	}
	p.LegacyTailFix = false
	return event(ctx, q, p.ID, 0, 0, "legacy_tail_fix", enum.ActorSystem, 0, note)
}
