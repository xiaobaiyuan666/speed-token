package settlement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 卖出收入台账。
//
// 科目：pending 待结算、payable 可用、requested 结算申请中、settled 已结、transferred 已转入余额、debt 欠款、deposit 保证金。
// seller_ledgers 只追加，seller_balances 是汇总值（同一事务里加行锁更新）。除 debt 外的科目不允许为负。
//
// 资金恒等式（settlement.invariants 每日核对）：
//
//	pending + payable + requested + settled + transferred + deposit − debt
//	  = Σ 已过账明细的 seller_income + Σ 保证金登记（缴纳 − 退还）+ Σ 直接调整科目的卖家侧调账（debt、deposit，ref_type = adjustment）
//
// pending、payable 的卖家侧调账生成 type = adjustment 的结算明细（计入第一项），见 Ledger.Adjust。
//
// 科目间转移（观察期届满、结算申请占用与释放、付款、转入余额、欠款抵扣、对账单小计为负转欠款）都不改变左边的合计。
//
// 「可用」中已被未付款对账单收录的部分叫「已占用」（committed）；随时转、冲正扣回只能动「未占用」的 payable（free）。

// Balances 是卖家各科目余额（微元）。
type Balances struct {
	Pending     int64 `json:"pending_micros"`
	Payable     int64 `json:"payable_micros"`
	Requested   int64 `json:"requested_micros"`
	Settled     int64 `json:"settled_micros"`
	Transferred int64 `json:"transferred_micros"`
	Debt        int64 `json:"debt_micros"`
	Deposit     int64 `json:"deposit_micros"`
}

// ErrInsufficient 表示科目余额不足。与 wallet.ErrInsufficient 是同一个值，钱包按它判断。
var ErrInsufficient = wallet.ErrInsufficient

var accountCol = map[int16]string{
	enum.SAPending: "pending", enum.SAPayable: "payable", enum.SARequested: "requested", enum.SASettled: "settled",
	enum.SATransferred: "transferred", enum.SADebt: "debt", enum.SADeposit: "deposit",
}

func (b *Balances) ptr(account int16) *int64 {
	switch account {
	case enum.SAPending:
		return &b.Pending
	case enum.SAPayable:
		return &b.Payable
	case enum.SARequested:
		return &b.Requested
	case enum.SASettled:
		return &b.Settled
	case enum.SATransferred:
		return &b.Transferred
	case enum.SADebt:
		return &b.Debt
	case enum.SADeposit:
		return &b.Deposit
	}
	return nil
}

const balCols = `pending, payable, requested, settled, transferred, debt, deposit`

func scanBalances(row pgx.Row) (Balances, error) {
	var b Balances
	err := row.Scan(&b.Pending, &b.Payable, &b.Requested, &b.Settled, &b.Transferred, &b.Debt, &b.Deposit)
	return b, err
}

// lockBalances 锁住卖家余额行（不存在先建）。同一事务里多个卖家时调用方按 seller_id 升序加锁。
func lockBalances(ctx context.Context, tx pgx.Tx, sellerID int64) (Balances, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO seller_balances (seller_id) VALUES ($1) ON CONFLICT (seller_id) DO NOTHING`, sellerID); err != nil {
		return Balances{}, err
	}
	return scanBalances(tx.QueryRow(ctx, `SELECT `+balCols+` FROM seller_balances WHERE seller_id = $1 FOR UPDATE`, sellerID))
}

// readBalances 读已过账的余额（不加锁）。
func readBalances(ctx context.Context, q db.Querier, sellerID int64) (Balances, error) {
	b, err := scanBalances(q.QueryRow(ctx, `SELECT `+balCols+` FROM seller_balances WHERE seller_id = $1`, sellerID))
	if db.IsNoRows(err) {
		return Balances{}, nil
	}
	return b, err
}

// book 是一次事务内对一个卖家余额行的记账；调用前必须已 lockBalances。
type book struct {
	tx       pgx.Tx
	sellerID int64
	bal      Balances
}

func openBook(ctx context.Context, tx pgx.Tx, sellerID int64) (*book, error) {
	b, err := lockBalances(ctx, tx, sellerID)
	if err != nil {
		return nil, err
	}
	return &book{tx: tx, sellerID: sellerID, bal: b}, nil
}

// post 记一条流水并更新余额行。amount 为 0 时不记。
func (k *book) post(ctx context.Context, account, typ int16, amount int64, refType int16, refID int64) error {
	if amount == 0 {
		return nil
	}
	col, ok := accountCol[account]
	if !ok {
		return fmt.Errorf("settlement: 未知科目 %d", account)
	}
	p := k.bal.ptr(account)
	next := *p + amount
	if next < 0 && account != enum.SADebt {
		return ErrInsufficient
	}
	if next < 0 {
		return fmt.Errorf("settlement: 欠款不能为负")
	}
	if _, err := k.tx.Exec(ctx, fmt.Sprintf(`UPDATE seller_balances SET %[1]s = $2, version = version + 1 WHERE seller_id = $1`, col),
		k.sellerID, next); err != nil {
		return err
	}
	if _, err := k.tx.Exec(ctx, `INSERT INTO seller_ledgers (id, seller_id, account, type, amount, balance_after, ref_type, ref_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, ids.New(), k.sellerID, account, typ, amount, next, refType, refID); err != nil {
		return err
	}
	*p = next
	return nil
}

// move 在两个科目之间转移 amount（> 0）。
func (k *book) move(ctx context.Context, from, to int16, amount int64, typ, refType int16, refID int64) error {
	if amount < 0 {
		return errors.New("settlement: 转移金额不能为负")
	}
	if amount == 0 {
		return nil
	}
	if err := k.post(ctx, from, typ, -amount, refType, refID); err != nil {
		return err
	}
	return k.post(ctx, to, typ, amount, refType, refID)
}

// committed 返回已被未付款对账单占用的 payable：status 待确认、已确认、有异议、已锁定，且未被进行中的结算申请占用（申请占用的已转到 requested）。
func committed(ctx context.Context, q db.Querier, sellerID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(s.payable_amount), 0) FROM statements s
		WHERE s.seller_id = $1 AND s.status IN ($2, $3, $4, $5)
		  AND NOT EXISTS (SELECT 1 FROM settlement_requests r WHERE r.seller_id = s.seller_id AND s.id = ANY(r.statement_ids)
		                   AND r.status IN ($6, $7, $8, $9))`,
		sellerID, enum.StatementPendingConfirm, enum.StatementConfirmed, enum.StatementDisputed, enum.StatementLocked,
		enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed).Scan(&v)
	return v, err
}

// committedNetOfHolds 是不变量 payable_covers_statements 用的占用额：同 committed，但未锁定的对账单
// （待确认、已确认、有异议）扣掉单内成交、探针明细「出单后已不在 payable 里」的部分：
//
//	每条明细的缺口 = max(0, 成交收入 + 同单里冲正它的部分 − 现在留在 payable 的金额)
//	现在留在 payable 的金额 = released_at 为空（被暂挂退回 pending）时 0，否则 released_amount
//
// AddHold 对未锁定对账单里已转可用的明细会把钱从 payable 退回 pending（锁定前关联交易命中、争议、风控扫描），
// 而对账单金额要等财务「剔除并重出」才变；这段时间 payable 本来就该比原单金额少，不是账错。
// 暂挂期间该明细再被冲正（关联交易确认 reversePair、争议全额退款）时，冲正行不进本单（statement_id 为空），
// cascade 先从 pending 扣回（钱正好在 pending），payable 仍少这一笔：明细状态变成已冲正、之后还可能被 ReleaseDue 以 0 元「转可用」，
// 所以不能按状态或 released_at 判断，只能按「留在 payable 的金额」算（原写法排除了已冲正明细，冲正后照样误报）。
// 正常出单的明细 released_amount = 成交收入，缺口为 0；出单前就随原明细一起转的冲正在同一张单里，缺口也 ≤ 0。
// 资金操作（cascade、随时转）仍用 committed 按原单金额全额占用，更保守；只有不变量按扣掉缺口后的口径比。
func committedNetOfHolds(ctx context.Context, q db.Querier, sellerID int64) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(GREATEST(0, s.payable_amount - CASE WHEN s.status IN ($2, $3, $4) THEN
		    COALESCE((SELECT sum(GREATEST(0, e.seller_income
		                  + COALESCE((SELECT sum(r.seller_income) FROM settlement_entries r
		                      WHERE r.reverses_entry_id = e.id AND r.type = 3 AND r.statement_id = s.id), 0)
		                  - CASE WHEN e.released_at IS NULL THEN 0 ELSE e.released_amount END))
		              FROM settlement_entries e
		              WHERE e.statement_id = s.id AND e.type IN (1, 2)
		                AND (e.released_at IS NULL OR e.released_amount < e.seller_income)), 0)
		  ELSE 0 END)), 0)
		FROM statements s
		WHERE s.seller_id = $1 AND s.status IN ($2, $3, $4, $5)
		  AND NOT EXISTS (SELECT 1 FROM settlement_requests r WHERE r.seller_id = s.seller_id AND s.id = ANY(r.statement_ids)
		                   AND r.status IN ($6, $7, $8, $9))`,
		sellerID, enum.StatementPendingConfirm, enum.StatementConfirmed, enum.StatementDisputed, enum.StatementLocked,
		enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed).Scan(&v)
	return v, err
}

// cascade 依次从 pending、未占用的 payable 和 deposit 扣回 amount（> 0），不足部分记入 debt。返回各科目扣回的金额。
func (k *book) cascade(ctx context.Context, amount int64, refType int16, refID int64) (split Split, err error) {
	if amount <= 0 {
		return split, nil
	}
	used, err := committed(ctx, k.tx, k.sellerID)
	if err != nil {
		return split, err
	}
	rest := amount
	split.FromPending = min(rest, max(0, k.bal.Pending))
	rest -= split.FromPending
	split.FromPayable = min(rest, max(0, k.bal.Payable-used))
	rest -= split.FromPayable
	split.FromDeposit = min(rest, max(0, k.bal.Deposit))
	rest -= split.FromDeposit
	split.ToDebt = rest
	for _, it := range []struct {
		acct int16
		v    int64
	}{{enum.SAPending, -split.FromPending}, {enum.SAPayable, -split.FromPayable}, {enum.SADeposit, -split.FromDeposit}, {enum.SADebt, split.ToDebt}} {
		if err := k.post(ctx, it.acct, enum.SLReversal, it.v, refType, refID); err != nil {
			return split, err
		}
	}
	return split, nil
}

// Split 是一笔冲正的扣回拆分（settlement_reversal_splits）。
type Split struct {
	FromPending int64 `json:"from_pending_micros"`
	FromPayable int64 `json:"from_payable_micros"`
	FromDeposit int64 `json:"from_deposit_micros"`
	ToDebt      int64 `json:"to_debt_micros"`
}

// ---- 导出给其他模块（wallet 的收入转余额、卖家侧调账）----

// GetBalances 返回卖家余额：已过账的汇总值 + 未过账明细（「查询余额 = 汇总值 + 未汇总明细之和」）。
// 未过账的正数明细计入 pending；未过账的冲正按过账时的扣回顺序先抵 pending，不足部分从 payable 显示扣减（只是展示口径）。
func GetBalances(ctx context.Context, q db.Querier, sellerID int64) (Balances, error) {
	b, err := readBalances(ctx, q, sellerID)
	if err != nil {
		return b, err
	}
	var pos, neg int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(sum(seller_income) FILTER (WHERE seller_income > 0), 0),
		COALESCE(-sum(seller_income) FILTER (WHERE seller_income < 0), 0)
		FROM settlement_entries WHERE seller_id = $1 AND posted_batch_id IS NULL`, sellerID).Scan(&pos, &neg); err != nil {
		return b, err
	}
	b.Pending += pos
	take := min(neg, b.Pending)
	b.Pending -= take
	b.Payable = max(0, b.Payable-(neg-take))
	return b, nil
}

// FreePayable 返回可用收入中未被任何对账单收录、未被结算申请占用的部分（随时转的上限）。不加锁。
func FreePayable(ctx context.Context, q db.Querier, sellerID int64) (int64, error) {
	b, err := readBalances(ctx, q, sellerID)
	if err != nil {
		return 0, err
	}
	used, err := committed(ctx, q, sellerID)
	if err != nil {
		return 0, err
	}
	return max(0, b.Payable-used), nil
}

// Ledger 实现 wallet.IncomeLedger（收入转余额、卖家侧调账在 wallet 的事务里调用）。init 里注册给 wallet。
type Ledger struct{}

var _ wallet.IncomeLedger = Ledger{}

func toWallet(b Balances) wallet.IncomeBalances {
	return wallet.IncomeBalances{Pending: b.Pending, Payable: b.Payable, Requested: b.Requested, Settled: b.Settled,
		Transferred: b.Transferred, Debt: b.Debt, Deposit: b.Deposit}
}

// Balances 读余额（不加锁）。
// 另填 ProbePending（待结算里的验真补偿，只是展示口径，见 ProbeInPending）。
func (Ledger) Balances(ctx context.Context, q db.Querier, sellerID int64) (wallet.IncomeBalances, error) {
	b, err := GetBalances(ctx, q, sellerID)
	if err != nil {
		return toWallet(b), err
	}
	out := toWallet(b)
	out.ProbePending, err = ProbeInPending(ctx, q, sellerID, b.Pending)
	return out, err
}

// Lock 锁住卖家余额行。返回的 Payable 是「未占用」的可用额（随时转只能动这部分；整单转先 MarkStatementTransferred 释放占用）。
func (Ledger) Lock(ctx context.Context, tx pgx.Tx, sellerID int64) (wallet.IncomeBalances, error) {
	b, err := lockBalances(ctx, tx, sellerID)
	if err != nil {
		return wallet.IncomeBalances{}, err
	}
	used, err := committed(ctx, tx, sellerID)
	if err != nil {
		return wallet.IncomeBalances{}, err
	}
	b.Payable = max(0, b.Payable-used)
	return toWallet(b), nil
}

// Move 在两个科目之间转移。从 payable 转出（随时转、整单转）时只能动用未占用的部分：整单转应先调 MarkStatementTransferred。
func (Ledger) Move(ctx context.Context, tx pgx.Tx, sellerID int64, from, to int16, amount int64, typ, refType int16, refID int64) (int64, error) {
	if amount <= 0 {
		return 0, errors.New("settlement: 转移金额必须为正")
	}
	k, err := openBook(ctx, tx, sellerID)
	if err != nil {
		return 0, err
	}
	if from == enum.SAPayable {
		used, err := committed(ctx, tx, sellerID)
		if err != nil {
			return 0, err
		}
		if k.bal.Payable-used < amount {
			return 0, ErrInsufficient
		}
	}
	if err := k.move(ctx, from, to, amount, typ, refType, refID); err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow(ctx, `SELECT id FROM seller_ledgers WHERE seller_id = $1 AND ref_type = $2 AND ref_id = $3 AND account = $4 AND type = $5`,
		sellerID, refType, refID, from, typ).Scan(&id)
	return id, err
}

// Adjust 是卖家侧调账（adjustments 复核通过时在 wallet 的事务里调用，amount 带符号）。返回生成的结算明细 ID 或流水 ID。
//
// pending、payable 的调账生成 type = adjustment 的结算明细（「补差用 adjustment」），走过账、对账单和扣回顺序，
// 不直接改科目——否则这笔钱既进不了对账单也不计入随时转的可转额，负数调账还会让 payable 低于已出对账单的应结金额：
//   - 正数、科目 payable：明细生成即可用（released），过账记入 payable，进下一期对账单（settle_at = now）、计入随时转。
//   - 正数、科目 pending：明细未转可用，过账记入 pending，release_at = now，下一次观察期届满任务转可用。
//   - 负数（pending、payable 都一样）：按 10.6 的顺序 pending → 未占用的 payable → deposit → 记 debt 扣回，
//     并记 settlement_reversal_splits；明细立即可用，进下一期对账单（保证金、欠款承担的部分在对账单上加回）。
//
// debt、deposit 不进对账单（欠款在出单时按当前余额抵扣；保证金同保证金登记），仍直接调整科目，写一条 type = 调整 的流水；
// 调减不能低于 0（返回 ErrInsufficient）。
func (Ledger) Adjust(ctx context.Context, tx pgx.Tx, sellerID int64, account int16, amount int64, refType int16, refID int64, now time.Time) (int64, error) {
	if amount == 0 {
		return 0, errors.New("settlement: 调整金额不能为 0")
	}
	switch account {
	case enum.SAPending, enum.SAPayable:
		return postAdjustmentEntry(ctx, tx, sellerID, account, amount, now)
	case enum.SADebt, enum.SADeposit:
	default:
		return 0, fmt.Errorf("settlement: 卖家侧调账不支持科目 %d", account)
	}
	k, err := openBook(ctx, tx, sellerID)
	if err != nil {
		return 0, err
	}
	if *k.bal.ptr(account)+amount < 0 {
		return 0, ErrInsufficient
	}
	if err := k.post(ctx, account, enum.SLAdjustment, amount, refType, refID); err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow(ctx, `SELECT id FROM seller_ledgers WHERE seller_id = $1 AND ref_type = $2 AND ref_id = $3 AND account = $4 AND type = $5`,
		sellerID, refType, refID, account, enum.SLAdjustment).Scan(&id)
	return id, err
}

// postAdjustmentEntry 生成一条 type = adjustment 的结算明细并立即过账（同一事务）。见 Ledger.Adjust。
func postAdjustmentEntry(ctx context.Context, tx pgx.Tx, sellerID int64, account int16, amount int64, now time.Time) (int64, error) {
	now = now.UTC()
	eid := ids.New()
	var releasedAt *time.Time
	status := enum.EntryBooked
	if amount < 0 || account == enum.SAPayable {
		releasedAt, status = &now, enum.EntryReleased
	}
	if _, err := tx.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, gross_amount, platform_fee, seller_income, status,
		release_at, settle_at, released_at, created_at) VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $6, $7, $6)`,
		eid, sellerID, enum.EntryAdjustment, amount, status, now, releasedAt); err != nil {
		return 0, err
	}
	e, err := lockEntry(ctx, tx, eid)
	if err != nil {
		return 0, err
	}
	s := &Service{Clock: clock.NewFake(now)}
	if err := s.postEntries(ctx, tx, []*Entry{e}); err != nil {
		return 0, err
	}
	return eid, nil
}

// MarkStatementTransferred 整单转入余额：对账单须为 LOCKED 且未被结算申请占用，置 PAID、付款方式「转入余额」。
// 调用后该单的应结金额不再算「已占用」，随后 Move(payable → transferred) 才能扣到这笔钱。
func (Ledger) MarkStatementTransferred(ctx context.Context, tx pgx.Tx, statementID int64) error {
	var sellerID int64
	var status int16
	if err := tx.QueryRow(ctx, `SELECT seller_id, status FROM statements WHERE id = $1 FOR UPDATE`, statementID).Scan(&sellerID, &status); err != nil {
		return err
	}
	if status != enum.StatementLocked {
		return errors.New("settlement: 只有已锁定的对账单可以整单转入余额")
	}
	busy, err := statementInActiveRequest(ctx, tx, sellerID, statementID)
	if err != nil {
		return err
	}
	if busy {
		return errors.New("settlement: 对账单已被结算申请占用")
	}
	_, err = tx.Exec(ctx, `UPDATE statements SET status = $2, paid_via = $3 WHERE id = $1`, statementID, enum.StatementPaid, enum.PaidViaTransfer)
	return err
}

func statementInActiveRequest(ctx context.Context, q db.Querier, sellerID, statementID int64) (bool, error) {
	var busy bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM settlement_requests WHERE seller_id = $1 AND $2 = ANY(statement_ids)
		AND status IN ($3, $4, $5, $6))`, sellerID, statementID,
		enum.SettleInvoicePending, enum.SettleReviewing, enum.SettleApproved, enum.SettleFailed).Scan(&busy)
	return busy, err
}
