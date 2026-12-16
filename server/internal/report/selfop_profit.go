package report

import (
	"context"
	"errors"
	"math/big"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/sellerpolicy"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 工作台「自营毛利」= 自营成交额 − 按挂牌成本算出的上游成本。
// 上游成本按挂牌当前的成本单价（上游平台分组的生效倍率 × 目录美元基准价 × 充值汇率，含开销系数；pricing.LoadUpstreamCost）
// 乘统计区间内的 token 数估算；成本未知的挂牌（不属于上游平台的自营资产、平台采购挂牌、模型没有成本基准价）不计入毛利，
// 其成交额单列为 cost_unknown_gross（并按原因分列），前端悬停写明。只给能看金额的角色（财务、超管）。
// 没有生效的平台默认服务费率（ErrNoPlatformRule）时自营挂牌按 0 费率计算（成本与费率无关，平台自营不收服务费），
// 不再算作成本未知；同时标记 NoFeeRule，前端悬停提示配置缺失。

// selfOpProfit 是自营毛利的几项（微元）。
type selfOpProfit struct {
	Gross            int64  // 自营成交额（全部）
	CostedGross      int64  // 其中成本已知的挂牌的成交额
	Cost             int64  // 成本已知部分的上游成本
	Profit           int64  // CostedGross − Cost
	MarginPPM        *int64 // Profit ÷ CostedGross（CostedGross = 0 时为空）
	CostUnknownGross int64  // 成本未知的挂牌的成交额（不计入毛利）
	// 成本未知的成交额按原因分列：not_upstream 不属于上游平台、po_item 平台采购挂牌、no_basis 模型不在目录或没有成本基准价
	UnknownByReason map[string]int64
	NoFeeRule       bool // 有挂牌遇到没有生效的平台默认服务费率（已按 0 费率计算）
}

// 成本未知的原因（selfOpProfit.UnknownByReason 的键）
const (
	costUnknownNotUpstream = "not_upstream"
	costUnknownPOItem      = "po_item"
	costUnknownNoBasis     = "no_basis"
)

func (h *handlers) selfOpProfit(ctx context.Context, s span, now time.Time) (selfOpProfit, error) {
	var out selfOpProfit
	q := h.d.DB
	rows, err := q.Query(ctx, `SELECT u.listing_id, EXISTS (SELECT 1 FROM listings l WHERE l.id = u.listing_id AND l.po_item_id IS NOT NULL),
		COALESCE(sum(u.in_tokens), 0)::bigint, COALESCE(sum(u.out_tokens), 0)::bigint,
		COALESCE(sum(u.cache_read_tokens), 0)::bigint, COALESCE(sum(u.cache_write_tokens), 0)::bigint, COALESCE(sum(u.buyer_cost), 0)::bigint
		FROM `+s.source("seller_id <> 0 AND listing_id IS NOT NULL")+` WHERE `+sellerpolicy.SelfOperatedSQL("u.seller_id")+` GROUP BY u.listing_id`, s.args(now)...)
	if err != nil {
		return out, err
	}
	type agg struct {
		lid      int64
		purchase bool
		mix      upcost.Mix
		gross    int64
	}
	var xs []agg
	for rows.Next() {
		var a agg
		if err := rows.Scan(&a.lid, &a.purchase, &a.mix.In, &a.mix.Out, &a.mix.CacheRead, &a.mix.CacheWrite, &a.gross); err != nil {
			rows.Close()
			return out, err
		}
		xs = append(xs, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	out.UnknownByReason = map[string]int64{}
	unknown := func(reason string, gross int64) {
		out.CostUnknownGross += gross
		out.UnknownByReason[reason] += gross
	}
	for _, a := range xs {
		out.Gross += a.gross
		// 采购来源可以是独立资产，先分出采购挂牌，避免被归为「不属于上游平台」。
		if a.purchase {
			unknown(costUnknownPOItem, a.gross)
			continue
		}
		u, err := pricing.LoadUpstreamCost(ctx, q, a.lid, now)
		switch {
		case errors.Is(err, pricing.ErrNoPlatformRule) && u != nil:
			out.NoFeeRule = true // 按 0 费率算完的结果照常用
		case errors.Is(err, pricing.ErrNotUpstream) || db.IsNoRows(err):
			unknown(costUnknownNotUpstream, a.gross)
			continue
		case errors.Is(err, pricing.ErrModelNotFound):
			unknown(costUnknownNoBasis, a.gross)
			continue
		case err != nil:
			return out, err
		}
		if u.POItem {
			unknown(costUnknownPOItem, a.gross)
			continue
		}
		if !u.Cost.Known() {
			unknown(costUnknownNoBasis, a.gross)
			continue
		}
		out.CostedGross += a.gross
		out.Cost += mixCostMicros(a.mix, u.Cost, u.CacheSupported)
	}
	out.Profit = out.CostedGross - out.Cost
	if out.CostedGross > 0 {
		m := out.Profit * 1_000_000 / out.CostedGross
		out.MarginPPM = &m
	}
	return out, nil
}

// mixCostMicros = Σ token × 成本单价（微元 / 百万 token）÷ 1e6（四舍五入）。挂牌不支持缓存或缓存成本未知时，缓存 token 按输入成本计
// （与卖家中心上游平台详情的近 24 小时成本同一算法）。
func mixCostMicros(m upcost.Mix, c upcost.Cost4, cacheSupported bool) int64 {
	cr, cw := *c.In, *c.In
	if cacheSupported && c.CacheKnown() {
		cr, cw = *c.CacheRead, *c.CacheWrite
	}
	sum := new(big.Int)
	for _, x := range [][2]int64{{m.In, *c.In}, {m.Out, *c.Out}, {m.CacheRead, cr}, {m.CacheWrite, cw}} {
		sum.Add(sum, new(big.Int).Mul(big.NewInt(x[0]), big.NewInt(x[1])))
	}
	sum.Add(sum, big.NewInt(500_000))
	sum.Quo(sum, big.NewInt(1_000_000))
	if !sum.IsInt64() {
		return 0
	}
	return sum.Int64()
}
