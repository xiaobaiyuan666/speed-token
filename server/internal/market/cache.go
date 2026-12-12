package market

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"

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
// v5：每行带 discount_tenths。v6：每行带 seller_name、group_name。
func (c *Cache) quotesKey(model string) string { return c.key("quotes", "v6", model) }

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
