package gateway

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/redisx"
)

// 路由份额埋点：每次买家请求选路时，最终候选集里的每个挂牌 candidate_n +1，
// 首次尝试实际转发的挂牌 selected_n +1（中途换挂牌、换方案、跨模型回退都不再记）。探针、立即试调不记。
// 热路径只做一次 Redis 管道（HINCRBY 到北京时间当天的哈希 st:route:{YYYYMMDD}，字段 c:{挂牌 ID} / s:{挂牌 ID}），
// worker 每分钟 FlushRouteStats 把哈希里的当天累计数按「取大」写进 listing_route_daily（幂等，见 FlushRouteStats），卖家经营分析读那张表。

var cst = time.FixedZone("CST", 8*3600)

const routeStatsTTL = 72 * time.Hour

func routeDayKey(day string) string { return redisx.Key("route", day) }

// noStatsKey 是上下文标记：立即试调（try.go）发出的请求不计路由份额。
type noStatsKey struct{}

func withoutRouteStats(ctx context.Context) context.Context {
	return context.WithValue(ctx, noStatsKey{}, true)
}

// recordRoute 记一次选路：cands 是最终候选集，selected 是首次尝试转发的挂牌（0 = 不知道，比如引擎组内选路失败没回挂牌）。
func (g *Gateway) recordRoute(ctx context.Context, now time.Time, cands []*Listing, selected int64) {
	if g.rdb == nil || len(cands) == 0 || ctx.Value(noStatsKey{}) != nil {
		return
	}
	key := routeDayKey(now.In(cst).Format("20060102"))
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 300*time.Millisecond)
	defer cancel()
	pipe := g.rdb.Pipeline()
	for _, l := range cands {
		pipe.HIncrBy(c, key, "c:"+strconv.FormatInt(l.ID, 10), 1)
	}
	if selected != 0 {
		pipe.HIncrBy(c, key, "s:"+strconv.FormatInt(selected, 10), 1)
	}
	pipe.Expire(c, key, routeStatsTTL)
	if _, err := pipe.Exec(c); err != nil {
		g.log.Warn("gateway: route stats record failed", "err", err)
	}
}

// FlushRouteStats 把 Redis 里的路由份额计数写进 listing_route_daily（今天与昨天两个北京日）。
//
// 落表是幂等的。Redis 当天哈希里存的是当天的累计总数（热路径只 HINCRBY，不改名、不删，72 小时过期），
// 落表按「取大」覆盖（candidate_n = GREATEST(表里, 哈希里)），不是相加——落表成功后任何一步失败、任务被取消、多实例并发、
// 重跑，再落一次都只是写同一个值，不会重复加。取大而不是直接覆盖：Redis 万一丢了键（重启没持久化），表里已落的数不会被改小。
// 旧版本留下的待落表键（routeflush:*）不再读取，随 TTL 过期（升级当天可能少计升级前最后一次没落完的那一分钟）。
func FlushRouteStats(ctx context.Context, pool *pgxpool.Pool, rdb *redis.Client, now time.Time) (int, error) {
	if rdb == nil || pool == nil {
		return 0, nil
	}
	n := 0
	t := now.In(cst)
	for _, d := range []time.Time{t.AddDate(0, 0, -1), t} {
		k, err := flushRouteKey(ctx, pool, rdb, routeDayKey(d.Format("20060102")), d)
		n += k
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// parseRouteHash 把哈希（c:{挂牌 ID} / s:{挂牌 ID} → 累计数）整理成按挂牌的两列；坏字段跳过。
func parseRouteHash(m map[string]string) (lids, cs, ss []int64) {
	type acc struct{ c, s int64 }
	byID := map[int64]*acc{}
	for f, v := range m {
		kind, idStr, ok := strings.Cut(f, ":")
		if !ok {
			continue
		}
		id, err1 := strconv.ParseInt(idStr, 10, 64)
		cnt, err2 := strconv.ParseInt(v, 10, 64)
		if err1 != nil || err2 != nil || id <= 0 || cnt <= 0 {
			continue
		}
		a := byID[id]
		if a == nil {
			a = &acc{}
			byID[id] = a
		}
		switch kind {
		case "c":
			a.c = cnt
		case "s":
			a.s = cnt
		}
	}
	for id, a := range byID {
		lids, cs, ss = append(lids, id), append(cs, a.c), append(ss, a.s)
	}
	return lids, cs, ss
}

func flushRouteKey(ctx context.Context, pool *pgxpool.Pool, rdb *redis.Client, key string, day time.Time) (int, error) {
	m, err := rdb.HGetAll(ctx, key).Result()
	if errors.Is(err, redis.Nil) || (err == nil && len(m) == 0) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	lids, cs, ss := parseRouteHash(m)
	if len(lids) == 0 {
		return 0, nil
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO listing_route_daily (listing_id, day, candidate_n, selected_n)
		SELECT u.id, $4::date, u.c, u.s FROM unnest($1::bigint[], $2::bigint[], $3::bigint[]) AS u(id, c, s)
		ON CONFLICT (listing_id, day) DO UPDATE SET candidate_n = GREATEST(listing_route_daily.candidate_n, EXCLUDED.candidate_n),
		       selected_n = GREATEST(listing_route_daily.selected_n, EXCLUDED.selected_n), updated_at = now()
		 WHERE listing_route_daily.candidate_n < EXCLUDED.candidate_n OR listing_route_daily.selected_n < EXCLUDED.selected_n`,
		lids, cs, ss, day.Format("2006-01-02")); err != nil {
		return 0, err
	}
	return len(lids), nil
}
