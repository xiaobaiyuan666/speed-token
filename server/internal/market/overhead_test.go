package market

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

// 附加提示词的报价表与最低价（M4）：
// buyer 挂牌照常出现在报价表，带承担方式、实测附加量、每次固定成本、有效综合单价、可用上下文；
// 「只看纯净计费」筛选；最低价（行情表、MarketMin、is_lowest）只在 seller 挂牌里取；智能路由区间按 allow_overhead。
func TestQuotesOverhead(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE models_catalog SET context_length = 128000 WHERE model_code = 'gpt-4o'`)
	// F：buyer 挂牌，单价比 A 低得多（最低价不能被它占住）
	aF := testfx.Asset(t, p, w.s2, "附加站", "relay5.example.com", false)
	lF, shF := testfx.Listing(t, p, aF, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 5_000_000, PriceOut: 20_000_000})
	exec(`UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 22000 WHERE id = $1`, lF)
	// C：seller 挂牌也有实测附加量（买家不为它付费，但上下文同样被占用）；另有公示期中的 seller→buyer
	exec(`UPDATE listings SET overhead_in_tokens = 1000, overhead_bearer_pending = 2, overhead_bearer_effective_at = $2 WHERE id = $1`, w.lC, w.now.Add(24*time.Hour))
	// qwen-max 只有一个 buyer 挂牌
	aQ := testfx.Asset(t, p, w.s1, "附加站-q", "relay6.example.com", false)
	lQ, shQ := testfx.Listing(t, p, aQ, testfx.ListingOpt{Model: "qwen-max", PriceIn: 1_000_000, PriceOut: 2_000_000, CacheRead: 100_000})
	// 附加量不固定（500～3000，中位数 2000），附加部分一半命中缓存（来源买家流量）
	exec(`UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 3000, overhead_min_tokens = 500, overhead_median_tokens = 2000,
		overhead_cache_ppm = 500000, overhead_cache_source = 2 WHERE id = $1`, lQ)

	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	var minID *int64
	if err := p.QueryRow(ctx, `SELECT min_price_listing_id FROM market_model_stats WHERE model_code = 'gpt-4o'`).Scan(&minID); err != nil || minID == nil || *minID != w.lA {
		t.Fatalf("market_model_stats min %v %v", minID, err)
	}
	if err := p.QueryRow(ctx, `SELECT min_price_listing_id FROM market_model_stats WHERE model_code = 'qwen-max'`).Scan(&minID); err != nil || minID != nil {
		t.Fatalf("qwen-max min must be empty (only buyer): %v %v", minID, err)
	}
	if _, _, id, ok, err := MarketMin(ctx, p, w.d.Settings, w.now, "gpt-4o", 0); err != nil || !ok || id != w.lA {
		t.Fatalf("MarketMin %d %v %v", id, ok, err)
	}

	r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	items := r.Body["items"].([]any)
	if r.Code != 200 || len(items) != 5 {
		t.Fatalf("quotes %d %d %s", r.Code, len(items), r.Raw)
	}
	byShort := map[string]map[string]any{}
	for _, it := range items {
		m := it.(map[string]any)
		byShort[m["short_code"].(string)] = m
	}
	qf, qa, qc := byShort[shF], byShort[w.shA], byShort[w.shC]
	if items[0].(map[string]any)["short_code"] != shF || qf["is_lowest"] != false || qa["is_lowest"] != true {
		t.Fatalf("lowest: F=%v A=%v", qf["is_lowest"], qa["is_lowest"])
	}
	// 综合单价 (3×5 + 20)/4 = 8.75 元/M；有效 = 8.75 + 22000 × 5 ÷ 4000 = 36.25 元/M；每次 22000 × 5 元/M = 0.11 元
	if qf["overhead_bearer"] != "buyer" || num(qf["overhead_in_tokens"]) != 22000 || num(qf["per_request_overhead_micros"]) != 110_000 ||
		num(qf["effective_composite_micros_per_m"]) != 36_250_000 || num(qf["available_context_tokens"]) != 106_000 ||
		num(qf["per_request_overhead_max_micros"]) != 110_000 || num(qf["overhead_min_tokens"]) != 22000 || num(qf["overhead_median_tokens"]) != 22000 ||
		qf["overhead_unstable"] != false || qf["overhead_cache_hit_ppm"] != nil {
		t.Fatalf("F %v", qf)
	}
	// qwen-max：每次约 = 2000 × (0.5×0.1 + 0.5×1) 元/M = ¥0.0011；最高 = 3000 × 1 元/M = ¥0.003；标不固定
	rq := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "qwen-max"}, nil)
	if its := rq.Body["items"].([]any); rq.Code != 200 || len(its) != 1 {
		t.Fatalf("qwen quotes %s", rq.Raw)
	} else if q := its[0].(map[string]any); q["short_code"] != shQ || q["overhead_unstable"] != true || num(q["per_request_overhead_micros"]) != 1_100 ||
		num(q["per_request_overhead_max_micros"]) != 3_000 || num(q["overhead_min_tokens"]) != 500 || num(q["overhead_median_tokens"]) != 2000 ||
		num(q["overhead_cache_hit_ppm"]) != 500_000 || q["overhead_cache_source"] != "traffic" {
		t.Fatalf("qwen %v", q)
	}
	if qa["overhead_bearer"] != "seller" || qa["overhead_in_tokens"] != nil || num(qa["per_request_overhead_micros"]) != 0 ||
		qa["effective_composite_micros_per_m"] != nil || num(qa["available_context_tokens"]) != 128_000 || qa["overhead_bearer_pending"] != nil {
		t.Fatalf("A %v", qa)
	}
	if qc["overhead_bearer"] != "seller" || num(qc["overhead_in_tokens"]) != 1000 || num(qc["per_request_overhead_micros"]) != 0 ||
		num(qc["available_context_tokens"]) != 127_000 || qc["overhead_bearer_pending"] != "buyer" || qc["overhead_bearer_effective_at"] == nil {
		t.Fatalf("C %v", qc)
	}
	// 只看纯净计费
	r = call(t, w.h.quotes, ctx, "/x?overhead=clean", map[string]string{"code": "gpt-4o"}, nil)
	if items := r.Body["items"].([]any); r.Code != 200 || len(items) != 4 {
		t.Fatalf("clean filter %d %s", r.Code, r.Raw)
	}
	for _, it := range r.Body["items"].([]any) {
		if it.(map[string]any)["short_code"] == shF {
			t.Fatal("clean filter kept buyer listing")
		}
	}
	if r = call(t, w.h.quotes, ctx, "/x?overhead=all", map[string]string{"code": "gpt-4o"}, nil); r.Code != 400 {
		t.Fatalf("bad overhead param %d", r.Code)
	}
	// 智能路由区间：默认不含 buyer 挂牌；allow_overhead=true 时含
	r = call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	sr := r.Body["smart_range"].(map[string]any)
	r2 := call(t, w.h.quotes, ctx, "/x?allow_overhead=true", map[string]string{"code": "gpt-4o"}, nil)
	sr2 := r2.Body["smart_range"].(map[string]any)
	if num(sr2["listings"]) != num(sr["listings"])+1 || num(sr2["in_min_micros_per_m"]) != 5_000_000 || num(sr["in_min_micros_per_m"]) == 5_000_000 {
		t.Fatalf("smart range %v / %v", sr, sr2)
	}

	// 挂牌详情
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": shF}, nil)
	if r.Code != 200 || r.Body["overhead_bearer"] != "buyer" || num(r.Body["overhead_in_tokens"]) != 22000 ||
		num(r.Body["per_request_overhead_micros"]) != 110_000 || num(r.Body["available_context_tokens"]) != 106_000 ||
		num(r.Body["effective_composite_micros_per_m"]) != 36_250_000 {
		t.Fatalf("listing detail %d %s", r.Code, r.Raw)
	}

	// 快速买入：读账号偏好；指定 buyer 挂牌带每次固定成本；只有 buyer 挂牌的模型提示会 503
	bctx := testfx.UserCtx(ctx, w.buyer)
	r = call(t, w.h.quickBuy, bctx, "/x?model=gpt-4o", nil, nil)
	n0 := num(r.Body["smart_range"].(map[string]any)["listings"])
	if r.Code != 200 || r.Body["allow_overhead"] != false || r.Body["no_clean_warning"] != false {
		t.Fatalf("quick-buy default %s", r.Raw)
	}
	r = call(t, w.h.quickBuy, bctx, "/x?model=qwen-max", nil, nil)
	if r.Code != 200 || r.Body["smart_range"] != nil || r.Body["no_clean_warning"] != true || r.Body["no_official_warning"] != false {
		t.Fatalf("quick-buy only buyer %s", r.Raw)
	}
	r = call(t, w.h.quickBuy, bctx, "/x?model=gpt-4o&listing="+shF, nil, nil)
	if l, _ := r.Body["listing"].(map[string]any); r.Code != 200 || l["overhead_bearer"] != "buyer" || num(l["per_request_overhead_micros"]) != 110_000 {
		t.Fatalf("quick-buy pinned buyer %s", r.Raw)
	}
	exec(`INSERT INTO routing_prefs (user_id, route_source, allow_overhead) VALUES ($1, $2, true)`, w.buyer, enum.RouteAny)
	r = call(t, w.h.quickBuy, bctx, "/x?model=gpt-4o", nil, nil)
	if r.Code != 200 || r.Body["allow_overhead"] != true || num(r.Body["smart_range"].(map[string]any)["listings"]) != n0+1 {
		t.Fatalf("quick-buy allow %s", r.Raw)
	}
	r = call(t, w.h.quickBuy, bctx, "/x?model=qwen-max", nil, nil)
	if r.Code != 200 || r.Body["smart_range"] == nil || r.Body["no_clean_warning"] != false {
		t.Fatalf("quick-buy only buyer allowed %s", r.Raw)
	}
}

func TestBuildQuoteOverhead(t *testing.T) {
	n := int64(22000)
	ctxLen := int64(16000)
	src := func(bearer int16, max *int64, ctx *int64) overheadSrc {
		return overheadSrc{Bearer: bearer, Max: max, PriceIn: 2_000_000, PriceCacheRead: 2_000_000, Composite: 3_500_000, ContextLen: ctx,
			RefTokens: 4000, UnstableAbs: 1000, UnstablePPM: 100_000}
	}
	o := buildQuoteOverhead(src(enum.OverheadBuyer, &n, &ctxLen))
	if o.PerRequestOverheadMicros != 44_000 || o.PerRequestOverheadMaxMicros != 44_000 || o.EffectiveCompositeMicrosPerM == nil ||
		*o.EffectiveCompositeMicrosPerM != 14_500_000 || o.AvailableContextTokens == nil || *o.AvailableContextTokens != 0 ||
		*o.OverheadMinTokens != 22000 || *o.OverheadMedianTokens != 22000 || o.OverheadUnstable {
		t.Fatalf("buyer %+v", o)
	}
	// 未实测（NULL）按 0：没有每次固定成本，有效单价 = 综合单价；上下文没登记为 nil
	o = buildQuoteOverhead(src(enum.OverheadBuyer, nil, nil))
	if o.PerRequestOverheadMicros != 0 || *o.EffectiveCompositeMicrosPerM != 3_500_000 || o.AvailableContextTokens != nil || o.OverheadInTokens != nil ||
		o.OverheadMinTokens != nil {
		t.Fatalf("unmeasured %+v", o)
	}
	o = buildQuoteOverhead(src(enum.OverheadSeller, &n, nil))
	if o.PerRequestOverheadMicros != 0 || o.PerRequestOverheadMaxMicros != 0 || o.EffectiveCompositeMicrosPerM != nil {
		t.Fatalf("seller %+v", o)
	}
	// astra 一类（4100～22860，中位数 18300）、附加部分 96% 命中缓存、缓存读价为输入价 1/10：
	// 每次约 = 18300 × (0.96×0.2 + 0.04×2) 元/百万 = ¥0.0049776 → 4978 微元；最高 = 22860 × 2 = ¥0.04572；比价用期望值；可用上下文按上限扣
	lo, med, mx, h := int64(4100), int64(18300), int64(22860), int64(960_000)
	s := src(enum.OverheadBuyer, &mx, ptr64(60000))
	s.Min, s.Median, s.CachePPM, s.CacheSrc, s.PriceCacheRead = &lo, &med, &h, ptr16(2), 200_000
	o = buildQuoteOverhead(s)
	if !o.OverheadUnstable || o.PerRequestOverheadMicros != 4_978 || o.PerRequestOverheadMaxMicros != 45_720 ||
		*o.EffectiveCompositeMicrosPerM != 3_500_000+18300*272_000/4000 || *o.AvailableContextTokens != 60000-22860 ||
		o.OverheadCacheSource == nil || *o.OverheadCacheSource != "traffic" {
		t.Fatalf("astra %+v eff %v", o, *o.EffectiveCompositeMicrosPerM)
	}
}

func ptr64(v int64) *int64 { return &v }
func ptr16(v int16) *int16 { return &v }
