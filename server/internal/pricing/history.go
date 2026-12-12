package pricing

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// 批量入账用的「整段历史 + 内存求值」：一批里同一挂牌的上千条请求开始时刻各不相同，逐条 PriceAt / FeeRateAt
// 每条要 2~3 次查库（压测里入账只有 ~86 行/秒的主要原因之一）。这里把一个挂牌（卖家）的全部有效版本读一次，
// 再按与 PriceAt / FeeRateAt 完全相同的口径在内存里挑选。两者等价性由 history_test.go 对照数据库逐点核对。

// PriceHistory 是一个挂牌全部未作废的价格版本（effective_from 降序）。
type PriceHistory []*Version

// LoadPriceHistory 读挂牌全部未作废的价格版本。
func LoadPriceHistory(ctx context.Context, q db.Querier, listingID int64) (PriceHistory, error) {
	rows, err := q.Query(ctx, `SELECT `+versionCols+` FROM listing_prices
		WHERE listing_id = $1 AND canceled_at IS NULL ORDER BY effective_from DESC, id DESC`, listingID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Version, error) { return scanVersion(r) })
}

// At 与 PriceAt 同口径：effective_from ≤ t < effective_to（NULL 为无穷），取 effective_from 最大的一条。
func (h PriceHistory) At(t time.Time) (*Version, error) {
	for _, v := range h {
		if !v.EffectiveFrom.After(t) && (v.EffectiveTo == nil || v.EffectiveTo.After(t)) {
			return v, nil
		}
	}
	return nil, ErrNoPrice
}

// FeeRule 是一条已生效（approved）的服务费规则。
type FeeRule struct {
	ID            int64
	RatePPM       int64
	MinRatePPM    int64
	EffectiveFrom time.Time
	EffectiveTo   *time.Time
}

// FeeRules 是一个范围（平台默认或某卖家）的规则，effective_from 降序。
type FeeRules []FeeRule

func (rs FeeRules) at(t time.Time) (FeeRule, bool) {
	for _, r := range rs {
		if !r.EffectiveFrom.After(t) && (r.EffectiveTo == nil || r.EffectiveTo.After(t)) {
			return r, true
		}
	}
	return FeeRule{}, false
}

// LoadPlatformFeeRules 读平台默认的全部已生效规则。
func LoadPlatformFeeRules(ctx context.Context, q db.Querier) (FeeRules, error) {
	return LoadFeeRules(ctx, q, enum.FeeScopePlatform, 0)
}

// LoadSellerFeeRules 读某卖家特殊费率的全部已生效规则。
func LoadSellerFeeRules(ctx context.Context, q db.Querier, sellerID int64) (FeeRules, error) {
	return LoadFeeRules(ctx, q, enum.FeeScopeSeller, sellerID)
}

// LoadFeeRules 读一个范围的全部已生效规则（scope_id：平台为 0，卖家为卖家用户 ID）。
func LoadFeeRules(ctx context.Context, q db.Querier, scope int16, scopeID int64) (FeeRules, error) {
	rows, err := q.Query(ctx, `SELECT id, rate_ppm, min_rate_ppm, effective_from, effective_to FROM service_fee_rules
		WHERE scope = $1 AND scope_id = $2 AND status = $3 ORDER BY effective_from DESC, id DESC`, scope, scopeID, enum.ApprovalApproved)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (FeeRule, error) {
		var x FeeRule
		err := r.Scan(&x.ID, &x.RatePPM, &x.MinRatePPM, &x.EffectiveFrom, &x.EffectiveTo)
		return x, err
	})
}

// FeeRateFrom 与 FeeRateAt 同口径：卖家特殊费率优先，否则平台默认；不低于平台默认行的 min_rate_ppm。
func FeeRateFrom(platform, seller FeeRules, t time.Time) (FeeRate, error) {
	p, ok := platform.at(t)
	if !ok {
		return FeeRate{}, ErrNoPlatformRule
	}
	out := FeeRate{RatePPM: money.PPM(p.RatePPM), MinRatePPM: money.PPM(p.MinRatePPM), RuleID: p.ID}
	if s, ok := seller.at(t); ok {
		out.RatePPM, out.RuleID, out.Special = money.PPM(s.RatePPM), s.ID, true
	}
	if out.RatePPM < out.MinRatePPM {
		out.RatePPM = out.MinRatePPM
	}
	return out, nil
}
