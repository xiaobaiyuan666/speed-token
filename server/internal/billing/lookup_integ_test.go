package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/ids"
)

// 集成修复回归：计价取价跳过已作废的价格版本，服务费率不低于平台下限（与 pricing.PriceAt / FeeRateAt 同口径）。
func TestLookupSkipsCanceledPriceAndFloorsFee(t *testing.T) {
	f := newFixture(t)
	// 一个已被撤销的涨价版本：effective_from 已过，但 canceled_at 非空，不能用于计价
	f.exec(`UPDATE listing_prices SET effective_to = now() - interval '1 hour' WHERE id = $1`, f.priceID)
	keep, canceled := ids.New(), ids.New()
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 1000000, 4000000, 0, 0, now() - interval '1 hour')`, keep, f.listing)
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, canceled_at)
		VALUES ($1, $2, 9000000, 9000000, 0, 0, now() - interval '10 minutes', now() - interval '2 hours')`, canceled, f.listing)
	// 卖家特殊费率 1% 低于平台下限 3%
	f.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status)
		VALUES ($1, 2, $2, 10000, 0, now() - interval '1 day', 2)`, ids.New(), f.seller)

	lk := newLookup(f.pool, params{})
	p, err := lk.priceAt(f.ctx, f.listing, time.Now().UTC())
	if err != nil || p.ID != keep {
		t.Fatalf("price %+v %v (want %d, canceled %d)", p, err, keep, canceled)
	}
	rate, err := lk.feeAt(f.ctx, f.seller, time.Now().UTC())
	if err != nil || rate != 30000 {
		t.Fatalf("fee %d %v", rate, err)
	}
}

// 集成修复回归：SpendLogs / 回调里的引擎 user 不在业务库（内部验真账号等）时不当买家补录。
func TestResolveUserIgnoresUnknownEngineUser(t *testing.T) {
	f := newFixture(t)
	if uid, err := f.svc.resolveUser(f.ctx, engine.UsageEvent{EngineUserID: ids.Format(ids.User, ids.New())}); err != nil || uid != 0 {
		t.Fatalf("unknown user resolved to %d %v", uid, err)
	}
	if uid, err := f.svc.resolveUser(f.ctx, engine.UsageEvent{EngineUserID: ids.Format(ids.User, f.buyer)}); err != nil || uid != f.buyer {
		t.Fatalf("known user %d %v", uid, err)
	}
}
