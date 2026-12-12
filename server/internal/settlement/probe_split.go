package settlement

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 验真补偿拆分（验真、抽检的探针调用按挂牌价结给卖家、服务费率 0、平台承担）。
//
// 探针明细（type = probe）和成交明细一样进 pending、过观察期转 payable，科目上分不开；卖家没有成交时界面上的「待结算」
// 全是验真补偿，容易误以为有买家在调用。这里只给展示口径的拆分，不改科目、不改原有字段。

// ProbeInPending 返回「待结算」（pending）里属于验真补偿的金额：未转可用（released_at 为空，含未过账）的探针明细
// 与冲正探针的明细（负数）之和，截到 [0, pending]。pending 传调用方展示的待结算金额（GetBalances 或 seller_balances 的值）。
//
// 未转可用的原明细被冲正时，冲正随原明细一起转可用（postNegative），两者都在本口径内相抵；
// 已转可用的原明细被冲正时先扣 pending，此时拆分可能偏高，所以截到 pending。
func ProbeInPending(ctx context.Context, q db.Querier, sellerID, pending int64) (int64, error) {
	if pending <= 0 {
		return 0, nil
	}
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(e.seller_income), 0)::bigint FROM settlement_entries e
		LEFT JOIN settlement_entries o ON o.id = e.reverses_entry_id
		WHERE e.seller_id = $1 AND e.released_at IS NULL
		  AND (e.type = $2 OR (e.type = $3 AND o.type = $2))`, sellerID, enum.EntryProbe, enum.EntryReversal).Scan(&v)
	if err != nil {
		return 0, err
	}
	return min(max(v, 0), pending), nil
}

// ProbeIncome 返回 [from, to) 内（按明细的期间归属时刻 settle_at，未过账的按入账时刻）验真补偿的净额（探针明细 + 冲正探针的明细）。
func ProbeIncome(ctx context.Context, q db.Querier, sellerID int64, from, to time.Time) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(e.seller_income), 0)::bigint FROM settlement_entries e
		LEFT JOIN settlement_entries o ON o.id = e.reverses_entry_id
		WHERE e.seller_id = $1 AND COALESCE(e.settle_at, e.created_at) >= $4 AND COALESCE(e.settle_at, e.created_at) < $5
		  AND (e.type = $2 OR (e.type = $3 AND o.type = $2))`, sellerID, enum.EntryProbe, enum.EntryReversal, from.UTC(), to.UTC()).Scan(&v)
	return v, err
}

// balancesView 是卖家余额的接口展示：原有科目字段不变，另加验真补偿拆分。
type balancesView struct {
	Balances
	// ProbePendingMicros 是待结算里属于验真补偿的部分（ProbeInPending）
	ProbePendingMicros int64 `json:"probe_pending_micros"`
}

func viewBalances(ctx context.Context, q db.Querier, sellerID int64, b Balances) (balancesView, error) {
	p, err := ProbeInPending(ctx, q, sellerID, b.Pending)
	return balancesView{Balances: b, ProbePendingMicros: p}, err
}
