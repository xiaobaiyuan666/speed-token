package moderation

import (
	"context"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/redisx"
)

// 护栏（阿里云 AI 安全护栏，第二层）的抽检与调用计数。

// GuardSampled 判断请求是否被抽中送护栏：HMAC(请求 ID) 的前 4 字节按大端取整数，mod 100 < percent。
// 同一请求 ID 结论固定（可复现，重试与流式各分段一致）；percent <= 0 永不抽中，>= 100 永远抽中；k 为 nil 时按不抽中。
func GuardSampled(k Keyer, requestID string, percent int) bool {
	if percent <= 0 {
		return false
	}
	if percent >= 100 {
		return true
	}
	if k == nil || requestID == "" {
		return false
	}
	b, err := hex.DecodeString(k.MAC("cs_guard_sample", []byte(requestID))[:8])
	if err != nil || len(b) < 4 {
		return false
	}
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	return int(v%100) < percent
}

// GuardCallsTTL 是按日计数键的保留期（覆盖「本月」统计）。
const GuardCallsTTL = 40 * 24 * time.Hour

// GuardCallsKey 是某天（北京时间）的护栏调用计数键：st:cs:guardcalls:YYYYMMDD。值只有次数。
func GuardCallsKey(t time.Time) string {
	return redisx.Key("cs", "guardcalls", t.In(clock.Shanghai).Format("20060102"))
}

// CountGuardCall 给当天的计数加一（INCR + EXPIRE 40 天）。rdb 为 nil 时什么都不做；出错只返回错误，调用方忽略即可。
func CountGuardCall(ctx context.Context, rdb *redis.Client, now time.Time) error {
	if rdb == nil {
		return nil
	}
	k := GuardCallsKey(now)
	p := rdb.Pipeline()
	p.Incr(ctx, k)
	p.Expire(ctx, k, GuardCallsTTL)
	_, err := p.Exec(ctx)
	return err
}

// GuardCallStats 返回今天与本月（北京时间自然月，到今天为止）的护栏调用次数。键缺失按 0。
func GuardCallStats(ctx context.Context, rdb *redis.Client, now time.Time) (today, month int64, err error) {
	if rdb == nil {
		return 0, 0, nil
	}
	t := now.In(clock.Shanghai)
	keys := make([]string, 0, t.Day())
	for d := 1; d <= t.Day(); d++ {
		keys = append(keys, GuardCallsKey(time.Date(t.Year(), t.Month(), d, 12, 0, 0, 0, clock.Shanghai)))
	}
	vals, err := rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return 0, 0, err
	}
	for i, v := range vals {
		s, _ := v.(string)
		n, _ := strconv.ParseInt(s, 10, 64)
		month += n
		if i == len(vals)-1 {
			today = n
		}
	}
	return today, month, nil
}

// GuardCostYuan 按单价（元 / 万次）估算费用（元，保留两位小数用 float64 展示即可）。
func GuardCostYuan(calls int64, pricePer10k int) float64 {
	return float64(calls) * float64(pricePer10k) / 10000
}

// Counted 包一层护栏：每次成功返回结论的调用（err == nil，与服务商计费口径一致）在 Redis 按日计数一次。
// 装配层（cmd/speedtoken newDeps）给配置好的护栏套上它，网关不要再自己计数。计数失败不影响结论。
type Counted struct {
	Inner Checker
	rdb   *redis.Client
	now   func() time.Time
}

// WithCallCounter 返回带调用计数的护栏。rdb 为 nil 时原样返回 c。
func WithCallCounter(c Checker, rdb *redis.Client) Checker {
	if rdb == nil || c == nil {
		return c
	}
	return &Counted{Inner: c, rdb: rdb, now: time.Now}
}

// Name 实现 Checker（透传内层名字：fake / aliyun）。
func (c *Counted) Name() string { return c.Inner.Name() }

// Check 实现 Checker。
func (c *Counted) Check(ctx context.Context, req Req) (Verdict, error) {
	v, err := c.Inner.Check(ctx, req)
	if err == nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = CountGuardCall(cctx, c.rdb, c.now())
		cancel()
	}
	return v, err
}
