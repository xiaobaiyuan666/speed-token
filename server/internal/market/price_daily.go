package market

// 每日最低价与 7 天走势小图：
//
//	表 market_price_daily（迁移 20261121000502）：模型 × 北京时间自然日，记当天出现过的最低综合单价及那一对价格。
//	写：market.aggregate 每轮、RefreshModel（改价、上下架即时重算）后，把 market_model_stats 当前最低价并进当天行，更低才覆盖。
//	读：GET /api/market/ticker 每行带 min_price_7d（近 7 天、旧 → 新，每天一个综合单价微元 / 百万 token，那天没有在售为 null）。

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
)

// PriceTrendDays 是走势小图的天数（含今天）。
const PriceTrendDays = 7

// bjDay 返回北京时间自然日（YYYY-MM-DD）。
func bjDay(t time.Time) string { return t.In(clock.Shanghai).Format(time.DateOnly) }

// UpsertPriceDaily 把当前最低价并进当天行（modelCode 为空表示全部模型）。
func UpsertPriceDaily(ctx context.Context, q db.Querier, now time.Time, w Weights, modelCode string) error {
	_, err := q.Exec(ctx, `
		INSERT INTO market_price_daily AS d (model_code, day, min_composite, min_price_in, min_price_out, updated_at)
		SELECT s.model_code, $1::date, ($2::bigint * s.min_price_in + $3::bigint * s.min_price_out + ($2::bigint + $3::bigint) / 2) / ($2::bigint + $3::bigint),
		       s.min_price_in, s.min_price_out, $4
		  FROM market_model_stats s
		 WHERE s.min_price_in IS NOT NULL AND s.min_price_out IS NOT NULL AND ($5 = '' OR s.model_code = $5)
		ON CONFLICT (model_code, day) DO UPDATE SET
		       min_composite = EXCLUDED.min_composite, min_price_in = EXCLUDED.min_price_in, min_price_out = EXCLUDED.min_price_out,
		       updated_at = EXCLUDED.updated_at
		 WHERE EXCLUDED.min_composite < d.min_composite`, bjDay(now), w.In, w.Out, now, modelCode)
	return err
}

// LoadPriceTrend 读近 7 天每日最低综合单价：model_code → 7 个值（旧 → 新，没有为 nil）。
func LoadPriceTrend(ctx context.Context, q db.Querier, now time.Time) (map[string][]*int64, error) {
	bj := now.In(clock.Shanghai)
	today := time.Date(bj.Year(), bj.Month(), bj.Day(), 0, 0, 0, 0, clock.Shanghai)
	first := today.AddDate(0, 0, -(PriceTrendDays - 1))
	rows, err := q.Query(ctx, `SELECT model_code, to_char(day, 'YYYY-MM-DD'), min_composite FROM market_price_daily WHERE day >= $1::date AND day <= $2::date`,
		first.Format(time.DateOnly), today.Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pos := map[string]int{}
	for i := 0; i < PriceTrendDays; i++ {
		pos[first.AddDate(0, 0, i).Format(time.DateOnly)] = i
	}
	out := map[string][]*int64{}
	for rows.Next() {
		var code, day string
		var v int64
		if err := rows.Scan(&code, &day, &v); err != nil {
			return nil, err
		}
		i, ok := pos[day]
		if !ok {
			continue
		}
		if out[code] == nil {
			out[code] = make([]*int64, PriceTrendDays)
		}
		out[code][i] = &v
	}
	return out, rows.Err()
}
