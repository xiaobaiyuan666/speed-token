package settlement

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/enum"
)

// 平台采购第二步给 procurement 用的记账口子：履约保证金记在卖家现有的 deposit 科目里。
//
// 保证金收取、退还、抵扣追偿都写 type = 保证金缴纳 / 保证金退还 的流水（资金恒等式按这两个 type 计入「保证金登记」，见 CheckInvariants），
// ref_type 用 enum.RefPODeposit（收取、退还，ref_id = po_payments.id）或 enum.RefPORecovery（抵扣追偿，ref_id = po_recovery_ledger.id），
// 与财务手工登记（RefDeposit）区分。

// PostDeposit 在调用方事务里把卖家保证金调整 amount（正数收取，负数退还或抵扣）。退出 / 抵扣不能超过当前保证金（返回 ErrInsufficient）。
// 返回调整后的余额。
func PostDeposit(ctx context.Context, tx pgx.Tx, sellerID, amount int64, refType int16, refID int64) (Balances, error) {
	if amount == 0 {
		return Balances{}, errors.New("settlement: 保证金调整金额不能为 0")
	}
	k, err := openBook(ctx, tx, sellerID)
	if err != nil {
		return Balances{}, err
	}
	typ := enum.SLDepositIn
	if amount < 0 {
		typ = enum.SLDepositOut
	}
	if err := k.post(ctx, enum.SADeposit, typ, amount, refType, refID); err != nil {
		return k.bal, err
	}
	return k.bal, nil
}
