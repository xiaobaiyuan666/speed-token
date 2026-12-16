package market

import (
	"context"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 验真探测的质量数字：买家请求不到样本下限时，行情表和模型详情的「24h 成功率」「首字延迟」是空的；
// 而平台自己的验真探测一直在跑。这里把近 24 小时探测的结果按模型汇总（只算当前在售的挂牌），单独给出、前台单独标「验真探测」，
// 不并入买家口径的 success_rate_24h_ppm / ttft_p50_24h_ms（那两个数仍然不含验真与抽检调用）。
// - 不含卖家自测（self_test_id 非空）；
// - 首字延迟只取流式且成功的探测（非流式的 ttft 就是整段耗时，不能当首字延迟），样本另设下限 probeTTFTMinSamples；
// - 成功率样本下限与买家口径相同（min_samples）。
type ProbeStats struct {
	// 近 24 小时探测成功率（ppm）；样本不足为 null
	ProbeSuccessRate24hPPM *int32 `json:"probe_success_rate_24h_ppm"`
	// 近 24 小时流式探测首字延迟中位数（毫秒）；样本不足为 null
	ProbeTTFTP5024hMS *int32 `json:"probe_ttft_p50_24h_ms"`
	// 近 24 小时探测次数
	ProbeN24h int32 `json:"probe_n_24h"`
}

// 流式探测比非流式少得多（生产上每个模型一天约 17 次），首字延迟的样本下限单独定：10 次以上的中位数才给
const probeTTFTMinSamples = 10

// gateProbe 按样本下限决定两个数给不给。
func gateProbe(successPPM *int32, n int32, ttft *int32, ttftN int32, minSamples int64) ProbeStats {
	out := ProbeStats{ProbeN24h: n}
	out.ProbeSuccessRate24hPPM = gate(successPPM, n, minSamples)
	if ttft != nil && ttftN >= probeTTFTMinSamples {
		out.ProbeTTFTP5024hMS = ttft
	}
	return out
}

// loadProbeStats 按模型汇总近 24 小时的验真探测；code 为空取全部模型。没有探测的模型不在返回里。
func loadProbeStats(ctx context.Context, q db.Querier, now time.Time, minSamples int64, code string) (map[string]ProbeStats, error) {
	rows, err := q.Query(ctx, `
		SELECT l.model_code, count(*)::int,
		       (count(*) FILTER (WHERE p.success) * 1000000 / count(*))::int,
		       (percentile_cont(0.5) WITHIN GROUP (ORDER BY p.ttft_ms) FILTER (WHERE p.stream AND p.success AND p.ttft_ms IS NOT NULL))::int,
		       (count(*) FILTER (WHERE p.stream AND p.success AND p.ttft_ms IS NOT NULL))::int
		  FROM verification_probe_calls p
		  JOIN listings l ON l.id = p.listing_id
		 WHERE p.created_at > $1 AND p.self_test_id IS NULL AND l.status = $2 AND ($3 = '' OR l.model_code = $3)
		 GROUP BY l.model_code`, now.Add(-24*time.Hour), enum.ListingListed, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ProbeStats{}
	for rows.Next() {
		var mc string
		var n, ttftN int32
		var ok, ttft *int32
		if err := rows.Scan(&mc, &n, &ok, &ttft, &ttftN); err != nil {
			return nil, err
		}
		out[mc] = gateProbe(ok, n, ttft, ttftN, minSamples)
	}
	return out, rows.Err()
}

// ---- 平台探测贯通 ----
//
// 冷启动时买家请求很少，报价行、可用性色条、趋势、状态页、卖家列表、可信报告里按买家流量算的数字都是空的；
// 平台验真探测（存活探测 + 例行抽检）每个挂牌每天几百次，足以说明「现在能不能用、多快」。规则统一为：
//   买家流量样本达到下限 → 用买家流量；否则 → 用平台探测，并在数据上标 source = "probe"，前台标「平台探测」。
// 两个口径不相加、不混算；探测的输出很短，算不出有意义的输出吞吐，吞吐不做探测兜底。

// SourceProbe 标在由平台探测得出的数字上；买家流量得出的不标。
const SourceProbe = "probe"

// probeAgg 是一段时间内的探测汇总。
type probeAgg struct {
	n, ok int64
	ttft  *int64 // 流式且成功的探测的首字延迟中位数
	ttftN int64
}

func (a probeAgg) successPPM() *int64 {
	if a.n <= 0 {
		return nil
	}
	v := a.ok * 1_000_000 / a.n
	return &v
}

// gated 按样本下限给出成功率与首字延迟（首字另用 probeTTFTMinSamples）。
func (a probeAgg) gated(minSamples int64) (success, ttft *int64) {
	if a.n > 0 && a.n >= minSamples {
		success = a.successPPM()
	}
	if a.ttft != nil && a.ttftN >= probeTTFTMinSamples {
		ttft = a.ttft
	}
	return success, ttft
}

// ListingProbe 是报价行上的探测数字（近 24 小时与近 7 天，按挂牌）。
type ListingProbe struct {
	ProbeStats
	ProbeSuccessRate7dPPM *int32 `json:"probe_success_rate_7d_ppm"`
	ProbeTTFTP507dMS      *int32 `json:"probe_ttft_p50_7d_ms"`
	ProbeN7d              int32  `json:"probe_n_7d"`
	ProbeTTFTN7d          int32  `json:"probe_ttft_n_7d"` // 仅成功且测到首字的流式探测
}

func i32p(v *int64) *int32 {
	if v == nil {
		return nil
	}
	x := int32(*v)
	return &x
}

func listingProbe(a24, a7 probeAgg, minSamples int64) ListingProbe {
	var o ListingProbe
	s24, t24 := a24.gated(minSamples)
	s7, t7 := a7.gated(minSamples)
	o.ProbeSuccessRate24hPPM, o.ProbeTTFTP5024hMS, o.ProbeN24h = i32p(s24), i32p(t24), int32(a24.n)
	o.ProbeSuccessRate7dPPM, o.ProbeTTFTP507dMS, o.ProbeN7d = i32p(s7), i32p(t7), int32(a7.n)
	o.ProbeTTFTN7d = int32(a7.ttftN)
	return o
}

// probeWindows 是一个分组（挂牌 / 模型）近 24 小时与近 7 天的探测汇总。
type probeWindows struct{ d1, d7 probeAgg }

// 分组方式：SQL 里的分组表达式（内部常量，不接外部输入）
const (
	probeByListing = "p.listing_id::text"
	probeByModel   = "l.model_code"
)

// loadProbeWindows 按分组汇总近 24 小时、近 7 天的探测；只算在售挂牌，不含卖家自测。listingIDs 为 nil 取全部在售挂牌。
func loadProbeWindows(ctx context.Context, q db.Querier, now time.Time, groupBy string, listingIDs []int64) (map[string]probeWindows, error) {
	d1 := now.Add(-24 * time.Hour)
	rows, err := q.Query(ctx, `
		SELECT `+groupBy+` k,
		       count(*) FILTER (WHERE p.created_at > $2)::bigint,
		       count(*) FILTER (WHERE p.created_at > $2 AND p.success)::bigint,
		       (percentile_cont(0.5) WITHIN GROUP (ORDER BY p.ttft_ms) FILTER (WHERE p.created_at > $2 AND p.stream AND p.success AND p.ttft_ms IS NOT NULL))::bigint,
		       count(*) FILTER (WHERE p.created_at > $2 AND p.stream AND p.success AND p.ttft_ms IS NOT NULL)::bigint,
		       count(*)::bigint, count(*) FILTER (WHERE p.success)::bigint,
		       (percentile_cont(0.5) WITHIN GROUP (ORDER BY p.ttft_ms) FILTER (WHERE p.stream AND p.success AND p.ttft_ms IS NOT NULL))::bigint,
		       count(*) FILTER (WHERE p.stream AND p.success AND p.ttft_ms IS NOT NULL)::bigint
		  FROM verification_probe_calls p
		  JOIN listings l ON l.id = p.listing_id
		 WHERE p.created_at > $1 AND p.created_at <= $5 AND p.self_test_id IS NULL AND l.status = $3
		   AND ($4::bigint[] IS NULL OR p.listing_id = ANY ($4))
		 GROUP BY 1`, now.Add(-7*24*time.Hour), d1, enum.ListingListed, listingIDs, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]probeWindows{}
	for rows.Next() {
		var k string
		var w probeWindows
		if err := rows.Scan(&k, &w.d1.n, &w.d1.ok, &w.d1.ttft, &w.d1.ttftN, &w.d7.n, &w.d7.ok, &w.d7.ttft, &w.d7.ttftN); err != nil {
			return nil, err
		}
		out[k] = w
	}
	return out, rows.Err()
}

// loadProbeBuckets 读分桶的探测汇总（色条、曲线用）：byListing 为真按挂牌分组，否则合计放在键 0；内层键是桶起点的 Unix 秒。
func loadProbeBuckets(ctx context.Context, q db.Querier, listingIDs []int64, from time.Time, step time.Duration, byListing bool) (map[int64]map[int64]probeAgg, error) {
	key := "p.listing_id"
	if !byListing {
		key = "0::bigint"
	}
	rows, err := q.Query(ctx, `
		SELECT `+key+` k, date_bin($3::interval, p.created_at, '2000-01-01') t,
		       count(*)::bigint, count(*) FILTER (WHERE p.success)::bigint,
		       (percentile_cont(0.5) WITHIN GROUP (ORDER BY p.ttft_ms) FILTER (WHERE p.stream AND p.success AND p.ttft_ms IS NOT NULL))::bigint,
		       count(*) FILTER (WHERE p.stream AND p.success AND p.ttft_ms IS NOT NULL)::bigint
		  FROM verification_probe_calls p
		 WHERE p.listing_id = ANY ($1) AND p.created_at >= $2 AND p.self_test_id IS NULL
		 GROUP BY 1, 2`, listingIDs, from, step.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]map[int64]probeAgg{}
	for rows.Next() {
		var id int64
		var t time.Time
		var a probeAgg
		if err := rows.Scan(&id, &t, &a.n, &a.ok, &a.ttft, &a.ttftN); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[int64]probeAgg{}
		}
		out[id][t.Unix()] = a
	}
	return out, rows.Err()
}

// overlayProbe 把探测并进一条曲线：某个桶的买家请求数少于探测次数（含没有买家请求）时，这个桶的成功率与首字延迟改用探测，
// 标 source = "probe"；吞吐不动。每个桶都带上 probe_n。返回的点不保证按时间排序（fillSeries 会重排）。
func overlayProbe(pts []Point, probes map[int64]probeAgg) []Point {
	if len(probes) == 0 {
		return pts
	}
	seen := map[int64]bool{}
	for i := range pts {
		k := pts[i].T.Unix()
		seen[k] = true
		if a, ok := probes[k]; ok {
			applyProbe(&pts[i], a)
		}
	}
	for k, a := range probes {
		if seen[k] {
			continue
		}
		p := Point{T: time.Unix(k, 0).UTC()}
		applyProbe(&p, a)
		pts = append(pts, p)
	}
	return pts
}

// 一个桶里探测不到这个数不拿来下结论（刚开始的那个小时只有一两次探测，一次失败就会显示成故障）
const probeBucketMin = 3

func applyProbe(p *Point, a probeAgg) {
	p.ProbeN = a.n
	if a.n < probeBucketMin || p.SampleN >= a.n {
		return
	}
	p.Source = SourceProbe
	p.SuccessRatePPM, p.Rate429PPM = a.successPPM(), nil
	p.TTFTP50MS = a.ttft
}
