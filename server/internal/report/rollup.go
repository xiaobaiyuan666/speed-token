package report

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 汇总口径：
//   - usage_hourly：usage_records 按 (UTC 整点, 买家, Key, 挂牌, 模型) 汇总；没有 Key / 挂牌的用 0。
//   - req_n = 全部请求（含失败、拦截）；success_n = charged 或 platform_paid 且完整交付的请求。
//   - estimated_n = usage_source 为 estimated / platform_estimated；platform_billed_n = usage_source 为 platform（计量偏差改判）。
//   - usage_daily：usage_hourly 按北京时间自然日汇总（北京时间是整点偏移，小时桶不跨日）。
//   - 两张表只由本模块整段重算（删除区间后插入），幂等；任务之间用 advisory lock 串行。
//   - 回看：report.hourly 每 5 分钟重算最近 3 小时；report.daily 每小时重算最近 26 小时的小时桶（覆盖日对账补录），
//     再重算这 26 小时涉及的北京时间自然日。更早的迟到记录不会自动重算（需要时调用 RollupHours / RollupDays）。

const (
	hourlyLookback = 3 * time.Hour
	dailyLookback  = 26 * time.Hour
	lockHourly     = "report.usage_hourly"
	lockDaily      = "report.usage_daily"
)

// Rollup 是小时、日汇总任务。
type Rollup struct {
	DB    db.Beginner
	Clock clock.Clock
}

func (r *Rollup) now() time.Time {
	if r.Clock != nil {
		return r.Clock.Now()
	}
	return time.Now().UTC()
}

// RollupHours 重算 [from, to) 内的整点小时桶（from 向下、to 向上取整到小时）。
func (r *Rollup) RollupHours(ctx context.Context, from, to time.Time) error {
	from, to = from.UTC().Truncate(time.Hour), ceilHour(to.UTC())
	if !to.After(from) {
		return nil
	}
	return db.InTx(ctx, r.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lockHourly); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM usage_hourly WHERE bucket_start >= $1 AND bucket_start < $2`, from, to); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO usage_hourly (bucket_start, user_id, api_key_id, listing_id, seller_id, model_code,
			       req_n, success_n, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, buyer_cost, platform_fee, seller_income,
			       duration_ms_sum, duration_n, ttft_ms_sum, ttft_n, estimated_n, platform_billed_n, ref_cost, ref_base, updated_at)
			SELECT date_trunc('hour', request_time AT TIME ZONE 'UTC') AT TIME ZONE 'UTC', user_id, COALESCE(api_key_id, 0), COALESCE(listing_id, 0),
			       COALESCE(max(seller_id), 0), u.model_code,
			       count(*), count(*) FILTER (WHERE billing_state IN ($3, $4) AND `+billing.CompleteResponseSQL+`),
			       sum(in_tokens), sum(out_tokens), sum(cache_read_tokens), sum(cache_write_tokens),
			       sum(buyer_cost), sum(platform_fee), sum(seller_income),
			       COALESCE(sum(duration_ms) FILTER (WHERE duration_ms IS NOT NULL), 0), count(duration_ms),
			       COALESCE(sum(ttft_ms) FILTER (WHERE ttft_ms IS NOT NULL), 0), count(ttft_ms),
			       count(*) FILTER (WHERE usage_source IN ($5, $6)), count(*) FILTER (WHERE usage_source = $7),
			       COALESCE(sum(round((u.in_tokens::numeric * mc.ref_price_in + u.out_tokens::numeric * mc.ref_price_out
			              + u.cache_read_tokens::numeric * mc.ref_price_cache_read + u.cache_write_tokens::numeric * mc.ref_price_cache_write) / 1000000))
			              FILTER (WHERE billing_state = $3 AND mc.has_ref), 0)::bigint,
			       COALESCE(sum(buyer_cost) FILTER (WHERE billing_state = $3 AND mc.has_ref), 0)::bigint, now()
			  FROM usage_records u
			  LEFT JOIN LATERAL (SELECT c.ref_price_in, c.ref_price_out, c.ref_price_cache_read, c.ref_price_cache_write,
			         (c.ref_price_in + c.ref_price_out + c.ref_price_cache_read + c.ref_price_cache_write) > 0 AS has_ref
			    FROM models_catalog c WHERE c.model_code = u.model_code) mc ON true
			 WHERE request_time >= $1 AND request_time < $2
			 GROUP BY 1, 2, 3, 4, 6`,
			from, to, enum.BillingCharged, enum.BillingPlatformPaid, enum.UsageEstimated, enum.UsagePlatformEstimated, enum.UsagePlatform)
		return err
	})
}

func ceilHour(t time.Time) time.Time {
	if tt := t.Truncate(time.Hour); !tt.Equal(t) {
		return tt.Add(time.Hour)
	}
	return t
}

// RollupDays 重算北京时间自然日 [from, to]（含两端，日期按 YYYY-MM-DD）。
func (r *Rollup) RollupDays(ctx context.Context, from, to time.Time) error {
	fromDay, toDay := bjDay(from), bjDay(to)
	if toDay.Before(fromDay) {
		return nil
	}
	start, end := fromDay, toDay.AddDate(0, 0, 1)
	return db.InTx(ctx, r.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lockDaily); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM usage_daily WHERE day >= $1::date AND day <= $2::date`,
			fromDay.Format(time.DateOnly), toDay.Format(time.DateOnly)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO usage_daily (day, user_id, api_key_id, listing_id, seller_id, model_code,
			       req_n, success_n, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, buyer_cost, platform_fee, seller_income,
			       duration_ms_sum, duration_n, ttft_ms_sum, ttft_n, estimated_n, platform_billed_n, ref_cost, ref_base, updated_at)
			SELECT (bucket_start AT TIME ZONE 'Asia/Shanghai')::date, user_id, api_key_id, listing_id, max(seller_id), model_code,
			       sum(req_n), sum(success_n), sum(in_tokens), sum(out_tokens), sum(cache_read_tokens), sum(cache_write_tokens),
			       sum(buyer_cost), sum(platform_fee), sum(seller_income),
			       sum(duration_ms_sum), sum(duration_n), sum(ttft_ms_sum), sum(ttft_n), sum(estimated_n), sum(platform_billed_n), sum(ref_cost), sum(ref_base), now()
			  FROM usage_hourly
			 WHERE bucket_start >= $1 AND bucket_start < $2
			 GROUP BY 1, 2, 3, 4, 6`, start.UTC(), end.UTC())
		return err
	})
}

// Hourly 是 report.hourly：重算最近 3 小时的小时桶。
func (r *Rollup) Hourly(ctx context.Context) error {
	now := r.now()
	return r.RollupHours(ctx, now.Add(-hourlyLookback), now.Add(time.Hour))
}

// Daily 是 report.daily：重算最近 26 小时的小时桶，再重算涉及的北京时间自然日。
func (r *Rollup) Daily(ctx context.Context) error {
	now := r.now()
	from := now.Add(-dailyLookback)
	if err := r.RollupHours(ctx, from, now.Add(time.Hour)); err != nil {
		return fmt.Errorf("hours: %w", err)
	}
	return r.RollupDays(ctx, from, now)
}

// bjDay 返回 t 所在北京时间自然日的 0 点（Asia/Shanghai 时区的 time.Time）。
func bjDay(t time.Time) time.Time {
	b := t.In(clock.Shanghai)
	return time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, clock.Shanghai)
}

// ---- 读取：按北京时间自然日的区间汇总 ----

// usageCols 是两张汇总表共有的指标列。
const usageCols = `req_n, success_n, in_tokens, out_tokens, cache_read_tokens, cache_write_tokens, buyer_cost, platform_fee, seller_income,
	duration_ms_sum, duration_n, ttft_ms_sum, ttft_n, estimated_n, platform_billed_n, ref_cost, ref_base`

// span 是北京时间自然日区间 [From, To]（含两端）。
type span struct {
	From, To time.Time // 北京时间 0 点
}

// source 返回区间内的用量明细子查询（列：day, user_id, api_key_id, listing_id, seller_id, model_code + usageCols）。
// 昨天和今天读 usage_hourly（日表每小时才重算一次，跨日后昨天的最后一小时可能还没进日表），更早的读 usage_daily。
// 参数占用 $1–$4；filter 是两张表通用的附加条件（只能引用维度列），其参数从 $5 起。
func (s span) source(filter string) string {
	if filter == "" {
		filter = "true"
	}
	return `(SELECT day, user_id, api_key_id, listing_id, seller_id, model_code, ` + usageCols + `
	           FROM usage_daily WHERE day >= $1::date AND day < $2::date AND (` + filter + `)
	         UNION ALL
	         SELECT (bucket_start AT TIME ZONE 'Asia/Shanghai')::date, user_id, api_key_id, listing_id, seller_id, model_code, ` + usageCols + `
	           FROM usage_hourly WHERE bucket_start >= $3 AND bucket_start < $4 AND (` + filter + `)) u`
}

// args 返回 source 的 $1–$4：日表覆盖 [From, min(To+1, 昨天))，小时表覆盖 [max(From, 昨天 0 点), To+1 天 0 点)。
func (s span) args(now time.Time) []any {
	yesterday := bjDay(now).AddDate(0, 0, -1)
	end := s.To.AddDate(0, 0, 1)
	dailyEnd := end
	if yesterday.Before(dailyEnd) {
		dailyEnd = yesterday
	}
	hourlyStart := s.From
	if yesterday.After(hourlyStart) {
		hourlyStart = yesterday
	}
	return []any{s.From.Format(time.DateOnly), dailyEnd.Format(time.DateOnly), hourlyStart.UTC(), end.UTC()}
}

// days 列出区间内的每一天（YYYY-MM-DD）。
func (s span) days() []string {
	var out []string
	for d := s.From; !d.After(s.To); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format(time.DateOnly))
	}
	return out
}

// parseSpan 解析 from、to（YYYY-MM-DD，北京时间），缺省为最近 defDays 天（含今天）；跨度不超过 maxDays，to 不晚于今天。
func parseSpan(fromS, toS string, now time.Time, defDays, maxDays int) (span, error) {
	today := bjDay(now)
	s := span{From: today.AddDate(0, 0, -(defDays - 1)), To: today}
	parse := func(v string) (time.Time, error) {
		d, err := time.ParseInLocation(time.DateOnly, strings.TrimSpace(v), clock.Shanghai)
		if err != nil {
			return d, fmt.Errorf("日期格式为 YYYY-MM-DD")
		}
		return d, nil
	}
	var err error
	if toS != "" {
		if s.To, err = parse(toS); err != nil {
			return s, err
		}
	}
	if fromS != "" {
		if s.From, err = parse(fromS); err != nil {
			return s, err
		}
	} else if toS != "" {
		s.From = s.To.AddDate(0, 0, -(defDays - 1))
	}
	switch {
	case s.To.After(today):
		return s, fmt.Errorf("结束日期不能晚于今天")
	case s.From.After(s.To):
		return s, fmt.Errorf("开始日期不能晚于结束日期")
	case s.From.AddDate(0, 0, maxDays-1).Before(s.To):
		return s, fmt.Errorf("一次最多查 %d 天", maxDays)
	}
	return s, nil
}

// metrics 是一组汇总指标。
type metrics struct {
	ReqN, SuccessN                       int64
	In, Out, CacheRead, CacheWrite       int64
	BuyerCost, PlatformFee, SellerIncome int64
	DurSum, DurN, TTFTSum, TTFTN         int64
	EstimatedN, PlatformBilledN          int64
	// RefCost、RefBase：计费成功且有官方参考价的调用，按官方参考价估算的成本与对应的买家实付；省下 = RefCost − RefBase
	RefCost, RefBase int64
}

// sumCols 是 metrics 的 SELECT 片段（对子查询 u 求和）。
const sumCols = `COALESCE(sum(u.req_n), 0)::bigint, COALESCE(sum(u.success_n), 0)::bigint, COALESCE(sum(u.in_tokens), 0)::bigint,
	COALESCE(sum(u.out_tokens), 0)::bigint, COALESCE(sum(u.cache_read_tokens), 0)::bigint, COALESCE(sum(u.cache_write_tokens), 0)::bigint,
	COALESCE(sum(u.buyer_cost), 0)::bigint, COALESCE(sum(u.platform_fee), 0)::bigint, COALESCE(sum(u.seller_income), 0)::bigint,
	COALESCE(sum(u.duration_ms_sum), 0)::bigint, COALESCE(sum(u.duration_n), 0)::bigint, COALESCE(sum(u.ttft_ms_sum), 0)::bigint,
	COALESCE(sum(u.ttft_n), 0)::bigint, COALESCE(sum(u.estimated_n), 0)::bigint, COALESCE(sum(u.platform_billed_n), 0)::bigint,
	COALESCE(sum(u.ref_cost), 0)::bigint, COALESCE(sum(u.ref_base), 0)::bigint`

func (m *metrics) dest() []any {
	return []any{&m.ReqN, &m.SuccessN, &m.In, &m.Out, &m.CacheRead, &m.CacheWrite, &m.BuyerCost, &m.PlatformFee, &m.SellerIncome,
		&m.DurSum, &m.DurN, &m.TTFTSum, &m.TTFTN, &m.EstimatedN, &m.PlatformBilledN, &m.RefCost, &m.RefBase}
}

func (m *metrics) add(o metrics) {
	m.ReqN += o.ReqN
	m.SuccessN += o.SuccessN
	m.In += o.In
	m.Out += o.Out
	m.CacheRead += o.CacheRead
	m.CacheWrite += o.CacheWrite
	m.BuyerCost += o.BuyerCost
	m.PlatformFee += o.PlatformFee
	m.SellerIncome += o.SellerIncome
	m.DurSum += o.DurSum
	m.DurN += o.DurN
	m.TTFTSum += o.TTFTSum
	m.TTFTN += o.TTFTN
	m.EstimatedN += o.EstimatedN
	m.PlatformBilledN += o.PlatformBilledN
	m.RefCost += o.RefCost
	m.RefBase += o.RefBase
}

// ratioPPM 返回 a ÷ b 的 ppm；b 为 0 返回 nil。
func ratioPPM(a, b int64) *int64 {
	if b <= 0 {
		return nil
	}
	v := a * 1_000_000 / b
	return &v
}

func avg(sum, n int64) *int64 {
	if n <= 0 {
		return nil
	}
	v := (sum + n/2) / n
	return &v
}
