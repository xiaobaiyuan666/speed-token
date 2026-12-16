package market

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 仅在买家打开履约与价格时读取。与滚动 7 天指标分开展示，这里按北京日汇总，含今天。
type offerHistory struct {
	From       string        `json:"from"`
	AsOf       time.Time     `json:"as_of"`
	MinSamples int64         `json:"min_samples"`
	Days       []offerDay    `json:"days"`
	Prices     priceActivity `json:"prices"`
}

type offerDay struct {
	Day      string `json:"day"`
	Requests int64  `json:"requests"`
	Limited  int64  `json:"limited"`
	Success  *int64 `json:"success_rate_ppm"`
}

type priceActivity struct {
	CoveredSeconds int64 `json:"covered_seconds"`
	Complete       bool  `json:"complete"`
	Up             int   `json:"up"`
	Down           int   `json:"down"`
	Mixed          int   `json:"mixed"`
	CacheChanges   int   `json:"cache_changes"`
}

func offerHistoryRange(now time.Time) (time.Time, time.Time) {
	// 保持与 PostgreSQL timestamptz 的精度一致，避免末尾的纳秒被当成断档。
	now = now.Truncate(time.Microsecond)
	local := now.In(clock.Shanghai)
	from := time.Date(local.Year(), local.Month(), local.Day()-29, 0, 0, 0, 0, clock.Shanghai)
	return from, now
}

// 挂牌按天、店铺按全期汇总同一批买家流量，不混入探测。关联冲正同时减去请求数和成功数。
const historyCounts = `
	greatest(sum(req_n)-sum(reversed_related_n),0)::bigint,
	greatest(sum(success_n)-sum(reversed_related_n),0)::bigint,
	coalesce(sum(err_429_n),0)::bigint`

func historySuccess(requests, succeeded, limited, minSamples int64) *int64 {
	if requests-limited < minSamples {
		return nil
	}
	return successPPM(requests, succeeded, limited)
}

func loadOfferHistory(ctx context.Context, q db.Querier, id, minSamples int64, now time.Time) (offerHistory, error) {
	from, now := offerHistoryRange(now)
	h := offerHistory{From: bjDay(from), AsOf: now, MinSamples: minSamples, Days: []offerDay{}}
	rows, err := q.Query(ctx, `
		SELECT to_char(bucket_start AT TIME ZONE 'Asia/Shanghai','YYYY-MM-DD'),`+historyCounts+`
		FROM listing_stats_5m
		WHERE listing_id=$1 AND bucket_start BETWEEN $2 AND $3
		GROUP BY 1 ORDER BY 1 DESC`, id, from, now)
	if err != nil {
		return h, err
	}
	defer rows.Close()
	for rows.Next() {
		var d offerDay
		var ok int64
		if err := rows.Scan(&d.Day, &d.Requests, &ok, &d.Limited); err != nil {
			return h, err
		}
		if d.Requests == 0 {
			continue
		}
		d.Success = historySuccess(d.Requests, ok, d.Limited, minSamples)
		h.Days = append(h.Days, d)
	}
	if err := rows.Err(); err != nil {
		return h, err
	}
	h.Prices, err = loadPriceActivity(ctx, q, id, from, now)
	return h, err
}

func loadPriceActivity(ctx context.Context, q db.Querier, id int64, from, now time.Time) (priceActivity, error) {
	activities, err := loadPriceActivities(ctx, q, []int64{id}, from, now)
	return activities[id], err
}

// 历史价表只显示最近 20 版。独立取与统计期相交的所有有效版本，含恰好在左边界结束的上一版。
// 数据库排他约束保证生效区间不重叠。只统计上架后的价目覆盖时长，不能由此推断在线时长。
func loadPriceActivities(ctx context.Context, q db.Querier, ids []int64, from, now time.Time) (map[int64]priceActivity, error) {
	activities := make(map[int64]priceActivity, len(ids))
	for _, id := range ids {
		activities[id] = priceActivity{}
	}
	rows, err := q.Query(ctx, `
		SELECT p.listing_id,greatest(p.effective_from,l.listed_at),least(p.effective_to,$3),
			p.change_kind,p.price_in,
			CASE WHEN m.kind=$4 THEN p.price_out ELSE 0 END,
			m.kind=$4 AND p.cache_supported,
			CASE WHEN m.kind=$4 AND p.cache_supported THEN p.price_cache_read ELSE 0 END,
			CASE WHEN m.kind=$4 AND p.cache_supported THEN p.price_cache_write ELSE 0 END
		FROM listing_prices p JOIN listings l ON l.id=p.listing_id
		JOIN models_catalog m ON m.model_code=l.model_code
		WHERE p.listing_id=ANY($1) AND p.canceled_at IS NULL AND p.effective_from<=$3
		  AND l.listed_at<=$3 AND (p.effective_to IS NULL OR (p.effective_to>l.listed_at AND p.effective_to>=$2))
		ORDER BY p.listing_id,p.effective_from`, ids, from, now, enum.ModelChat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type version struct {
		start, end time.Time
		kind       int16
		price      [4]int64
		cache      bool
	}
	var prev version
	var prevID int64
	var covered time.Duration
	for rows.Next() {
		var id int64
		var v version
		if err := rows.Scan(&id, &v.start, &v.end, &v.kind, &v.price[0], &v.price[1], &v.cache, &v.price[2], &v.price[3]); err != nil {
			return nil, err
		}
		if id != prevID {
			prevID, prev, covered = id, version{}, 0
		}
		out := activities[id]
		start := v.start
		if start.Before(from) {
			start = from
		}
		covered += v.end.Sub(start)
		// 首价和断档后恢复的报价没有可比的前价。以实际单价方向判断，不能直接按涨价公示类型推断。
		if v.kind > 0 && v.start.Equal(prev.end) {
			up, down := false, false
			for i, price := range v.price {
				up = up || price > prev.price[i]
				down = down || price < prev.price[i]
			}
			switch {
			case prev.cache != v.cache:
				out.CacheChanges++
			case up && down:
				out.Mixed++
			case up:
				out.Up++
			case down:
				out.Down++
			}
		}
		out.CoveredSeconds = int64(covered / time.Second)
		out.Complete = covered == now.Sub(from)
		activities[id] = out
		prev = v
	}
	return activities, rows.Err()
}
