package market

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/settings"
)

// 统计口径（与 6.4），聚合任务、报价表和质量报告共用：
//
//   - 有效请求数 = req_n − reversed_related_n（因关联交易、自买被全额冲正的成交剔除）；有效成功数 = success_n − reversed_related_n。
//     req_n 由入账方（billing）按「总请求 − 买家侧错误」累加（400、413、内容审核类 403 不计入）。
//   - 成功率 = 有效成功数 ÷（有效请求数 − 429 数）：429 单独统计（rate_429 = 429 数 ÷ 有效请求数），不计入成功率分母。
//   - 首字延迟 = 各桶 ttft_p50_ms 按请求数加权的平均（「按请求数加权的 P50」）。
//   - 成交量 = in_tokens + out_tokens − reversed_related_tokens（不含探针：明细桶只记真实流量）。
//   - 估算占比 = estimated_n ÷ success_n；计量偏差率 = meter_dev_n ÷ success_n。
//   - 输出吞吐= Σ tput_out_tokens ÷ Σ tput_gen_ms（token/s，存 × 1000），样本数 tput_n；样本口径见 firstbatch.go 文件头。
//   - 样本数 = 有效请求数；对外展示时样本数低于 market_min_samples 的质量列给 null（前端显示「—」）。
//   - 「最低价」：在售（LISTED）且验真状态 verified 的挂牌中综合单价 (w_in × 输入价 + w_out × 输出价) ÷ (w_in + w_out) 最低的那个挂牌的一对价格；
//     比例取系统设置 composite_price_weights（默认 3:1）；同价取输入价低的，再取 ID 小的。价格取请求时刻生效的价格版本。
//     只在纯净计费（overhead_bearer = seller）的挂牌里取；buyer 挂牌照常出现在报价表和挂牌数里，但不占最低价。

// windows 是 listing_metrics 的五个窗口。
var windows = []struct {
	w   int16
	dur time.Duration
}{
	{enum.Window5m, 5 * time.Minute}, {enum.Window1h, time.Hour}, {enum.Window24h, 24 * time.Hour},
	{enum.Window7d, 7 * 24 * time.Hour}, {enum.Window30d, 30 * 24 * time.Hour},
}

// window30dEvery 是 30 天窗口的降频间隔（30 天窗口可降频计算）。
const window30dEvery = 5 * time.Minute

// StatsRetention 是 listing_stats_5m 的保留期。
const StatsRetention = 35 * 24 * time.Hour

// Weights 是综合单价的输入、输出比例。
type Weights struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

// DefaultWeights 是系统设置缺失或不合法时的比例。
var DefaultWeights = Weights{In: 3, Out: 1}

// LoadWeights 读系统设置 composite_price_weights；不合法时用 3:1。
func LoadWeights(ctx context.Context, st *settings.Store) Weights {
	if st == nil {
		return DefaultWeights
	}
	var w Weights
	if err := st.Get(ctx, settings.CompositePriceWeights, &w); err != nil || w.In < 0 || w.Out < 0 || w.In+w.Out <= 0 || w.In > 1000 || w.Out > 1000 {
		return DefaultWeights
	}
	return w
}

// Composite 是综合单价（微元 / 百万 token，四舍五入）。
func (w Weights) Composite(in, out int64) int64 {
	den := w.In + w.Out
	num := w.In*in + w.Out*out
	return (num + den/2) / den
}

// MinSamples 读系统设置 market_min_samples（默认 50）。
func MinSamples(ctx context.Context, st *settings.Store) int64 {
	if st == nil {
		return 50
	}
	n, err := st.Int64(ctx, settings.MarketMinSamples)
	if err != nil || n < 0 {
		return 50
	}
	return n
}

// windowStart 返回窗口起点：按 5 分钟桶对齐，包含当前桶（如 1 小时窗口 = 当前桶 + 前 11 个桶）。
func windowStart(now time.Time, dur time.Duration) time.Time {
	return now.Truncate(5 * time.Minute).Add(-dur + 5*time.Minute)
}

// RefreshListingMetrics 从 listing_stats_5m 重算 listing_metrics 的一个窗口（不碰 pricing 写的 route_score、weight）。
// listingIDs 为空表示全部挂牌（草稿和已下架且窗口内没有数据的跳过）。
func RefreshListingMetrics(ctx context.Context, q db.Querier, now time.Time, window int16, dur time.Duration, listingIDs []int64) error {
	_, err := q.Exec(ctx, `
		WITH agg AS (
		  SELECT listing_id,
		         sum(req_n)::bigint req, sum(success_n)::bigint succ, sum(err_429_n)::bigint e429,
		         sum(reversed_related_n)::bigint rev, sum(estimated_n)::bigint est, sum(meter_dev_n)::bigint dev,
		         sum(in_tokens + out_tokens)::bigint - sum(reversed_related_tokens)::bigint vol,
		         sum(ttft_p50_ms::bigint * req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0) ttft_w,
		         sum(req_n) FILTER (WHERE ttft_p50_ms IS NOT NULL AND req_n > 0)::bigint ttft_n,
		         sum(tput_out_tokens)::bigint tt, sum(tput_gen_ms)::bigint tm, sum(tput_n)::bigint tc
		    FROM listing_stats_5m
		   WHERE bucket_start >= $2 AND bucket_start <= $1 AND (cardinality($4::bigint[]) = 0 OR listing_id = ANY ($4))
		   GROUP BY listing_id),
		eff AS (
		  SELECT l.id, a.listing_id IS NOT NULL has,
		         greatest(COALESCE(a.req, 0) - COALESCE(a.rev, 0), 0) er,
		         greatest(COALESCE(a.succ, 0) - COALESCE(a.rev, 0), 0) es,
		         COALESCE(a.e429, 0) e429, COALESCE(a.succ, 0) succ, COALESCE(a.est, 0) est, COALESCE(a.dev, 0) dev,
		         greatest(COALESCE(a.vol, 0), 0) vol, a.ttft_w, a.ttft_n,
		         COALESCE(a.tt, 0) tt, COALESCE(a.tm, 0) tm, COALESCE(a.tc, 0) tc
		    FROM listings l LEFT JOIN agg a ON a.listing_id = l.id
		   WHERE (cardinality($4::bigint[]) = 0 OR l.id = ANY ($4))
		     AND (l.status NOT IN ($5, $6) OR a.listing_id IS NOT NULL))
		INSERT INTO listing_metrics AS m (listing_id, time_window, success_rate_ppm, ttft_p50_ms, rate_429_ppm,
		       estimated_usage_ratio_ppm, meter_dev_ratio_ppm, volume_tokens, sample_n, computed_at, out_tps_milli, tput_n)
		SELECT id, $3,
		       CASE WHEN er - e429 > 0 THEN least(es * 1000000 / (er - e429), 1000000) END,
		       CASE WHEN ttft_n > 0 THEN round(ttft_w::numeric / ttft_n) END,
		       CASE WHEN er > 0 THEN least(e429 * 1000000 / er, 1000000) END,
		       CASE WHEN succ > 0 THEN least(est * 1000000 / succ, 1000000) END,
		       CASE WHEN succ > 0 THEN least(dev * 1000000 / succ, 1000000) END,
		       vol, least(er, 2147483647), $1,
		       CASE WHEN tm > 0 AND tt > 0 THEN least(round(tt::numeric * 1000000 / tm), 2147483647) END,
		       least(tc, 2147483647)
		  FROM eff ORDER BY id
		ON CONFLICT (listing_id, time_window) DO UPDATE SET
		       success_rate_ppm = EXCLUDED.success_rate_ppm, ttft_p50_ms = EXCLUDED.ttft_p50_ms, rate_429_ppm = EXCLUDED.rate_429_ppm,
		       estimated_usage_ratio_ppm = EXCLUDED.estimated_usage_ratio_ppm, meter_dev_ratio_ppm = EXCLUDED.meter_dev_ratio_ppm,
		       volume_tokens = EXCLUDED.volume_tokens, sample_n = EXCLUDED.sample_n, computed_at = EXCLUDED.computed_at,
		       out_tps_milli = EXCLUDED.out_tps_milli, tput_n = EXCLUDED.tput_n`,
		now, windowStart(now, dur), window, nonNil(listingIDs), enum.ListingDraft, enum.ListingDelisted)
	return err
}

// RefreshToolMetrics 把近 7 天买家请求的质量校验结果按挂牌汇总到 listing_metrics 的 7 天窗口那一行：
// 工具调用正确率、结构化输出正确率与缓存命中率。
// 只取成功（200、无错误码）、客户端没断开的请求；工具调用只看带工具的请求（被截断的响应网关记的是 0 / 0，自然不计入），
// 结构化输出只看 json_out 为 1 / 2 的请求，缓存只看上游报了用量的请求（输入总量 = 普通输入 + 缓存读取 + 缓存写入）。
// 7 天窗口的行由 RefreshListingMetrics 先建好；窗口内没有对应请求的挂牌清零。
func RefreshToolMetrics(ctx context.Context, q db.Querier, now time.Time) error {
	_, err := q.Exec(ctx, `
		WITH agg AS (
		  SELECT listing_id,
		         least(COALESCE(sum(tool_calls_n) FILTER (WHERE has_tools), 0), 2147483647)::int n,
		         least(COALESCE(sum(tool_calls_bad) FILTER (WHERE has_tools), 0), 2147483647)::int bad,
		         least(count(*) FILTER (WHERE json_out IN (1, 2)), 2147483647)::int jn,
		         least(count(*) FILTER (WHERE json_out = 2), 2147483647)::int jbad,
		         COALESCE(sum(COALESCE(upstream_cache_read, 0)) FILTER (WHERE usage_seen AND upstream_in IS NOT NULL), 0)::bigint cr,
		         COALESCE(sum(upstream_in + COALESCE(upstream_cache_read, 0) + COALESCE(upstream_cache_write, 0)) FILTER (WHERE usage_seen AND upstream_in IS NOT NULL), 0)::bigint ci,
		         least(count(*) FILTER (WHERE usage_seen AND upstream_in IS NOT NULL), 2147483647)::int cn
		    FROM request_meters
		   WHERE created_at > $1 AND created_at <= $2 AND listing_id IS NOT NULL
		     AND status_code = 200 AND error_code IS NULL AND NOT client_disconnected
		   GROUP BY listing_id)
		UPDATE listing_metrics m
		   SET tool_calls_n = COALESCE(a.n, 0), tool_calls_bad = COALESCE(a.bad, 0),
		       json_n = COALESCE(a.jn, 0), json_bad = COALESCE(a.jbad, 0),
		       cache_read_tokens = COALESCE(a.cr, 0), cache_input_tokens = COALESCE(a.ci, 0), cache_req_n = COALESCE(a.cn, 0)
		  FROM listing_metrics m2 LEFT JOIN agg a ON a.listing_id = m2.listing_id
		 WHERE m2.time_window = $3 AND m.listing_id = m2.listing_id AND m.time_window = $3
		   AND (m.tool_calls_n, m.tool_calls_bad, m.json_n, m.json_bad, m.cache_read_tokens, m.cache_input_tokens, m.cache_req_n)
		       IS DISTINCT FROM (COALESCE(a.n, 0), COALESCE(a.bad, 0), COALESCE(a.jn, 0), COALESCE(a.jbad, 0), COALESCE(a.cr, 0), COALESCE(a.ci, 0), COALESCE(a.cn, 0))`,
		now.Add(-7*24*time.Hour), now, enum.Window7d)
	return err
}

func nonNil(v []int64) []int64 {
	if v == nil {
		return []int64{}
	}
	return v
}

// RefreshModelStats 重算 market_model_stats（modelCode 为空表示全部目录模型），口径见文件头。
// 传事务时与改价、上下架同一事务可见；返回受影响的模型数。
func RefreshModelStats(ctx context.Context, q db.Querier, now time.Time, w Weights, minSamples int64, modelCode string) (int64, error) {
	tag, err := q.Exec(ctx, `
		WITH cur AS (
		  SELECT l.id, l.model_code, l.source_tag, l.verify_status, l.overhead_bearer, p.price_in, p.price_out
		    FROM listings l
		    LEFT JOIN LATERAL (
		      SELECT lp.price_in, lp.price_out FROM listing_prices lp
		       WHERE lp.listing_id = l.id AND lp.canceled_at IS NULL
		         AND lp.effective_from <= $1 AND (lp.effective_to IS NULL OR lp.effective_to > $1)
		       ORDER BY lp.effective_from DESC LIMIT 1) p ON true
		   WHERE l.status = $2 AND ($6 = '' OR l.model_code = $6)),
		best AS (
		  SELECT DISTINCT ON (model_code) model_code, id, price_in, price_out
		    FROM cur WHERE verify_status = $3 AND price_in IS NOT NULL AND overhead_bearer = $10
		   ORDER BY model_code, ($4::bigint * price_in + $5::bigint * price_out), price_in, id),
		cnt AS (
		  SELECT model_code, count(*) n, count(*) FILTER (WHERE source_tag = $7) official FROM cur GROUP BY model_code),
		agg AS (
		  SELECT c.model_code,
		         greatest(sum(s.req_n) - sum(s.reversed_related_n), 0)::bigint er,
		         greatest(sum(s.success_n) - sum(s.reversed_related_n), 0)::bigint es,
		         sum(s.err_429_n)::bigint e429,
		         greatest(sum(s.in_tokens + s.out_tokens) - sum(s.reversed_related_tokens), 0)::bigint vol,
		         sum(s.ttft_p50_ms::bigint * s.req_n) FILTER (WHERE s.ttft_p50_ms IS NOT NULL AND s.req_n > 0) ttft_w,
		         sum(s.req_n) FILTER (WHERE s.ttft_p50_ms IS NOT NULL AND s.req_n > 0)::bigint ttft_n,
		         sum(s.tput_out_tokens)::bigint tt, sum(s.tput_gen_ms)::bigint tm, sum(s.tput_n)::bigint tc
		    FROM cur c JOIN listing_stats_5m s ON s.listing_id = c.id AND s.bucket_start >= $8 AND s.bucket_start <= $1
		   GROUP BY c.model_code)
		INSERT INTO market_model_stats AS st (model_code, min_price_in, min_price_out, min_price_listing_id, listing_count, official_count,
		       success_rate_24h_ppm, ttft_p50_24h_ms, volume_24h_tokens, sample_n_24h, computed_at, out_tps_24h_milli, tput_n_24h)
		SELECT mc.model_code, b.price_in, b.price_out, b.id, COALESCE(cnt.n, 0), COALESCE(cnt.official, 0),
		       CASE WHEN a.er >= $9 AND a.er - a.e429 > 0 THEN least(a.es * 1000000 / (a.er - a.e429), 1000000) END,
		       CASE WHEN a.er >= $9 AND a.ttft_n > 0 THEN round(a.ttft_w::numeric / a.ttft_n) END,
		       COALESCE(a.vol, 0), least(COALESCE(a.er, 0), 2147483647), $1,
		       CASE WHEN a.tm > 0 AND a.tt > 0 THEN least(round(a.tt::numeric * 1000000 / a.tm), 2147483647) END,
		       least(COALESCE(a.tc, 0), 2147483647)
		  FROM models_catalog mc
		  LEFT JOIN best b ON b.model_code = mc.model_code
		  LEFT JOIN cnt ON cnt.model_code = mc.model_code
		  LEFT JOIN agg a ON a.model_code = mc.model_code
		 WHERE ($6 = '' OR mc.model_code = $6)
		 ORDER BY mc.model_code
		ON CONFLICT (model_code) DO UPDATE SET
		       min_price_in = EXCLUDED.min_price_in, min_price_out = EXCLUDED.min_price_out, min_price_listing_id = EXCLUDED.min_price_listing_id,
		       listing_count = EXCLUDED.listing_count, official_count = EXCLUDED.official_count,
		       success_rate_24h_ppm = EXCLUDED.success_rate_24h_ppm, ttft_p50_24h_ms = EXCLUDED.ttft_p50_24h_ms,
		       volume_24h_tokens = EXCLUDED.volume_24h_tokens, sample_n_24h = EXCLUDED.sample_n_24h, computed_at = EXCLUDED.computed_at,
		       out_tps_24h_milli = EXCLUDED.out_tps_24h_milli, tput_n_24h = EXCLUDED.tput_n_24h`,
		now, enum.ListingListed, enum.VerifyVerified, w.In, w.Out, modelCode, enum.SourceOfficial,
		windowStart(now, 24*time.Hour), minSamples, enum.OverheadSeller)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// MarketMin 是「当前市场最低价」：在售且验真正常的挂牌中综合单价最低的那个挂牌的一对价格。
// 只在纯净计费（overhead_bearer = seller）挂牌里取：buyer 挂牌「低单价 + 每次固定成本」不占最低价，也不拉低定价提示与审核的价格偏离检查。
// excludeSeller 不为 0 时排除该卖家的挂牌（上架第二步和改价页的定价提示，pricing 的 sell-hint 用）。没有返回 ok = false。
func MarketMin(ctx context.Context, q db.Querier, st *settings.Store, now time.Time, modelCode string, excludeSeller int64) (in, out, listingID int64, ok bool, err error) {
	w := LoadWeights(ctx, st)
	err = q.QueryRow(ctx, `
		SELECT p.price_in, p.price_out, l.id
		  FROM listings l
		  JOIN LATERAL (
		    SELECT lp.price_in, lp.price_out FROM listing_prices lp
		     WHERE lp.listing_id = l.id AND lp.canceled_at IS NULL
		       AND lp.effective_from <= $1 AND (lp.effective_to IS NULL OR lp.effective_to > $1)
		     ORDER BY lp.effective_from DESC LIMIT 1) p ON true
		 WHERE l.model_code = $2 AND l.status = $3 AND l.verify_status = $4 AND ($5::bigint = 0 OR l.seller_id <> $5::bigint) AND l.overhead_bearer = $8
		 ORDER BY ($6::bigint * p.price_in + $7::bigint * p.price_out), p.price_in, l.id
		 LIMIT 1`, now, modelCode, enum.ListingListed, enum.VerifyVerified, excludeSeller, w.In, w.Out, enum.OverheadSeller).Scan(&in, &out, &listingID)
	if db.IsNoRows(err) {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	return in, out, listingID, true, nil
}

// Aggregator 是 market 的聚合任务与即时重算（worker 跑任务；api / worker 里的其他模块调 RefreshModel）。
type Aggregator struct {
	DB       db.Beginner
	Q        db.Querier
	Settings *settings.Store
	Clock    clock.Clock
	Cache    *Cache

	last30d time.Time
}

func (a *Aggregator) now() time.Time {
	if a.Clock != nil {
		return a.Clock.Now()
	}
	return time.Now().UTC()
}

// Run 是 market.aggregate：五个窗口的 listing_metrics（30 天窗口每 5 分钟一次）→ market_model_stats → 低余额阈值 → 清行情缓存。
func (a *Aggregator) Run(ctx context.Context) error {
	now := a.now()
	for _, win := range windows {
		if win.w == enum.Window30d && !a.last30d.IsZero() && now.Sub(a.last30d) < window30dEvery {
			continue
		}
		if err := RefreshListingMetrics(ctx, a.Q, now, win.w, win.dur, nil); err != nil {
			return fmt.Errorf("listing_metrics %d: %w", win.w, err)
		}
		if win.w == enum.Window30d {
			a.last30d = now
		}
	}
	if err := RefreshToolMetrics(ctx, a.Q, now); err != nil {
		return fmt.Errorf("tool metrics: %w", err)
	}
	wts := LoadWeights(ctx, a.Settings)
	if _, err := RefreshModelStats(ctx, a.Q, now, wts, MinSamples(ctx, a.Settings), ""); err != nil {
		return fmt.Errorf("market_model_stats: %w", err)
	}
	// 当天最低价并进 market_price_daily（模型列表 7 天走势小图）
	if err := UpsertPriceDaily(ctx, a.Q, now, wts, ""); err != nil {
		return fmt.Errorf("market_price_daily: %w", err)
	}
	// 当小时最低价并进 market_price_hourly（实时价格页折扣走势）
	if err := UpsertPriceHourly(ctx, a.Q, now, wts, ""); err != nil {
		return fmt.Errorf("market_price_hourly: %w", err)
	}
	if err := recalcAllLowBalance(ctx, a.Q, now); err != nil {
		return fmt.Errorf("low_balance_threshold: %w", err)
	}
	a.Cache.InvalidateAll(ctx)
	return nil
}

func recalcAllLowBalance(ctx context.Context, q db.Querier, now time.Time) error {
	rows, err := q.Query(ctx, `SELECT model_code FROM models_catalog`)
	if err != nil {
		return err
	}
	codes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, c := range codes {
		if _, err := catalog.RecalcLowBalanceThreshold(ctx, q, c, now); err != nil && !errors.Is(err, catalog.ErrNotFound) {
			return err
		}
	}
	return nil
}

// RefreshModel 是改价、上架、暂停、下架后的即时重算：该模型的在售挂牌的 1 小时与 24 小时指标、
// 模型行情行、低余额阈值，然后清掉行情表和该模型报价表的缓存。在业务事务提交之后调用（读到已提交的状态）；
// 失败只影响行情的及时性，下一轮聚合会补上，调用方记日志即可，不要因此回滚业务。
func (a *Aggregator) RefreshModel(ctx context.Context, modelCode string) error {
	if modelCode == "" {
		return errors.New("market: RefreshModel 需要 model_code")
	}
	now := a.now()
	err := db.InTx(ctx, a.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id FROM listings WHERE model_code = $1`, modelCode)
		if err != nil {
			return err
		}
		lids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if len(lids) > 0 {
			for _, win := range windows[:3] {
				if err := RefreshListingMetrics(ctx, tx, now, win.w, win.dur, lids); err != nil {
					return err
				}
			}
		}
		wts := LoadWeights(ctx, a.Settings)
		if _, err := RefreshModelStats(ctx, tx, now, wts, MinSamples(ctx, a.Settings), modelCode); err != nil {
			return err
		}
		// 改价、上下架后当天最低价即时并进走势
		if err := UpsertPriceDaily(ctx, tx, now, wts, modelCode); err != nil {
			return err
		}
		if err := UpsertPriceHourly(ctx, tx, now, wts, modelCode); err != nil {
			return err
		}
		_, err = catalog.RecalcLowBalanceThreshold(ctx, tx, modelCode, now)
		if errors.Is(err, catalog.ErrNotFound) {
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	a.Cache.InvalidateModel(ctx, modelCode)
	return nil
}

// MetricsHistory 是 market.metrics_history：把 listing_metrics 当前值快照到 listing_metrics_history（北京时间自然日）。
// 每小时一次、同一天反复覆盖，日终最后一次即当天快照。
func (a *Aggregator) MetricsHistory(ctx context.Context) error {
	day := a.now().In(clock.Shanghai).Format(time.DateOnly)
	_, err := a.Q.Exec(ctx, `
		INSERT INTO listing_metrics_history (listing_id, time_window, day, success_rate_ppm, ttft_p50_ms, rate_429_ppm,
		       estimated_usage_ratio_ppm, meter_dev_ratio_ppm, volume_tokens, sample_n, route_score, weight, computed_at)
		SELECT listing_id, time_window, $1::date, success_rate_ppm, ttft_p50_ms, rate_429_ppm, estimated_usage_ratio_ppm,
		       meter_dev_ratio_ppm, volume_tokens, sample_n, route_score, weight, computed_at
		  FROM listing_metrics
		ON CONFLICT (listing_id, time_window, day) DO UPDATE SET
		       success_rate_ppm = EXCLUDED.success_rate_ppm, ttft_p50_ms = EXCLUDED.ttft_p50_ms, rate_429_ppm = EXCLUDED.rate_429_ppm,
		       estimated_usage_ratio_ppm = EXCLUDED.estimated_usage_ratio_ppm, meter_dev_ratio_ppm = EXCLUDED.meter_dev_ratio_ppm,
		       volume_tokens = EXCLUDED.volume_tokens, sample_n = EXCLUDED.sample_n, route_score = EXCLUDED.route_score,
		       weight = EXCLUDED.weight, computed_at = EXCLUDED.computed_at`, day)
	return err
}

// StatsCleanup 是 market.stats_cleanup：删除整段早于保留期（35 天）的 listing_stats_5m 日分区。返回删除的分区名。
// 分区名由 st_ensure_partitions 生成：listing_stats_5m_YYYYMMDD（UTC 日）；只删上界不晚于截止点的分区。
func (a *Aggregator) StatsCleanup(ctx context.Context) ([]string, error) {
	cutoff := a.now().Add(-StatsRetention)
	rows, err := a.Q.Query(ctx, `
		SELECT c.relname FROM pg_inherits i
		  JOIN pg_class c ON c.oid = i.inhrelid
		  JOIN pg_class p ON p.oid = i.inhparent
		  JOIN pg_namespace n ON n.oid = p.relnamespace
		 WHERE p.relname = 'listing_stats_5m' AND n.nspname = current_schema()`)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var dropped []string
	for _, name := range names {
		suffix, ok := strings.CutPrefix(name, "listing_stats_5m_")
		if !ok || len(suffix) != 8 {
			continue
		}
		if _, err := strconv.Atoi(suffix); err != nil {
			continue
		}
		start, err := time.Parse("20060102", suffix)
		if err != nil {
			continue
		}
		if start.Add(24 * time.Hour).After(cutoff) {
			continue
		}
		// 生产以 st_app 连库，不是分区属主，不能直接 DROP TABLE；
		// 经 st_drop_partition（迁移 20261125000201，SECURITY DEFINER）删，库里再按 35 天校验一遍。
		done, err := db.DropPartition(ctx, a.Q, "listing_stats_5m", name)
		if err != nil {
			return dropped, err
		}
		if done {
			dropped = append(dropped, name)
		}
	}
	return dropped, nil
}
