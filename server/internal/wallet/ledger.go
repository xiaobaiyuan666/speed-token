package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
)

// 钱包记账。
//
// 用法：在调用方的 db.InTx 里
//
//	b, err := wallet.Open(ctx, tx, userID)      // SELECT … FOR UPDATE（不存在先建行）
//	b.Post(wallet.Posting{Ledger: enum.LedgerCashRefundable, Type: enum.WTxRecharge, Amount: +x, RefType: …, RefID: …})
//	paid, _ := b.Charge(cost, selfOperated)       // 消费：按顺序扣，按批次合并成流水
//	b.AddDrift(engineCost - buyerCost)
//	b.Commit(ctx)                                  // 写钱包行（version + 1）、流水、必要时入队 user.budget
//
// 不变量：
//   - 各子余额 = 对应账本流水之和（wallet.invariants 每日核对）；流水只追加。
//   - C（total_credited）= 非消费类的入账与出账之和（ledger 1、2、3 上除 consume 以外的流水），
//     即「充值 + 赠送 + 收入转入 + 消费冲正退回 + 调增 − 冻结 − 调减 − 赠送扣回」；冻结的钱在冻结时已从 C 扣除，退款完成（核销 frozen）不再扣。
//   - max_budget = C + D（engine_drift），只当熔断器；退款等待期间临时写 0（由同步任务按 recharge_refunds 判断）。
//   - cash_refundable 可为负（欠款）；cash_transferred、gift、frozen 不为负（库里 CHECK）。

// Wallet 是 wallets 一行。
type Wallet struct {
	UserID          int64
	CashRefundable  int64
	CashTransferred int64
	Gift            int64
	Frozen          int64
	TotalCredited   int64 // C
	TotalConsumed   int64
	EngineDrift     int64 // D
	EngineBudget    int64 // 最近一次写入引擎的 max_budget（微元）
	AlertThreshold  *int64
	Version         int64
	OutflowFrozenAt *time.Time
	BudgetSyncedAt  *time.Time
	UpdatedAt       time.Time
}

// Cash 是界面上的「充值余额」= cash_refundable + cash_transferred。
func (w *Wallet) Cash() int64 { return w.CashRefundable + w.CashTransferred }

// Debt 是欠款（cash_refundable 为负的部分）。
func (w *Wallet) Debt() int64 { return max(0, -w.CashRefundable) }

// Available 是网关口径的可用余额：第三方挂牌 = cash_refundable + cash_transferred；自营挂牌再加 gift。
func (w *Wallet) Available(selfOperated bool) int64 {
	if selfOperated {
		return w.Cash() + w.Gift
	}
	return w.Cash()
}

// BudgetTarget 是引擎 max_budget 的目标值（微元）= C + D，不为负。
func (w *Wallet) BudgetTarget() int64 { return max(0, w.TotalCredited+w.EngineDrift) }

const walletCols = `user_id, cash_refundable, cash_transferred, gift, frozen, total_credited, total_consumed, engine_drift,
	engine_budget, alert_threshold, version, outflow_frozen_at, budget_synced_at, updated_at`

func scanWallet(row pgx.Row) (*Wallet, error) {
	var w Wallet
	err := row.Scan(&w.UserID, &w.CashRefundable, &w.CashTransferred, &w.Gift, &w.Frozen, &w.TotalCredited, &w.TotalConsumed,
		&w.EngineDrift, &w.EngineBudget, &w.AlertThreshold, &w.Version, &w.OutflowFrozenAt, &w.BudgetSyncedAt, &w.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// Get 读钱包（不加锁）；没有钱包行时返回全 0 的钱包。
func Get(ctx context.Context, q db.Querier, userID int64) (*Wallet, error) {
	w, err := scanWallet(q.QueryRow(ctx, `SELECT `+walletCols+` FROM wallets WHERE user_id = $1`, userID))
	if db.IsNoRows(err) {
		return &Wallet{UserID: userID}, nil
	}
	return w, err
}

// CreateEmpty 建钱包空行（account 注册事务里调用；已有则不动）。
func CreateEmpty(ctx context.Context, q db.Querier, userID int64) error {
	return Ensure(ctx, q, userID)
}

// Ensure 建钱包行（已有则不动）。
func Ensure(ctx context.Context, q db.Querier, userID int64) error {
	_, err := q.Exec(ctx, `INSERT INTO wallets (user_id) VALUES ($1) ON CONFLICT (user_id) DO NOTHING`, userID)
	return err
}

// ErrInsufficient 表示子余额不够（gift、cash_transferred、frozen 不能为负）。
var ErrInsufficient = errors.New("wallet: 余额不足")

// Posting 是一条非消费流水。Amount 带符号。
type Posting struct {
	Ledger     int16 // enum.Ledger*
	Type       int16 // enum.WTx*
	Amount     int64
	RefType    int16 // enum.Ref*
	RefID      int64
	Remark     string
	OperatorID int64 // 调账必填（后台账号）
}

// Paid 是一笔消费的支付来源拆分（usage_records.paid_by_*）。
type Paid struct {
	CashRefundable  int64
	CashTransferred int64
	Gift            int64
}

// Total 返回合计。
func (p Paid) Total() int64 { return p.CashRefundable + p.CashTransferred + p.Gift }

// Book 是一次事务内对一个钱包的记账。不是并发安全的；只在持有行锁的事务里用。
type Book struct {
	tx        pgx.Tx
	W         *Wallet
	before    Wallet
	rows      []txRow
	consume   map[int16]int64 // 消费按子余额合并
	batchID   int64
	batchRem  string
	credit    int64 // C 的变化
	consumed  int64
	drift     int64
	syncAll   bool  // 强制入队 user.budget（如退款进入或退出等待期，目标值规则变化）
	syncAfter int64 // user.budget 任务的前置任务（注册事务里发体验额度：等 user.create 建好引擎用户再同步）
	threshold int64
}

type txRow struct {
	Posting
	BalanceAfter int64
}

// Open 锁定钱包行（不存在先建），返回 Book。
func Open(ctx context.Context, tx pgx.Tx, userID int64) (*Book, error) {
	if err := Ensure(ctx, tx, userID); err != nil {
		return nil, err
	}
	w, err := scanWallet(tx.QueryRow(ctx, `SELECT `+walletCols+` FROM wallets WHERE user_id = $1 FOR UPDATE`, userID))
	if err != nil {
		return nil, err
	}
	return &Book{tx: tx, W: w, before: *w, consume: map[int16]int64{}, threshold: DefaultSyncThreshold}, nil
}

// DefaultSyncThreshold 是 D 累计变化触发同步的阈值（0.01 元，3.2（4）；ST_BUDGET_SYNC_THRESHOLD）。
var DefaultSyncThreshold int64 = 10_000

// SetSyncThreshold 设置本次记账的 drift 同步阈值。
func (b *Book) SetSyncThreshold(v int64) {
	if v > 0 {
		b.threshold = v
	}
}

func (b *Book) balance(ledger int16) *int64 {
	switch ledger {
	case enum.LedgerCashRefundable:
		return &b.W.CashRefundable
	case enum.LedgerCashTransferred:
		return &b.W.CashTransferred
	case enum.LedgerGift:
		return &b.W.Gift
	case enum.LedgerFrozen:
		return &b.W.Frozen
	}
	return nil
}

// SyncAfter 让本次入队的 user.budget 依赖前置任务（outbox 任务 ID）。
func (b *Book) SyncAfter(taskID int64) { b.syncAfter = taskID }

// Post 记一条非消费流水并更新内存里的余额。gift、cash_transferred、frozen 会变负时返回 ErrInsufficient；
// cash_refundable 只有 allowNegativeRefundable 类型（冲正退回、充值抵欠款等入账）才可能为负，出账不能把它扣成负数。
func (b *Book) Post(p Posting) error {
	if p.Amount == 0 {
		return nil
	}
	if p.Type == enum.WTxConsume {
		return errors.New("wallet: 消费请用 Charge")
	}
	bal := b.balance(p.Ledger)
	if bal == nil {
		return fmt.Errorf("wallet: 未知子余额 %d", p.Ledger)
	}
	next := *bal + p.Amount
	if next < 0 && (p.Ledger != enum.LedgerCashRefundable || p.Amount < 0) {
		return ErrInsufficient
	}
	*bal = next
	if p.Ledger != enum.LedgerFrozen {
		b.credit += p.Amount
	}
	b.rows = append(b.rows, txRow{Posting: p, BalanceAfter: next})
	return nil
}

// CreditCash 给充值余额入账：先抵欠款（cash_refundable 为负时先补到 0），剩余记入 ledger（充值记 cash_refundable、
// 收入转入记 cash_transferred）。返回实际记入各子余额的金额（第一项 cash_refundable，第二项 cash_transferred）。
// 抵欠款的部分记在 cash_refundable 上，不会变成可退金额（补到 0 为止）。
func (b *Book) CreditCash(ledger int16, typ int16, amount int64, refType int16, refID int64, remark string) (toRefundable, toTransferred int64, err error) {
	if amount <= 0 {
		return 0, 0, errors.New("wallet: 入账金额必须为正")
	}
	if ledger == enum.LedgerCashRefundable {
		return amount, 0, b.Post(Posting{Ledger: ledger, Type: typ, Amount: amount, RefType: refType, RefID: refID, Remark: remark})
	}
	if ledger != enum.LedgerCashTransferred {
		return 0, 0, errors.New("wallet: CreditCash 只记充值余额")
	}
	debt := b.W.Debt()
	toRefundable = min(debt, amount)
	toTransferred = amount - toRefundable
	if toRefundable > 0 {
		r := remark
		if r == "" {
			r = "抵扣欠款"
		}
		if err := b.Post(Posting{Ledger: enum.LedgerCashRefundable, Type: typ, Amount: toRefundable, RefType: refType, RefID: refID, Remark: r}); err != nil {
			return 0, 0, err
		}
	}
	if toTransferred > 0 {
		if err := b.Post(Posting{Ledger: enum.LedgerCashTransferred, Type: typ, Amount: toTransferred, RefType: refType, RefID: refID, Remark: remark}); err != nil {
			return 0, 0, err
		}
	}
	return toRefundable, toTransferred, nil
}

// ChargeOrder 返回的扣费顺序。
func ChargeOrder(selfOperated bool) []int16 {
	if selfOperated {
		return []int16{enum.LedgerGift, enum.LedgerCashTransferred, enum.LedgerCashRefundable}
	}
	return []int16{enum.LedgerCashTransferred, enum.LedgerCashRefundable}
}

// Charge 扣一笔消费：自营挂牌 gift → cash_transferred → cash_refundable；第三方挂牌 cash_transferred → cash_refundable。
// 不足部分最终记在 cash_refundable 上（可为负 = 欠款）。只改内存余额，流水在 Commit 时按批次 × 子余额合并写一条。
func (b *Book) Charge(amount int64, selfOperated bool) (Paid, error) {
	var p Paid
	if amount < 0 {
		return p, errors.New("wallet: 消费金额不能为负")
	}
	if amount == 0 {
		return p, nil
	}
	if b.batchID == 0 {
		return p, errors.New("wallet: 消费前先 SetBatch")
	}
	rest := amount
	for _, l := range ChargeOrder(selfOperated) {
		bal := b.balance(l)
		take := rest
		if l != enum.LedgerCashRefundable {
			take = min(rest, max(0, *bal))
		}
		if take == 0 {
			continue
		}
		*bal -= take
		b.consume[l] += take
		switch l {
		case enum.LedgerGift:
			p.Gift += take
		case enum.LedgerCashTransferred:
			p.CashTransferred += take
		default:
			p.CashRefundable += take
		}
		rest -= take
		if rest == 0 {
			break
		}
	}
	b.consumed += amount
	return p, nil
}

// SetBatch 设置消费流水的入账批次（ref_type = usage_batch，ref_id = batchID）与说明（「批次时间段 + 调用次数」）。
func (b *Book) SetBatch(batchID int64, remark string) {
	b.batchID = batchID
	b.batchRem = remark
}

// SetBatchRemark 更新批次说明（入账完才知道调用次数）。
func (b *Book) SetBatchRemark(remark string) { b.batchRem = remark }

// Refund 按原支付来源退回（冲正、争议退款，买家退回按原支付来源回到各子余额）。typ 取 WTxVoidReturn 或 WTxDisputeReturn。
func (b *Book) Refund(p Paid, typ int16, refType int16, refID int64, remark string) error {
	for _, it := range []struct {
		l int16
		v int64
	}{{enum.LedgerCashRefundable, p.CashRefundable}, {enum.LedgerCashTransferred, p.CashTransferred}, {enum.LedgerGift, p.Gift}} {
		if it.v <= 0 {
			continue
		}
		if err := b.Post(Posting{Ledger: it.l, Type: typ, Amount: it.v, RefType: refType, RefID: refID, Remark: remark}); err != nil {
			return err
		}
	}
	return nil
}

// AddDrift 累加 drift D（engine_cost − buyer_cost，只对已入账的请求，3.2（4））。
func (b *Book) AddDrift(d int64) { b.W.EngineDrift += d; b.drift += d }

// ForceBudgetSync 强制本次提交后入队 user.budget（退款进入或离开等待期等目标值规则变化的场景）。
func (b *Book) ForceBudgetSync() { b.syncAll = true }

// Changed 表示本次是否有任何变动。
func (b *Book) Changed() bool {
	return len(b.rows) > 0 || len(b.consume) > 0 || b.drift != 0 || b.syncAll
}

// Commit 写钱包行与流水；C 变化或 D 偏离已同步值超过阈值时入队 user.budget（object_version = 新的 wallets.version）。
// 返回是否入队了同步任务。
func (b *Book) Commit(ctx context.Context) (bool, error) {
	if !b.Changed() {
		return false, nil
	}
	ctxRows := b.rows
	for _, l := range []int16{enum.LedgerGift, enum.LedgerCashTransferred, enum.LedgerCashRefundable} {
		v := b.consume[l]
		if v == 0 {
			continue
		}
		ctxRows = append(ctxRows, txRow{Posting: Posting{Ledger: l, Type: enum.WTxConsume, Amount: -v, RefType: enum.RefUsageBatch,
			RefID: b.batchID, Remark: b.batchRem}, BalanceAfter: *b.balance(l)})
	}
	b.W.TotalCredited += b.credit
	b.W.TotalConsumed += b.consumed
	b.W.Version++
	tag, err := b.tx.Exec(ctx, `UPDATE wallets SET cash_refundable = $2, cash_transferred = $3, gift = $4, frozen = $5,
		total_credited = $6, total_consumed = $7, engine_drift = $8, version = $9
		WHERE user_id = $1 AND version = $10`,
		b.W.UserID, b.W.CashRefundable, b.W.CashTransferred, b.W.Gift, b.W.Frozen, b.W.TotalCredited, b.W.TotalConsumed,
		b.W.EngineDrift, b.W.Version, b.before.Version)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, errors.New("wallet: 钱包行版本冲突")
	}
	if len(ctxRows) > 0 {
		batch := &pgx.Batch{}
		for _, r := range ctxRows {
			var op any
			if r.OperatorID != 0 {
				op = r.OperatorID
			}
			var remark any
			if r.Remark != "" {
				remark = r.Remark
			}
			batch.Queue(`INSERT INTO wallet_transactions (id, user_id, ledger, type, amount, balance_after, ref_type, ref_id, remark, operator_id)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				ids.New(), b.W.UserID, r.Ledger, r.Type, r.Amount, r.BalanceAfter, r.RefType, r.RefID, remark, op)
		}
		if err := b.tx.SendBatch(ctx, batch).Close(); err != nil {
			return false, err
		}
	}
	need := b.syncAll || b.credit != 0
	if !need {
		diff := b.W.BudgetTarget() - b.W.EngineBudget
		need = diff >= b.threshold || -diff >= b.threshold
	}
	if need {
		if _, err := outbox.Enqueue(ctx, b.tx, outbox.Task{Kind: outbox.KindUserBudget, ObjectID: ids.Format(ids.User, b.W.UserID),
			ObjectVersion: b.W.Version, DependsOn: b.syncAfter}); err != nil {
			return false, err
		}
	}
	return need, nil
}

// ---- 余额变更通知（网关余额缓存，「余额读 Redis 缓存，由账本变更事件刷新」）----

// ChangedChannel 是钱包变更的 Redis 发布频道；消息体是 usr_… 。
var ChangedChannel = redisx.Key("wallet", "changed")

// CacheKey 是网关余额缓存键（gateway 读、wallet 失效）。
func CacheKey(userID int64) string { return redisx.Key("wallet", "bal", ids.Format(ids.User, userID)) }

// NotifyChanged 在事务提交后调用：删掉网关余额缓存并发布变更（失败只影响缓存时效，不影响账本）。
func NotifyChanged(ctx context.Context, rdb *redis.Client, userIDs ...int64) {
	if rdb == nil {
		return
	}
	for _, id := range userIDs {
		_ = rdb.Del(ctx, CacheKey(id)).Err()
		_ = rdb.Publish(ctx, ChangedChannel, ids.Format(ids.User, id)).Err()
	}
}

// Snapshot 是给网关和页面用的余额快照。
type Snapshot struct {
	CashRefundable  int64 `json:"cash_refundable_micros"`
	CashTransferred int64 `json:"cash_transferred_micros"`
	Gift            int64 `json:"gift_micros"`
	Frozen          int64 `json:"frozen_micros"`
}

// MarshalSnapshot 把余额写成 JSON（网关缓存用）。
func MarshalSnapshot(w *Wallet) []byte {
	b, _ := json.Marshal(Snapshot{w.CashRefundable, w.CashTransferred, w.Gift, w.Frozen})
	return b
}

// FormatBatchRemark 生成消费批次说明：「批次 13:50–14:00，共 312 次调用」（北京时间）。
func FormatBatchRemark(from, to time.Time, n int, loc *time.Location) string {
	return fmt.Sprintf("批次 %s–%s，共 %d 次调用", from.In(loc).Format("15:04"), to.In(loc).Format("15:04"), n)
}
