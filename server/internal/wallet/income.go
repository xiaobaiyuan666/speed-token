package wallet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
)

// 卖出收入一侧（seller_balances、seller_ledgers、statements 归 settlement 模块）。
//
// 收入转余额要求「同一事务内写两条流水：卖出收入出账（payable → transferred）、充值余额入账」，
// 卖家侧调账（adjustments.target_type = 卖出收入台账）同理。settlement 还没有导出这些能力，所以这里定义接口 IncomeLedger，
// 并给一个按表契约直接读写的最小实现 tableIncome。settlement 已提供 settlement.Ledger，并在其包 init 里 UseIncomeLedger 替换；
// 装配进 wiring 的进程一律用 settlement 的实现，tableIncome 只在 wallet 自己的单元测试（不引入 settlement）里用。
// tableIncome 的写法与 README 约定一致：seller_balances 行 SELECT … FOR UPDATE；seller_ledgers 只追加、balance_after 为该科目变动后余额。

// IncomeBalances 是卖家各科目余额（10.1）。
type IncomeBalances struct {
	Pending     int64 `json:"pending_micros"`
	Payable     int64 `json:"payable_micros"`
	Requested   int64 `json:"requested_micros"`
	Settled     int64 `json:"settled_micros"`
	Transferred int64 `json:"transferred_micros"`
	Debt        int64 `json:"debt_micros"`
	Deposit     int64 `json:"deposit_micros"`
	// ProbePending 是 Pending 里属于验真补偿（探针按挂牌价结给卖家、平台承担）的部分；只是展示口径，
	// 只有 Balances 填写（Lock 恒为 0），记账不要用它。
	ProbePending int64 `json:"probe_pending_micros"`
}

// IncomeLedger 是钱包需要的卖出收入记账能力。
type IncomeLedger interface {
	// Balances 读余额（不加锁）：已汇总值 + 未汇总明细之和（9.2 热点行规则）。
	Balances(ctx context.Context, q db.Querier, sellerID int64) (IncomeBalances, error)
	// Lock 锁住卖家余额行并返回已汇总的余额（不存在先建行）。
	Lock(ctx context.Context, tx pgx.Tx, sellerID int64) (IncomeBalances, error)
	// Move 在两个科目之间转移 amount（> 0），写两条 seller_ledgers，返回出账那条的 ID。from 余额不足返回 ErrInsufficient。
	Move(ctx context.Context, tx pgx.Tx, sellerID int64, from, to int16, amount int64, typ, refType int16, refID int64) (int64, error)
	// Adjust 是卖家侧调账（amount 带符号）。pending、payable 生成 type = adjustment 的结算明细并过账（进对账单、随时转、
	// 负数按 10.6 顺序扣回）；debt、deposit 直接调整科目、写一条 seller_ledgers（type = 调整）。调减不足返回 ErrInsufficient。
	// now 是复核时刻（明细的入账与对账单期间归属）。返回明细 ID 或流水 ID。
	Adjust(ctx context.Context, tx pgx.Tx, sellerID int64, account int16, amount int64, refType int16, refID int64, now time.Time) (int64, error)
	// MarkStatementTransferred 把对账单置 PAID、付款方式「转入余额」（10.3、10.7 整单转）。
	MarkStatementTransferred(ctx context.Context, tx pgx.Tx, statementID int64) error
}

// Income 是当前使用的实现。settlement 在其包 init 里用 settlement.Ledger 替换（seller_balances、seller_ledgers、statements 归它）；
// 没有注册时一律返回 ErrNoIncomeLedger（wallet 不写 settlement 的表）。
var Income IncomeLedger = noIncome{}

// UseIncomeLedger 替换卖出收入记账实现（settlement 在 init 里调用）。
func UseIncomeLedger(l IncomeLedger) { Income = l }

// ErrNoIncomeLedger 表示卖出收入台账实现未注册（进程没有装配 settlement）。
var ErrNoIncomeLedger = errors.New("wallet: 卖出收入台账未注册（需要装配 settlement）")

type noIncome struct{}

func (noIncome) Balances(context.Context, db.Querier, int64) (IncomeBalances, error) {
	return IncomeBalances{}, ErrNoIncomeLedger
}
func (noIncome) Lock(context.Context, pgx.Tx, int64) (IncomeBalances, error) {
	return IncomeBalances{}, ErrNoIncomeLedger
}
func (noIncome) Move(context.Context, pgx.Tx, int64, int16, int16, int64, int16, int16, int64) (int64, error) {
	return 0, ErrNoIncomeLedger
}
func (noIncome) Adjust(context.Context, pgx.Tx, int64, int16, int64, int16, int64, time.Time) (int64, error) {
	return 0, ErrNoIncomeLedger
}
func (noIncome) MarkStatementTransferred(context.Context, pgx.Tx, int64) error {
	return ErrNoIncomeLedger
}
