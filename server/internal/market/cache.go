package market

import (
	"context"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 缓存 TTL：行情表 30 秒，报价表 15 秒。
const (
	TickerTTL = 30 * time.Second
	QuotesTTL = 15 * time.Second
	// TrendTTL 是模型整体趋势的缓存时长：按 1 小时 / 6 小时分桶的曲线，不需要秒级实时
	TrendTTL = 60 * time.Second
)

// Cache 是行情的 Redis 缓存。Redis 为 nil 或出错时直接读库（缓存只是加速，不影响正确性）。
type Cache struct {
	R      *redis.Client
	Prefix string // 测试隔离用；生产为空
}

func (c *Cache) key(parts ...string) string {
	if c.Prefix != "" {
		parts = append([]string{c.Prefix}, parts...)
	}
	return redisx.Key(append([]string{"market"}, parts...)...)
}

func (c *Cache) ok() bool { return c != nil && c.R != nil }

func (c *Cache) get(ctx context.Context, key string) ([]byte, bool) {
	if !c.ok() {
		return nil, false
	}
	b, err := c.R.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return b, true
}

func (c *Cache) set(ctx context.Context, key string, b []byte, ttl time.Duration) {
	if !c.ok() {
		return
	}
	_ = c.R.Set(ctx, key, b, ttl).Err()
}

func (c *Cache) tickerKey() string { return c.key("ticker") }

// quotesKey 的版本段：报价行结构变了就加一，旧结构的缓存行（最多 15 秒）不会被新代码读到。v2：附加提示词公示字段；
// v3：可用性色条每格带 err_429_n、新增 limited 档。
// v5：每行带 discount_tenths。v6：每行带 seller_name、group_name。v7：内部行保留资产所有人，供采购挂牌排除本人。
// v8：缓存不含已作废的价格，按模型内最早的调价边界失效。
// v9：公开当前价格版本，供指定报价的请求在转发前核对。
func (c *Cache) quotesKey(model string) string { return c.key("quotes", "v9", model) }

// pricingKey 是实时价格页卡片（/pricing）的缓存键；聚合每轮与即时重算后清掉。
func (c *Cache) pricingKey() string { return c.key("pricing", "v1") }

// trendKey 是模型整体趋势（/trend）的缓存键。
func (c *Cache) trendKey(model, rg string) string { return c.key("trend", "v1", model, rg) }

// InvalidateAll 清行情表缓存（聚合任务每轮之后）。报价表缓存只有 15 秒，按 TTL 过期。
func (c *Cache) InvalidateAll(ctx context.Context) {
	if !c.ok() {
		return
	}
	_ = c.R.Del(ctx, c.tickerKey(), c.pricingKey()).Err()
}

// InvalidateModel 清行情表和某个模型报价表的缓存（即时重算之后）。
func (c *Cache) InvalidateModel(ctx context.Context, model string) {
	if !c.ok() {
		return
	}
	_ = c.R.Del(ctx, c.tickerKey(), c.quotesKey(model), c.pricingKey()).Err()
}

// 详情核价与缓存行不一致时，只淘汰当时读到的版本，保留并发请求刚写入的新行情。
var expireOldQuotes = redis.NewScript(`
	if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) end
	return 0`)

func (c *Cache) recheckQuote(ctx context.Context, model string, listing int64, status, verify int16, price *PriceVersion, overhead QuoteOverhead, now time.Time) {
	if !c.ok() {
		return
	}
	key := c.quotesKey(model)
	raw, ok := c.get(ctx, key)
	if !ok {
		return
	}
	var cached quotesCache
	if json.Unmarshal(raw, &cached) != nil || cached.ComputedAt.After(now) || !now.Before(cached.ValidUntil) {
		return
	}
	onSale := status == enum.ListingListed && price != nil
	id := ids.Format(ids.Listing, listing)
	changed := onSale // 在售但旧快照里没有的挂牌也需要刷新
	for i := range cached.Rows {
		q := &cached.Rows[i].Quote
		if q.ListingID == id {
			changed = !onSale || q.VerifyStatus != enum.VerifyStatus(verify) || !q.matchesPrice(price, overhead)
			break
		}
	}
	if changed {
		_ = expireOldQuotes.Run(ctx, c.R, []string{key}, raw).Err()
	}
}

func (q *Quote) matchesPrice(p *PriceVersion, extra QuoteOverhead) bool {
	equal := func(a, b *int64) bool { return a == b || a != nil && b != nil && *a == *b }
	return p != nil && q.PriceID == p.priceID && q.PriceInMicrosPerM == p.PriceInMicrosPerM && q.PriceOutMicrosPerM == p.PriceOutMicrosPerM &&
		equal(q.PriceCacheReadMicrosPerM, p.PriceCacheReadMicrosPerM) &&
		equal(q.PriceCacheWriteMicrosPerM, p.PriceCacheWriteMicrosPerM) &&
		q.OverheadBearer == extra.OverheadBearer && q.PerRequestOverheadMicros == extra.PerRequestOverheadMicros &&
		q.PerRequestOverheadMaxMicros == extra.PerRequestOverheadMaxMicros
}
