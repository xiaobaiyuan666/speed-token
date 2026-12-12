package settlement

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/wallet"
)

// refundBuyer 按 usage_records 的原支付来源比例退回买家（买家退回 = 卖家扣回 + 平台服务费退回；按原来源回到
// cash_refundable、cash_transferred、gift）。同一原明细的多次部分冲正累计不超过各来源原扣款；全额冲正（剩余部分）按各来源剩余退回。
// 记账经 wallet.Book（钱包行加锁、流水只追加、必要时入队 user.budget）。返回退回的合计。
func refundBuyer(ctx context.Context, tx pgx.Tx, buyerID, usageRecordID, origEntryID, reversalID, amount int64, full bool, typ int16, remark string) (int64, error) {
	var paid [3]int64 // cash_refundable, cash_transferred, gift
	var cost int64
	err := tx.QueryRow(ctx, `SELECT buyer_cost, paid_by_cash_refundable, paid_by_cash_transferred, paid_by_gift
		FROM usage_records WHERE id = $1 LIMIT 1`, usageRecordID).Scan(&cost, &paid[0], &paid[1], &paid[2])
	if db.IsNoRows(err) {
		return 0, fmt.Errorf("settlement: 用量记录 %d 不存在，无法按原来源退回", usageRecordID)
	}
	if err != nil {
		return 0, err
	}
	if cost <= 0 {
		return 0, nil // 平台承担（探针等）：买家没有付钱
	}
	var prior [3]int64
	rows, err := tx.Query(ctx, `SELECT ledger, COALESCE(sum(amount), 0) FROM wallet_transactions
		WHERE user_id = $1 AND ref_type = $2 AND type IN ($3, $4)
		  AND ref_id IN (SELECT id FROM settlement_entries WHERE reverses_entry_id = $5 AND type = 3 AND id <> $6)
		GROUP BY ledger`, buyerID, enum.RefSettlementEntry, enum.WTxVoidReturn, enum.WTxDisputeReturn, origEntryID, reversalID)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var l int16
		var v int64
		if err := rows.Scan(&l, &v); err != nil {
			rows.Close()
			return 0, err
		}
		if l >= 1 && l <= 3 {
			prior[l-1] = v
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	refund := SplitRefund(min(amount, cost), cost, paid, prior, full)
	b, err := wallet.Open(ctx, tx, buyerID)
	if err != nil {
		return 0, err
	}
	if remark == "" {
		remark = "结算明细冲正退回"
	}
	if err := b.Refund(wallet.Paid{CashRefundable: refund[0], CashTransferred: refund[1], Gift: refund[2]}, typ,
		enum.RefSettlementEntry, reversalID, remark); err != nil {
		return 0, err
	}
	if _, err := b.Commit(ctx); err != nil {
		return 0, err
	}
	return refund[0] + refund[1] + refund[2], nil
}

// SplitRefund 把退回金额按原支付来源拆分：full 为真时退各来源的剩余；否则按比例（round_half_up），尾差给剩余最多的来源，
// 每个来源不超过「原扣款 − 已退回」。
func SplitRefund(amount, cost int64, paid, prior [3]int64, full bool) [3]int64 {
	var left, out [3]int64
	var leftSum int64
	for i := range paid {
		left[i] = max(0, paid[i]-prior[i])
		leftSum += left[i]
	}
	if full || amount >= leftSum {
		return left
	}
	var sum int64
	for i := range paid {
		if cost > 0 {
			out[i] = min(left[i], money.DivRoundHalfUp(amount*paid[i], cost))
		}
		sum += out[i]
	}
	for sum != amount {
		// 尾差：多了从最大的来源减，少了加到剩余空间最大的来源
		best := -1
		for i := range out {
			if sum > amount {
				if out[i] > 0 && (best < 0 || out[i] > out[best]) {
					best = i
				}
			} else if left[i]-out[i] > 0 && (best < 0 || left[i]-out[i] > left[best]-out[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		if sum > amount {
			d := min(out[best], sum-amount)
			out[best] -= d
			sum -= d
		} else {
			d := min(left[best]-out[best], amount-sum)
			out[best] += d
			sum += d
		}
	}
	return out
}
