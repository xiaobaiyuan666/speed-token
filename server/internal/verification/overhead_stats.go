package verification

import (
	"context"
	"errors"
	"fmt"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/risk/riskcore"
)

// 附加量分布与缓存命中的滚动汇总（任务 verification.overhead_stats，每小时）。
//
// 对每个测过附加量、在售或暂停（非 overhead 暂停）的挂牌：
//  1. 探活观测（verification_probe_calls.overhead_observed，最近 overhead_cache_window_days 天、且不早于生效实测时间）
//     与生效报告里每条提示词的中位数合并，更新生效 min / 中位数（overhead.MergeLive）；上限 max 不动——计费上限与「明显变大」
//     只由验真（含抽检）按规则改，单次探活不改计费上限、不暂停挂牌。探活观测超过上限的次数记进 above_max_n（监控）。
//  2. 买家实际流量（usage_records，同一窗口、最近 overheadTrafficCap 笔）里的 adj 分布：只作监控，不改判（seller 挂牌的 adj 被上限封顶）。
//  3. 附加部分缓存命中比例：buyer 挂牌买家流量里 min(上游缓存读, adj) ÷ adj 的中位数，样本 ≥ overhead_cache_min_samples 时作为生效值
//     （来源 traffic），否则用验真值（来源 verification）。seller 挂牌买家不为附加部分付费，生效值只取验真值。
//
// 结果写进 listing_overhead_stats（监控）与 listings 的生效列；生效值有变化的模型即时重算行情。

// overheadTrafficCap 是每个挂牌参与汇总的买家流量笔数上限（最近的 N 笔），避免热门挂牌每小时扫一整周的用量。
const overheadTrafficCap = 2000

type ohStatCand struct {
	id, maxTok, minTok, medTok int64
	baseMin                    int64 // 生效实测报告的 min（MergeLive 的起点）；没有报告时为挂牌生效 min
	sellerID                   int64
	model                      string
	bearer                     int16
	reportID                   *int64
	cachePPM, verifyPPM        *int64
	cacheSrc                   *int16
}

// OverheadStats 是 verification.overhead_stats：返回处理的挂牌数。
func (s *Service) OverheadStats(ctx context.Context) (int, error) {
	p := s.params(ctx)
	rows, err := s.DB.Query(ctx, `
		SELECT l.id, l.seller_id, l.model_code, l.overhead_bearer, l.overhead_in_tokens, COALESCE(l.overhead_min_tokens, l.overhead_in_tokens),
		       COALESCE(l.overhead_median_tokens, l.overhead_in_tokens), l.overhead_report_id, l.overhead_cache_ppm, l.overhead_cache_verify_ppm,
		       l.overhead_cache_source,
		       LEAST(COALESCE(r.overhead_min_tokens, r.overhead_tokens, l.overhead_min_tokens, l.overhead_in_tokens), l.overhead_in_tokens)
		  FROM listings l LEFT JOIN verification_reports r ON r.id = l.overhead_report_id
		 WHERE l.overhead_in_tokens IS NOT NULL AND l.status IN ($1, $2) AND COALESCE(l.pause_reason, '') <> $3
		 ORDER BY l.id`, enum.ListingListed, enum.ListingPaused, enum.PauseOverhead)
	if err != nil {
		return 0, err
	}
	var cands []ohStatCand
	for rows.Next() {
		var c ohStatCand
		if err := rows.Scan(&c.id, &c.sellerID, &c.model, &c.bearer, &c.maxTok, &c.minTok, &c.medTok, &c.reportID, &c.cachePPM, &c.verifyPPM, &c.cacheSrc,
			&c.baseMin); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	changed := map[string]bool{}
	n := 0
	for _, c := range cands {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		ch, err := s.overheadStatOne(ctx, c, p)
		if err != nil {
			s.Log.Error("verification: 附加量汇总失败", "listing", c.id, "err", err)
			continue
		}
		n++
		if ch {
			changed[c.model] = true
		}
	}
	for m := range changed {
		s.refreshMarket(ctx, m)
	}
	return n, nil
}

func (s *Service) overheadStatOne(ctx context.Context, c ohStatCand, p params) (bool, error) {
	window := fmt.Sprintf("%d days", p.OverheadWindowDays)
	// 1. 探活观测（不早于生效实测时间：附加量换过档后旧观测作废）
	lrows, err := s.DB.Query(ctx, `
		SELECT c.overhead_observed, c.cache_read_tokens FROM verification_probe_calls c JOIN listings l ON l.id = c.listing_id
		 WHERE c.listing_id = $1 AND c.purpose = $2 AND c.success AND c.overhead_observed IS NOT NULL
		   AND c.created_at > now() - $3::interval AND c.created_at >= COALESCE(l.overhead_measured_at, '-infinity')
		 ORDER BY c.created_at DESC LIMIT 1000`, c.id, PurposeLiveness, window)
	if err != nil {
		return false, err
	}
	var live, liveH []int64
	aboveMax := 0
	for lrows.Next() {
		var o, cr int64
		if err := lrows.Scan(&o, &cr); err != nil {
			lrows.Close()
			return false, err
		}
		live = append(live, o)
		if o > c.maxTok {
			aboveMax++
		}
		if o >= max(p.OverheadMinTokens, 1) {
			liveH = append(liveH, overhead.CachePPM(cr, o))
		}
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return false, err
	}
	var perPrompt []int64
	if c.reportID != nil {
		if err := s.DB.QueryRow(ctx, `SELECT COALESCE(overhead_prompt_tokens, '{}') FROM verification_reports WHERE id = $1`, *c.reportID).
			Scan(&perPrompt); err != nil && !db.IsNoRows(err) {
			return false, err
		}
	}
	if len(perPrompt) == 0 {
		perPrompt = []int64{c.medTok} // 旧报告没有每条提示词的值：生效中位数当一条
	}
	eff := overhead.Dist{Min: c.minTok, Median: c.medTok, Max: c.maxTok}
	// 从报告的 min 重新合并（不从已合并过的生效 min 累积），一次偏低的观测出了窗口就不再影响
	base := overhead.Dist{Min: min(c.baseMin, c.maxTok), Median: overhead.Median(perPrompt), Max: c.maxTok}
	if base.Median < p.OverheadMinTokens {
		base.Median = 0
	}
	base.Median = min(max(base.Median, base.Min), base.Max)
	merged := overhead.MergeLive(base, perPrompt, live, p.OverheadMinTokens)

	// 2、3. 买家实际流量（billing_state = 已计费；探针是平台承担，不算）
	var tN, tCacheN int
	var tMed, tP90, tMax, tCache *int64
	if err := s.DB.QueryRow(ctx, `
		WITH r AS (
		  SELECT overhead_tokens AS adj, overhead_bearer, upstream_cache_read_tokens FROM usage_records
		   WHERE listing_id = $1 AND request_time > now() - $2::interval AND billing_state = $5 AND overhead_tokens > 0
		   ORDER BY request_time DESC LIMIT $4)
		SELECT count(*), percentile_disc(0.5) WITHIN GROUP (ORDER BY adj), percentile_disc(0.9) WITHIN GROUP (ORDER BY adj), max(adj),
		       count(*) FILTER (WHERE overhead_bearer = $3 AND upstream_cache_read_tokens IS NOT NULL),
		       percentile_disc(0.5) WITHIN GROUP (ORDER BY LEAST(upstream_cache_read_tokens, adj) * 1000000 / adj)
		         FILTER (WHERE overhead_bearer = $3 AND upstream_cache_read_tokens IS NOT NULL)
		  FROM r`, c.id, window, enum.OverheadBuyer, overheadTrafficCap, enum.BillingCharged).Scan(&tN, &tMed, &tP90, &tMax, &tCacheN, &tCache); err != nil {
		return false, err
	}

	// 4. 买家流量的不封顶观测：上游输入总量 − 平台计数，只取输入侧已校准、计数完整的请求。
	//    traffic_adj_* 被生效上限封顶，看不到超出上限的情况；buyer 承担挂牌的整体核对也用它。
	var rawN, rawAbove int
	var rawMed, rawP90, rawMax *int64
	if err := s.DB.QueryRow(ctx, `
		WITH r AS (
		  SELECT upstream_in_tokens + COALESCE(upstream_cache_read_tokens, 0) + COALESCE(upstream_cache_write_tokens, 0) - meter_in AS raw
		    FROM usage_records
		   WHERE listing_id = $1 AND request_time > now() - $2::interval AND billing_state = $3
		     AND meter_in IS NOT NULL AND upstream_in_tokens IS NOT NULL AND NOT count_skipped AND NOT in_uncalibrated
		   ORDER BY request_time DESC LIMIT $4)
		SELECT count(*), percentile_disc(0.5) WITHIN GROUP (ORDER BY GREATEST(raw, 0)), percentile_disc(0.9) WITHIN GROUP (ORDER BY GREATEST(raw, 0)),
		       max(GREATEST(raw, 0)), count(*) FILTER (WHERE raw > $5)
		  FROM r`, c.id, window, enum.BillingCharged, overheadTrafficCap, c.maxTok).Scan(&rawN, &rawMed, &rawP90, &rawMax, &rawAbove); err != nil {
		return false, err
	}
	buyerCheck, err := s.buyerOverheadCheck(ctx, c, merged, rawN, rawMed, p)
	if err != nil {
		return false, err
	}

	// 生效缓存命中比例：buyer 挂牌买家流量够 → 流量中位数；否则探活样本够 → 探活中位数（间隔长，接近冷缓存）；
	// 再否则用验真值（V17 第一个样本，冷缓存保守估计）。
	newCache, newSrc := c.verifyPPM, int16(1)
	switch {
	case c.bearer == enum.OverheadBuyer && tCache != nil && int64(tCacheN) >= p.OverheadCacheMinN:
		newCache, newSrc = tCache, 2
	case int64(len(liveH)) >= max(p.OverheadCacheLiveN, 1):
		h := overhead.Median(liveH)
		newCache, newSrc = &h, 3
	}
	var srcArg any
	if newCache != nil {
		srcArg = newSrc
	}
	var liveMin, liveMed, liveMax, liveCache any
	if len(live) > 0 {
		lo, hi := live[0], live[0]
		for _, v := range live {
			lo, hi = min(lo, v), max(hi, v)
		}
		liveMin, liveMed, liveMax = max(lo, 0), max(overhead.Median(live), 0), max(hi, 0)
	}
	if len(liveH) > 0 {
		liveCache = overhead.Median(liveH)
	}
	if _, err := s.DB.Exec(ctx, `
		INSERT INTO listing_overhead_stats (listing_id, window_days, live_n, live_min, live_median, live_max, live_cache_ppm,
		       traffic_n, traffic_adj_median, traffic_adj_p90, traffic_adj_max, traffic_cache_n, traffic_cache_ppm, above_max_n,
		       traffic_raw_n, traffic_raw_median, traffic_raw_p90, traffic_raw_max, traffic_above_max_n, buyer_check, buyer_check_at, computed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, CASE WHEN $20::smallint IS NULL THEN NULL ELSE now() END, now())
		ON CONFLICT (listing_id) DO UPDATE SET window_days = EXCLUDED.window_days, live_n = EXCLUDED.live_n, live_min = EXCLUDED.live_min,
		       live_median = EXCLUDED.live_median, live_max = EXCLUDED.live_max, live_cache_ppm = EXCLUDED.live_cache_ppm,
		       traffic_n = EXCLUDED.traffic_n, traffic_adj_median = EXCLUDED.traffic_adj_median, traffic_adj_p90 = EXCLUDED.traffic_adj_p90,
		       traffic_adj_max = EXCLUDED.traffic_adj_max, traffic_cache_n = EXCLUDED.traffic_cache_n, traffic_cache_ppm = EXCLUDED.traffic_cache_ppm,
		       above_max_n = EXCLUDED.above_max_n, traffic_raw_n = EXCLUDED.traffic_raw_n, traffic_raw_median = EXCLUDED.traffic_raw_median,
		       traffic_raw_p90 = EXCLUDED.traffic_raw_p90, traffic_raw_max = EXCLUDED.traffic_raw_max, traffic_above_max_n = EXCLUDED.traffic_above_max_n,
		       buyer_check = EXCLUDED.buyer_check, buyer_check_at = EXCLUDED.buyer_check_at, computed_at = now()`,
		c.id, p.OverheadWindowDays, len(live), liveMin, liveMed, liveMax, liveCache, tN, tMed, tP90, tMax, tCacheN, tCache, aboveMax,
		rawN, rawMed, rawP90, rawMax, rawAbove, buyerCheck); err != nil {
		return false, err
	}
	cacheChanged := !samePtr(newCache, c.cachePPM) || (newCache != nil && (c.cacheSrc == nil || *c.cacheSrc != newSrc))
	distChanged := merged != eff
	if !cacheChanged && !distChanged {
		return false, nil
	}
	// 只在汇总期间生效上限没变时写（期间有新验真写回则以验真为准，下一轮再合并）
	tag, err := s.DB.Exec(ctx, `UPDATE listings SET overhead_min_tokens = $3, overhead_median_tokens = $4,
		overhead_cache_ppm = $5, overhead_cache_source = $6, overhead_cache_updated_at = CASE WHEN $7 THEN now() ELSE overhead_cache_updated_at END
		WHERE id = $1 AND overhead_in_tokens = $2 AND overhead_report_id IS NOT DISTINCT FROM $8`,
		c.id, c.maxTok, merged.Min, merged.Median, newCache, srcArg, cacheChanged, c.reportID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// buyerOverheadCheck 是 buyer 承担挂牌的整体核对。附加量不固定时交叉校验按上限 max 扣减后再比，
// 卖家每次可以把 prompt_tokens 多报到 max 而单笔查不出来（astra 一类约 18,000 token）。单笔不改判，改看整体：
// 买家流量不封顶观测的中位数比平台测的中位数（验真 ∪ 探活）明显偏高（与「明显变大」同一阈值：> ×1.2 且多出 ≥ 1,000）时，
// 记风控事件 metering_mismatch（告警，每挂牌每天一条）并提前排一次计量抽检。样本不足或非 buyer 挂牌返回 nil（未核对）。
// 买家实际请求的内容组成与验真不同，偏高也可能是正常的，所以只告警、不暂停、不改判。
func (s *Service) buyerOverheadCheck(ctx context.Context, c ohStatCand, merged overhead.Dist, rawN int, rawMed *int64, p params) (any, error) {
	if c.bearer != enum.OverheadBuyer || rawMed == nil || int64(rawN) < max(p.OverheadBuyerCheckN, 1) || merged.Max <= 0 {
		return nil, nil
	}
	ref := merged.Median
	if !overheadIncreased(&ref, *rawMed, p) {
		return int16(1), nil
	}
	lst := ids.Format(ids.Listing, c.id)
	day := s.now().In(clock.Shanghai).Format("2006-01-02")
	_, created, err := riskcore.RecordEvent(ctx, s.DB, riskcore.Event{RuleCode: riskcore.RuleMeteringMismatch, SubjectType: enum.SubjectListing,
		SubjectID: c.id, Action: enum.RiskAlert, DedupeKey: "overhead_buyer:" + lst + ":" + day,
		Evidence: map[string]any{"listing_id": lst, "day": day, "kind": "overhead_buyer_traffic", "overhead_bearer": "buyer",
			"traffic_raw_n": rawN, "traffic_raw_median": *rawMed, "platform_median": merged.Median, "overhead_max": merged.Max}})
	if err != nil {
		return nil, err
	}
	if created {
		if over, err := s.budgetExceeded(ctx, c.id, p); err != nil {
			return nil, err
		} else if !over {
			if _, err := Start(ctx, s.DB, StartInput{ListingID: c.id, Trigger: enum.TriggerSample, Scope: ScopeMeter, NotBefore: s.now()}); err != nil &&
				!errors.Is(err, ErrActive) {
				return nil, err
			}
		}
		s.Log.Warn("verification: buyer 承担挂牌买家流量附加量明显高于平台实测", "listing", lst, "traffic_median", *rawMed, "platform_median", merged.Median)
	}
	return int16(2), nil
}

func samePtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
