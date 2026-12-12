package procurement

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"log/slog"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/settlement"
)

// 追偿应收与开放市场收入暂挂联动（方案 9.3）：
//
//	供应商有未结追偿应收（生效扣款单的 to_receivable − recovered 之和）时，按金额暂挂他在开放市场的应结收入：
//	复用 settlement_entries.hold_flags，新位 po_recovery（不另造暂挂机制）。已挂的优先留着，不够再补挂（最早到期的已过账明细先挂），直到合计 ≥ 未结追偿应收；
//	已锁定、已付款对账单里的明细不动（锁定后金额不变）。已挂的优先留着，追偿收回后按新的未结金额重算，多出来的从最早的开始解除（ReleaseHold 照常转可用）。
//	任何时刻：procurement.monitor 每分钟对「有未结追偿应收或有 po_recovery 暂挂」的供应商重算一次（新成交进来也会被补挂）。
//
//	财务可把暂挂额直接抵扣追偿（POST /api/admin/po-deductions/{id}/offset source=hold）：按整条消耗最早到期的暂挂明细（见 offsetHold），
//	写负数卖家侧调整明细（settlement 的 type = adjustment，只从 pending 扣），追偿台账记 hold_offset，再重算暂挂。
//	抵扣（暂挂、保证金）都扣掉在途的追偿收款登记；保证金抵扣扣掉在途的保证金退还批次。
//	卖家资金恒等式（settlement.invariants）不受影响：调整明细计入 Σ seller_income。
//	保证金抵扣（source=deposit）：从该供应商各采购单收取的履约保证金里扣（本单优先），seller_balances.deposit 记「保证金退还」类型流水
//	（ref_type = po_recovery），恒等式同样成立。

// holdSvc 是事务内调 settlement 暂挂用的 Service（AddHold / ReleaseHold 只用事务和时钟）。
func holdSvc(now time.Time) *settlement.Service {
	return &settlement.Service{Clock: clock.NewFake(now), Log: slog.Default()}
}

// recoveryOutstanding 是供应商全部未结追偿应收。
func recoveryOutstanding(ctx context.Context, q db.Querier, supplierID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(to_receivable - recovered), 0) FROM po_deductions WHERE supplier_id = $1 AND status = $2 AND recovered < to_receivable`,
		supplierID, enum.PODedEffective).Scan(&v)
	return v, err
}

// syncRecoveryHolds 按未结追偿应收重算供应商开放市场收入的 po_recovery 暂挂（同一事务）。
//
// 挑选顺序：已挂的优先留着（从新到旧算进覆盖额），不够再补挂——先挂已过账、还在观察期的（最早到期的先挂，钱就在 pending 里），
// 再挂还没过账的（从旧到新），最后才把已转可用、未出单的拉回来（从新到旧）。追偿额不变时已挂的一条都不动，
// 不会因为新成交进来就把旧暂挂换掉（原来按「最新的先挂」每分钟重选，旧明细被挤出后到期照常转可用，等于没扣住）。
// 追偿收回后多出来的按同一顺序从后往前解除（最早挂的、最早到期的先放）。
func syncRecoveryHolds(ctx context.Context, tx pgx.Tx, supplierID int64, now time.Time) error {
	owed, err := recoveryOutstanding(ctx, tx, supplierID)
	if err != nil {
		return err
	}
	st := holdSvc(now)
	// 已挂的（不论在哪张对账单里）
	rows, err := tx.Query(ctx, `SELECT id FROM settlement_entries WHERE seller_id = $1 AND (hold_flags & $2) <> 0 AND status <> $3 ORDER BY id`,
		supplierID, enum.HoldPORecovery, enum.EntryReversed)
	if err != nil {
		return err
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	keep := map[int64]bool{}
	var covered int64
	if owed > 0 {
		// 候选：没冲正的成交 / 探针明细（以及暂挂抵扣留下的余额调整明细，见 offsetHold），不在已锁定 / 已付款对账单里。
		// 部分冲正过的也不要（全量回归发现）：按原收入计入覆盖额会高估背后的钱，且 offsetableCond 不让它抵扣，暂挂了也抵不了；
		// 挂上之后才被冲正的，下一次重算时解除、换没冲正的补挂。
		rows, err := tx.Query(ctx, `SELECT e.id, e.seller_income, (e.hold_flags & $2) <> 0 AS flagged FROM settlement_entries e
			WHERE e.seller_id = $1 AND (e.type IN ($3, $4) OR (e.type = $9 AND (e.hold_flags & $2) <> 0)) AND e.status <> $5 AND e.seller_income > 0
			  AND NOT EXISTS (SELECT 1 FROM settlement_entries r WHERE r.reverses_entry_id = e.id)
			  AND NOT EXISTS (SELECT 1 FROM po_hold_consumed c WHERE c.entry_id = e.id)
			  AND (e.statement_id IS NULL OR EXISTS (SELECT 1 FROM statements s WHERE s.id = e.statement_id AND s.status IN ($6, $7, $8)))
			ORDER BY flagged DESC,
			  CASE WHEN (e.hold_flags & $2) <> 0 THEN 0 WHEN e.posted_batch_id IS NOT NULL AND e.released_at IS NULL THEN 1
			       WHEN e.posted_batch_id IS NULL THEN 2 ELSE 3 END,
			  CASE WHEN (e.hold_flags & $2) <> 0 OR e.released_at IS NOT NULL THEN -e.id ELSE 0 END,
			  e.release_at NULLS LAST, e.id
			LIMIT 5000`, supplierID, enum.HoldPORecovery, enum.EntryDeal, enum.EntryProbe, enum.EntryReversed,
			enum.StatementPendingConfirm, enum.StatementConfirmed, enum.StatementDisputed, enum.EntryAdjustment)
		if err != nil {
			return err
		}
		type cand struct {
			id, income int64
			flagged    bool
		}
		cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
			var c cand
			return c, r.Scan(&c.id, &c.income, &c.flagged)
		})
		if err != nil {
			return err
		}
		for _, c := range cands {
			if covered >= owed {
				break
			}
			covered += c.income
			keep[c.id] = true
			if !c.flagged {
				if _, err := st.AddHold(ctx, tx, c.id, enum.HoldPORecovery); err != nil {
					return err
				}
			}
		}
	}
	// 不再需要的解除（从旧到新）
	for _, id := range held {
		if keep[id] {
			continue
		}
		if _, err := st.ReleaseHold(ctx, tx, id, enum.HoldPORecovery); err != nil {
			return err
		}
	}
	return nil
}

// offsetableCond 是可以拿来抵扣追偿的暂挂明细：只带 po_recovery 一个暂挂标记、已过账、还没转可用、不在对账单里、没被冲正过
// （部分冲正的明细转可用时要扣掉冲正部分，不拿来抵扣，避免两边重复）。$1 = 供应商，$2 = HoldPORecovery。
const offsetableCond = `e.seller_id = $1 AND e.hold_flags = $2 AND e.posted_batch_id IS NOT NULL AND e.released_at IS NULL
	AND e.statement_id IS NULL AND e.status IN (1, 2) AND e.type IN (1, 2, 6) AND e.seller_income > 0
	AND NOT EXISTS (SELECT 1 FROM settlement_entries r WHERE r.reverses_entry_id = e.id)
	AND NOT EXISTS (SELECT 1 FROM po_hold_consumed c WHERE c.entry_id = e.id)`

// heldPosted 是供应商可直接抵扣追偿的暂挂明细合计（暂挂抵扣的上限，见 offsetableCond）。
func heldPosted(ctx context.Context, q db.Querier, supplierID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(e.seller_income), 0) FROM settlement_entries e WHERE `+offsetableCond, supplierID, enum.HoldPORecovery).Scan(&v)
	return v, err
}

type offsetReq struct {
	Source string `json:"source"`        // hold | deposit
	Amount *int64 `json:"amount_micros"` // 缺省 = 能抵的最大额
	Note   string `json:"note"`
}

// POST /api/admin/po-deductions/{id}/offset（财务：用暂挂的开放市场收入或履约保证金抵扣追偿应收）
func (s *Service) handleDeductionOffset(w http.ResponseWriter, r *http.Request) error {
	var req offsetReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutateDeduction(w, r, true, "po_deduction.offset_"+req.Source, func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedEffective || d.Outstanding() <= 0 {
			return httpx.Conflict("这张扣款单没有未收回的追偿应收")
		}
		if req.Amount != nil && (*req.Amount <= 0 || !money.IsFenMultiple(money.Micros(*req.Amount))) {
			return httpx.BadRequest("金额须为正数且精确到分")
		}
		// 已登记、待复核（或待付、登记失败）的追偿收款那部分不再抵扣（否则复核通过时收款记不进账或多收的丢失）
		open, err := recoveryReceiptsOpen(ctx, tx, d.ID)
		if err != nil {
			return err
		}
		want := d.Outstanding() - open
		if want <= 0 {
			return httpx.Conflict(fmt.Sprintf("未收回的追偿应收都已有在途的收款登记（¥%s），请先处理那些登记", money.FormatYuan(money.Micros(open), 2)))
		}
		if req.Amount != nil {
			if *req.Amount > want {
				return httpx.Conflict(fmt.Sprintf("超过未收回的追偿应收 ¥%s（已扣掉在途的收款登记）", money.FormatYuan(money.Micros(want), 2)))
			}
			want = *req.Amount
		}
		switch req.Source {
		case "hold":
			return s.offsetHold(ctx, tx, p, d, want, req.Amount != nil, actor, req.Note, now)
		case "deposit":
			return s.offsetDeposit(ctx, tx, p, d, want, req.Amount != nil, actor, req.Note, now)
		}
		return httpx.BadRequest("source 取 hold、deposit")
	})
}

// offsetHold：把暂挂的开放市场收入抵扣追偿。exact 为真时必须抵足 want。
//
// 按整条明细「消耗」——最早到期的暂挂明细先用，被用到的明细整条从 pending 扣出（一条负数调整明细 −S），
// 明细本身标为已转可用（released_amount = 收入，但不再从 pending 搬钱：钱已经被调整明细扣走了，出单时「+收入 −S」相抵），
// 去掉暂挂标记；最后一条只用了一部分时，没用到的余额另记一条正数调整明细（+余额，到期时间同原明细，带 po_recovery 暂挂）。
// 这样暂挂明细的名义金额始终等于 pending 里真有的钱：原来只记一条 −amt 调整、被抵扣的明细照旧挂着，重算时旧明细被解除、
// 按 min(收入, pending) 把剩下的钱全转可用，留下的暂挂背后已经没有钱。
func (s *Service) offsetHold(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, want int64, exact bool, actor int64, note string, now time.Time) error {
	_, err := holdOffset(ctx, tx, p, d, want, exact, false, actor, note, now)
	return err
}

// holdOffset 是暂挂抵扣的实现，返回实际抵扣额。quiet（逾期自动抵扣）：可抵为 0 时返回 0、不报错。
func holdOffset(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, want int64, exact, quiet bool, actor int64, note string, now time.Time) (int64, error) {
	if err := syncRecoveryHolds(ctx, tx, d.SupplierID, now); err != nil { // 先补挂新进来的成交
		return 0, err
	}
	bal, err := settlement.Ledger{}.Lock(ctx, tx, d.SupplierID)
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `SELECT e.id, e.seller_income, e.release_at FROM settlement_entries e WHERE `+offsetableCond+`
		ORDER BY e.release_at NULLS LAST, e.id LIMIT 5000 FOR UPDATE OF e`, d.SupplierID, enum.HoldPORecovery)
	if err != nil {
		return 0, err
	}
	type ent struct {
		id, income int64
		releaseAt  *time.Time
	}
	ents, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ent, error) {
		var e ent
		return e, r.Scan(&e.id, &e.income, &e.releaseAt)
	})
	if err != nil {
		return 0, err
	}
	var held int64
	for _, e := range ents {
		held += e.income
	}
	amt := floorFen(min(want, held, bal.Pending))
	if quiet && amt <= 0 {
		return 0, nil
	}
	if amt <= 0 || (exact && amt < want) {
		return 0, httpx.Conflict(fmt.Sprintf("可抵扣的暂挂收入不足：已过账暂挂 ¥%s、待结算 ¥%s（未过账的成交下一次汇总后可抵）",
			money.FormatYuan(money.Micros(held), 2), money.FormatYuan(money.Micros(bal.Pending), 2)))
	}
	var used []int64
	var sum int64
	var last ent
	for _, e := range ents {
		if sum >= amt {
			break
		}
		used = append(used, e.id)
		sum += e.income
		last = e
	}
	rem := sum - amt
	// 先记余额（+rem）再扣整条（−sum）：pending 净减 amt，不会因为先扣整条而越过 pending 走到 10.6 的后续科目
	if rem > 0 {
		rid, err := settlement.Ledger{}.Adjust(ctx, tx, d.SupplierID, enum.SAPending, rem, enum.RefPORecovery, d.ID, now)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET release_at = COALESCE($2, release_at) WHERE id = $1`, rid, last.releaseAt); err != nil {
			return 0, err
		}
		if _, err := holdSvc(now).AddHold(ctx, tx, rid, enum.HoldPORecovery); err != nil {
			return 0, err
		}
	}
	eid, err := settlement.Ledger{}.Adjust(ctx, tx, d.SupplierID, enum.SAPending, -sum, enum.RefPORecovery, d.ID, now)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET hold_flags = hold_flags & ~$2::smallint, released_at = $3, released_amount = seller_income,
		status = $4 WHERE id = ANY($1)`, used, enum.HoldPORecovery, now, enum.EntryReleased); err != nil {
		return 0, err
	}
	rid, err := recLedgerID(ctx, tx, d, enum.PORecHoldOffset, amt, "settlement_entry", eid, strings.TrimSpace("暂挂收入抵扣 "+note), actor)
	if err != nil {
		return 0, err
	}
	// 记下整条消耗掉的明细，追偿重算不再把它们挂回去、也不再抵扣（否则同一笔收入会被扣两次）
	if _, err := tx.Exec(ctx, `INSERT INTO po_hold_consumed (entry_id, deduction_id, recovery_ledger_id, amount, created_at)
		SELECT e.id, $2, $3, e.seller_income, $4 FROM settlement_entries e WHERE e.id = ANY($1)`, used, d.ID, rid, now); err != nil {
		return 0, err
	}
	if err := event(ctx, tx, p.ID, 0, 0, "recovery_hold_offset", actorType(actor), actor,
		fmt.Sprintf("%s 用暂挂的开放市场收入抵扣 ¥%s", d.No, money.FormatYuan(money.Micros(amt), 2))); err != nil {
		return 0, err
	}
	if err := syncRecoveryHolds(ctx, tx, d.SupplierID, now); err != nil {
		return 0, err
	}
	return amt, closeAfterStmtRecovery(ctx, tx, p, d, now)
}

// closeAfterStmtRecovery：对账单负净额转成的追偿、退款逾期转成的追偿收回后，终止 / 结清中的采购单按现有规则尝试关单（任务每分钟也会试）。
func closeAfterStmtRecovery(ctx context.Context, q db.Querier, p *PO, d *Deduction, now time.Time) error {
	if !d.systemRecovery() || d.Outstanding() > 0 {
		return nil
	}
	_, err := tryClose(ctx, q, p, now)
	return err
}

// offsetDeposit：用供应商的履约保证金抵扣追偿（本单收的优先，其次该供应商其他采购单按 ID 顺序）。
func (s *Service) offsetDeposit(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, want int64, exact bool, actor int64, note string, now time.Time) error {
	_, err := depositOffset(ctx, tx, p, d, want, exact, false, actor, note, now)
	return err
}

// poEnded 报告采购单是否已结束（结清中、已终止、已关闭、已取消）：逾期自动抵扣只动这些单子的保证金。
func poEnded(st int16) bool {
	switch st {
	case enum.POSettling, enum.POTerminated, enum.POClosed, enum.POCanceled:
		return true
	}
	return false
}

// depositOffset 是保证金抵扣的实现，返回实际抵扣额。endedOnly（逾期自动抵扣）：只用已结束采购单的保证金——
// 执行中的单子的保证金还在担保那张单，自动扣了会让它保证金不足、卡住下一批预付；可抵为 0 时返回 0、不报错。
func depositOffset(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, want int64, exact, endedOnly bool, actor int64, note string, now time.Time) (int64, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM purchase_orders WHERE supplier_id = $1 AND id <> $2 AND deposit_received - deposit_used - deposit_refunded > 0
		AND (NOT $3 OR status IN ($4, $5, $6, $7)) ORDER BY id`,
		d.SupplierID, p.ID, endedOnly, enum.POSettling, enum.POTerminated, enum.POClosed, enum.POCanceled)
	if err != nil {
		return 0, err
	}
	others, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	var pos []*PO
	if !endedOnly || poEnded(p.Status) {
		pos = append(pos, p)
	}
	for _, id := range others {
		x, err := GetPO(ctx, tx, id, true)
		if err != nil {
			return 0, err
		}
		pos = append(pos, x)
	}
	bal, err := settlement.Ledger{}.Lock(ctx, tx, d.SupplierID)
	if err != nil {
		return 0, err
	}
	// 在途的保证金退还批次那部分已经许给供应商，不再拿来抵扣
	poIDs := make([]int64, len(pos))
	for i, x := range pos {
		poIDs[i] = x.ID
	}
	refunding, err := depositRefundOpen(ctx, tx, poIDs)
	if err != nil {
		return 0, err
	}
	usable := func(x *PO) int64 { return max(x.DepositHeld()-refunding[x.ID], 0) }
	var avail int64
	for _, x := range pos {
		avail += usable(x)
	}
	amt := floorFen(min(want, avail, bal.Deposit))
	if endedOnly && amt <= 0 {
		return 0, nil
	}
	if amt <= 0 || (exact && amt < want) {
		return 0, httpx.Conflict(fmt.Sprintf("可抵扣的履约保证金不足：采购单保证金 ¥%s（已扣掉在途的退还批次）、卖家保证金科目 ¥%s",
			money.FormatYuan(money.Micros(avail), 2), money.FormatYuan(money.Micros(bal.Deposit), 2)))
	}
	left := amt
	for _, x := range pos {
		take := min(left, usable(x))
		if take <= 0 {
			continue
		}
		rid, err := recLedgerID(ctx, tx, d, enum.PORecDeposit, take, "po_deposit", x.ID, strings.TrimSpace("履约保证金抵扣 "+note), actor)
		if err != nil {
			return 0, err
		}
		if _, err := settlement.PostDeposit(ctx, tx, d.SupplierID, -take, enum.RefPORecovery, rid); err != nil {
			if errors.Is(err, settlement.ErrInsufficient) {
				return 0, httpx.Conflict("卖家保证金科目余额不足")
			}
			return 0, err
		}
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET deposit_used = deposit_used + $2, version = version + 1 WHERE id = $1`, x.ID, take); err != nil {
			return 0, err
		}
		x.DepositUsed += take
		if err := event(ctx, tx, x.ID, 0, 0, "deposit_used", actorType(actor), actor,
			fmt.Sprintf("履约保证金 ¥%s 抵扣扣款单 %s 的追偿", money.FormatYuan(money.Micros(take), 2), d.No)); err != nil {
			return 0, err
		}
		left -= take
		if left == 0 {
			break
		}
	}
	if err := syncRecoveryHolds(ctx, tx, d.SupplierID, now); err != nil {
		return 0, err
	}
	return amt, closeAfterStmtRecovery(ctx, tx, p, d, now)
}

// actorType 是时间线的操作人类型：actor = 0 是系统任务（逾期自动抵扣），否则是后台员工。
func actorType(actor int64) int16 {
	if actor == 0 {
		return enum.ActorSystem
	}
	return enum.ActorStaff
}

type receiptReq struct {
	Amount int64 `json:"amount_micros"`
	RegisterInput
}

// POST /api/admin/po-deductions/{id}/receipts（财务：登记供应商支付的追偿款；超 po_payment_review_threshold 进待复核）
func (s *Service) handleDeductionReceipt(w http.ResponseWriter, r *http.Request) error {
	var req receiptReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	th := settingInt(r.Context(), s.d.Settings, "po_payment_review_threshold", 50_000_000_000)
	return s.mutateDeduction(w, r, true, "po_deduction.receipt", func(ctx context.Context, tx pgx.Tx, p *PO, d *Deduction, actor int64, role int16, now time.Time) error {
		if d.Status != enum.PODedEffective {
			return httpx.Conflict("扣款单未生效")
		}
		if req.Amount <= 0 || !money.IsFenMultiple(money.Micros(req.Amount)) {
			return httpx.BadRequest("金额须为正数且精确到分")
		}
		open, err := recoveryReceiptsOpen(ctx, tx, d.ID)
		if err != nil {
			return err
		}
		if req.Amount+open > d.Outstanding() {
			return httpx.Conflict(fmt.Sprintf("超过未收回的追偿应收 ¥%s（含待复核的登记）", money.FormatYuan(money.Micros(d.Outstanding()-open), 2)))
		}
		pid, err := insertPaymentID(ctx, tx, p.ID, enum.POPayRecovery, req.Amount, enum.POPayDue, &now, "追偿收款 "+d.No, 0)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE po_payments SET deduction_id = $2 WHERE id = $1`, pid, d.ID); err != nil {
			return err
		}
		x, err := GetPayment(ctx, tx, pid, true)
		if err != nil {
			return err
		}
		_, err = register(ctx, tx, p, x, actor, req.RegisterInput, th, now)
		return err
	})
}

// recoveryReceiptsOpen 是扣款单在途（待付、待复核、登记失败）的追偿收款登记合计。
func recoveryReceiptsOpen(ctx context.Context, q db.Querier, deductionID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM po_payments WHERE deduction_id = $1 AND kind = $2 AND status IN ($3, $4, $5)`,
		deductionID, enum.POPayRecovery, enum.POPayDue, enum.POPayPendingReview, enum.POPayFailed).Scan(&v)
	return v, err
}

// applyRecoveryReceipt：追偿收款到账生效（apply 调）。登记时「本次 + 在途 ≤ 未收回」、抵扣时扣掉在途登记，所以到账金额不会超过未收回额。
func applyRecoveryReceipt(ctx context.Context, q pgx.Tx, p *PO, x *Payment, now time.Time) error {
	var did int64
	if err := q.QueryRow(ctx, `SELECT deduction_id FROM po_payments WHERE id = $1`, x.ID).Scan(&did); err != nil {
		return err
	}
	d, err := GetDeduction(ctx, q, did, true)
	if err != nil {
		return err
	}
	amt := min(x.Amount, d.Outstanding())
	if amt <= 0 {
		return httpx.Conflict("追偿应收已收回，不能重复登记")
	}
	if err := recLedger(ctx, q, d, enum.PORecCash, amt, "po_payment", x.ID, "供应商付款", 0); err != nil {
		return err
	}
	if err := event(ctx, q, p.ID, 0, 0, "recovery_received", enum.ActorSystem, 0, d.No+" 追偿收款 "+paymentLabel(x)); err != nil {
		return err
	}
	if err := syncRecoveryHolds(ctx, q, d.SupplierID, now); err != nil {
		return err
	}
	return closeAfterStmtRecovery(ctx, q, p, d, now)
}

// GET /api/admin/procurement/recovery?supplier_id=：供应商的追偿应收汇总（未结金额、暂挂中的开放市场收入、可抵扣的保证金）
func (s *Service) handleRecoverySummary(w http.ResponseWriter, r *http.Request) error {
	uid, err := ids.Parse(ids.User, r.URL.Query().Get("supplier_id"))
	if err != nil {
		return httpx.BadRequest("supplier_id 必填")
	}
	ctx := r.Context()
	o, err := recoverySummary(ctx, s.d.DB, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, o)
	return nil
}

// RecoverySummary 是供应商的追偿概况。
type RecoverySummary struct {
	SupplierID  string `json:"supplier_id"`
	Outstanding int64  `json:"outstanding_micros"`  // 未结追偿应收
	Held        int64  `json:"held_micros"`         // 带 po_recovery 暂挂的开放市场明细合计
	HeldPosted  int64  `json:"held_posted_micros"`  // 其中已过账、可直接抵扣的
	DepositHeld int64  `json:"deposit_held_micros"` // 各采购单收取、尚未抵扣或退还的保证金
	Deposit     int64  `json:"seller_deposit_micros"`
}

func recoverySummary(ctx context.Context, q db.Querier, uid int64) (RecoverySummary, error) {
	o := RecoverySummary{SupplierID: ids.Format(ids.User, uid)}
	var err error
	if o.Outstanding, err = recoveryOutstanding(ctx, q, uid); err != nil {
		return o, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(seller_income), 0) FROM settlement_entries WHERE seller_id = $1 AND (hold_flags & $2) <> 0 AND status <> $3`,
		uid, enum.HoldPORecovery, enum.EntryReversed).Scan(&o.Held); err != nil {
		return o, err
	}
	if o.HeldPosted, err = heldPosted(ctx, q, uid); err != nil {
		return o, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(deposit_received - deposit_used - deposit_refunded), 0) FROM purchase_orders WHERE supplier_id = $1`, uid).
		Scan(&o.DepositHeld); err != nil {
		return o, err
	}
	b, err := settlement.GetBalances(ctx, q, uid)
	if err != nil {
		return o, err
	}
	o.Deposit = b.Deposit
	return o, nil
}

var _ = http.MethodGet
