package report

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// MeterBiasWindow 是计量偏差均值的统计窗口。
const MeterBiasWindow = 7 * 24 * time.Hour

// MeterBias 是一个挂牌近 7 天的计量偏差均值：
// 按平台计数 token 加权的 (上游 − 平台) ÷ 平台 = Σ(上游可比量 − 平台计数) ÷ Σ平台计数，分输入、输出，单位 ppm，带符号（正 = 上游报多）。
// 只算已计费的买家调用里做了交叉校验、该侧平台计数已校准的记录（usage_records.meter_cmp_* 非空、*_uncalibrated = false）；
// 该侧样本条数不到 market_min_samples 或平台计数合计为 0 时样本不足，*_ppm 为 null，不出数。
type MeterBias struct {
	InPPM      *int64 `json:"in_ppm"`
	OutPPM     *int64 `json:"out_ppm"`
	InSamples  int64  `json:"in_samples"`
	OutSamples int64  `json:"out_samples"`
	WindowDays int    `json:"window_days"`
}

// meterBiasRaw 是一个挂牌一侧的累计（测试与 finalize 共用）。
type meterBiasRaw struct {
	n           int64
	ppm         *int64
	platformSum int64
}

// biasPPM 按样本门槛决定出不出数。
func biasPPM(r meterBiasRaw, minS int64) *int64 {
	if r.n <= 0 || r.n < minS || r.platformSum <= 0 || r.ppm == nil {
		return nil
	}
	v := *r.ppm
	return &v
}

// meterBiases 读卖家若干挂牌在 [from, to) 的计量偏差均值，按挂牌 ID 返回；没有记录的挂牌也给出（样本 0、不出数）。
func meterBiases(ctx context.Context, q db.Querier, seller int64, listings []int64, from, to time.Time, minS int64) (map[int64]MeterBias, error) {
	out := make(map[int64]MeterBias, len(listings))
	days := int(MeterBiasWindow / (24 * time.Hour))
	for _, id := range listings {
		out[id] = MeterBias{WindowDays: days}
	}
	if len(listings) == 0 {
		return out, nil
	}
	// 加权均值在数据库里用 numeric 算，避免 Σ差值 × 10⁶ 溢出
	rows, err := q.Query(ctx, `SELECT listing_id,
			count(*) FILTER (WHERE fi), COALESCE(sum(meter_in) FILTER (WHERE fi), 0)::bigint,
			round(sum(meter_cmp_in - meter_in) FILTER (WHERE fi)::numeric * 1000000 / NULLIF(sum(meter_in) FILTER (WHERE fi), 0))::bigint,
			count(*) FILTER (WHERE fo), COALESCE(sum(meter_out) FILTER (WHERE fo), 0)::bigint,
			round(sum(meter_cmp_out - meter_out) FILTER (WHERE fo)::numeric * 1000000 / NULLIF(sum(meter_out) FILTER (WHERE fo), 0))::bigint
		  FROM (SELECT listing_id, meter_in, meter_out, meter_cmp_in, meter_cmp_out,
		               (meter_cmp_in IS NOT NULL AND meter_in IS NOT NULL AND NOT in_uncalibrated) fi,
		               (meter_cmp_out IS NOT NULL AND meter_out IS NOT NULL AND NOT out_uncalibrated) fo
		          FROM usage_records
		         WHERE seller_id = $1 AND listing_id = ANY ($2) AND request_time >= $3 AND request_time < $4
		           AND billing_state = $5 AND NOT count_skipped) u
		 GROUP BY listing_id`, seller, listings, from, to, enum.BillingCharged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var in, o meterBiasRaw
		if err := rows.Scan(&id, &in.n, &in.platformSum, &in.ppm, &o.n, &o.platformSum, &o.ppm); err != nil {
			return nil, err
		}
		out[id] = MeterBias{InPPM: biasPPM(in, minS), OutPPM: biasPPM(o, minS), InSamples: in.n, OutSamples: o.n, WindowDays: days}
	}
	return out, rows.Err()
}
