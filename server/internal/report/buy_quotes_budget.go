package report

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/overhead"
)

// 两个价格版本都用本次复查的同一批账单及同一套挂牌条件。只比较价格影响，
// 不因新增调用、退款或跨过北京日界就触发提醒，也不保存历史账单副本。
func (x repeatObservation) budgetChange(ctx context.Context, tx pgx.Tx, now time.Time, minSamples int64) (string, error) {
	args := buyerQuoteArgs(x.Buyer, now, x.Listing, compareCallLimit+1, 0)
	args["model"], args["sid"], args["hour"] = x.Model, x.Seller, enum.Window1h
	args["old"], args["new"] = *x.BudgetPrice, *x.Current
	var limits repeatLimits
	var old, current money.Prices
	var samples int32
	var success *int32
	var tier int16
	err := tx.QueryRow(ctx, `SELECT m.kind,m.context_length,m.max_output_tokens,l.declared_context_len,l.declared_max_output,
    l.overhead_bearer,l.overhead_in_tokens,l.overhead_median_tokens,l.overhead_cache_ppm,l.route_tier,h.success_rate_ppm,coalesce(h.sample_n,0),
    a.price_in,a.price_out,CASE WHEN a.cache_supported THEN a.price_cache_read ELSE a.price_in END,
    CASE WHEN a.cache_supported THEN a.price_cache_write ELSE a.price_in END,
    b.price_in,b.price_out,CASE WHEN b.cache_supported THEN b.price_cache_read ELSE b.price_in END,
    CASE WHEN b.cache_supported THEN b.price_cache_write ELSE b.price_in END
    FROM listings l JOIN models_catalog m ON m.model_code=l.model_code
    JOIN listing_prices a ON a.listing_id=l.id AND a.id=@old
    JOIN listing_prices b ON b.listing_id=l.id AND b.id=@new
    LEFT JOIN listing_metrics h ON h.listing_id=l.id AND h.time_window=@hour
    WHERE l.id=@id AND l.model_code=@model AND l.seller_id=@sid`, args).Scan(
		&limits.kind, &limits.context, &limits.output, &limits.declaredContext, &limits.declaredOutput,
		&limits.bearer, &limits.extra, &limits.median, &limits.hit, &tier, &success, &samples,
		&old.In, &old.Out, &old.CacheRead, &old.CacheWrite, &current.In, &current.Out, &current.CacheRead, &current.CacheWrite)
	if db.IsNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if old == current || market.QualityTier(tier, success, samples, minSamples) != market.TierNormal {
		return "", nil
	}
	var last time.Time
	err = tx.QueryRow(ctx, `SELECT u.request_time FROM usage_records u
    WHERE u.user_id=@uid AND u.listing_id=@id AND u.seller_id=@sid AND u.model_code=@model
      AND u.request_time<=@now AND u.billing_state=@charged AND u.buyer_cost>0
      AND NOT EXISTS (SELECT 1 FROM usage_records peer WHERE peer.request_time<=@now AND `+billing.PreferredAttemptSQL+`)
    ORDER BY u.request_time DESC,u.id DESC LIMIT 1`, args).Scan(&last)
	if db.IsNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	args["start"], _, _ = repeatPeriod(now, last, int(x.Days))
	var history compareUsage
	if err := repeatUsage(ctx, tx, args, limits.kind, &history); err != nil {
		return "", err
	}
	if history.OverLimit || history.Calls == 0 {
		return "", nil
	}
	prev, ok := limits.budgetExceeded(history.Groups, old, *x.Budget)
	if !ok {
		return "", nil
	}
	next, ok := limits.budgetExceeded(history.Groups, current, *x.Budget)
	if !ok || prev == next {
		return "", nil
	}
	if next {
		return "over_budget", nil
	}
	return "within_budget", nil
}

type repeatLimits struct {
	kind, bearer                                     int16
	context, output, declaredContext, declaredOutput *int64
	extra, median, hit                               *int64
}

// 复用逐笔计价与挂牌附加量规则。附加费上限超预算但估算仍在预算内时，
// 无法判断是否跨线。只扣减剩余预算，不累加可能超过 int64 的整批金额。
func (l repeatLimits) budgetExceeded(groups []compareGroup, p money.Prices, budget int64) (over, comparable bool) {
	const safe = 1<<53 - 1 // 与网页上的整数单价精度一致。
	if len(groups) == 0 || budget < 0 || max(p.In, p.Out, p.CacheRead, p.CacheWrite) > safe {
		return false, false
	}
	var extra, upper, tokens int64
	if l.extra != nil {
		tokens = *l.extra
	}
	if l.bearer == enum.OverheadBuyer {
		if l.extra == nil {
			return false, false
		}
		median, hit := tokens, int64(-1)
		if l.median != nil {
			median = *l.median
		}
		if l.hit != nil {
			hit = *l.hit
		}
		extra = overhead.ExpectedMicros(median, hit, int64(p.In), int64(p.CacheRead))
		upper = max(extra, overhead.PerRequestMicros(tokens, int64(p.In)))
		if upper > safe {
			return false, false
		}
	}
	remaining, conservative := budget, budget
	exceeds := func(n int64, limit *int64) bool { return limit != nil && *limit > 0 && n > *limit }
	consume := func(left, unit, calls int64) int64 {
		if left < 0 || unit > left/calls {
			return -1
		}
		return left - unit*calls
	}
	for _, g := range groups {
		if g.Calls <= 0 || g.Input <= 0 {
			return false, false
		}
		if l.kind == enum.ModelChat && (exceeds(g.Input, l.declaredContext) || exceeds(g.Output, l.declaredOutput) || exceeds(g.Output, l.output) || exceeds(g.Input+g.Output+tokens, l.context)) {
			return false, false
		}
		charge, err := money.Cost(money.Tokens{In: g.Input - g.Read - g.Write, Out: g.Output, CacheRead: g.Read, CacheWrite: g.Write}, p)
		if err != nil || int64(charge) > math.MaxInt64-upper {
			return false, false
		}
		remaining = consume(remaining, int64(charge)+extra, int64(g.Calls))
		conservative = consume(conservative, int64(charge)+upper, int64(g.Calls))
	}
	return remaining < 0, remaining < 0 || conservative >= 0
}
