package verification

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// V17 多提示词测分布、缓存命中比例；探活轮换与滚动汇总。

// astraOverhead 模拟 gpt-6-astra 实测：同一模型按请求内容在三档之间跳。
func astraOverhead(req ProbeRequest) int64 {
	p := promptText(req)
	switch {
	case p == okPrompt:
		return 22860
	case p == overheadPrompts[0]:
		return 4100
	}
	return 18300
}

func TestOverheadPromptsShape(t *testing.T) {
	if len(overheadPrompts) < 6 {
		t.Fatalf("至少 6 条：%d", len(overheadPrompts))
	}
	seen := map[string]bool{okPrompt: true}
	for _, p := range overheadPrompts {
		if seen[p] || len([]rune(p)) > 60 || !isOverheadProbe(overheadReq(p)) || isMinimal(overheadReq(p)) {
			t.Fatalf("prompt %q", p)
		}
		seen[p] = true
	}
	if isOverheadProbe(ProbeRequest{System: "x", Messages: []Message{{Role: "user", Content: overheadPrompts[1]}}}) {
		t.Fatal("带 system 的不是附加量探针")
	}
	// 探活轮换覆盖全部提示词（含 okPrompt），负数也能取模
	got := map[string]bool{}
	for n := int64(-3); n < int64(len(overheadPrompts)+1)*2; n++ {
		got[livenessPrompt(n)] = true
	}
	if len(got) != len(overheadPrompts)+1 {
		t.Fatalf("rotation %d", len(got))
	}
}

// 上架验真：附加量按内容跳档 → 分布 4100 / 18300 / 22860，判不固定（不失败）；生效值存 max、min、中位数；
// V4 用上限扣减后不误判；补充观测写进 V17 指标；附加部分 96% 命中缓存 → 验真值 960000 ppm，生效来源 verification。
func TestOverheadDistributionListing(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, ptr(60000))
	baselineForFake(t, pool, f.model, 0, 100000)
	pr := &fakeProber{prices: f.prices, overheadFn: astraOverhead, cachePPM: 960_000, echoPass: true}
	s, _ := newTestService(t, pool, pr)
	s.OverrideParams = func(p *params) { p.RateProbeSeconds = 1; p.IDUniquenessN = 5 }
	rid, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
	if err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r := latestReport(t, pool, f.listingID)
	if r.ID != rid || r.Verdict == nil || *r.Verdict != enum.VerdictPass {
		t.Fatalf("verdict %v error %v groups %+v", r.Verdict, r.ErrorCode, r.Items.Groups[GroupMetering])
	}
	v17 := checkOf(r, CheckOverhead)
	if v17 == nil || v17.Status != StPass || num(v17.Metrics["overhead_input_tokens"]) != 22860 || num(v17.Metrics["overhead_max"]) != 22860 ||
		num(v17.Metrics["overhead_min"]) != 4100 || num(v17.Metrics["overhead_median"]) != 18300 || v17.Metrics["overhead_unstable"] != true ||
		num(v17.Metrics["overhead_cache_hit_ppm"]) < 959_900 || num(v17.Metrics["overhead_cache_hit_ppm"]) > 960_000 {
		t.Fatalf("V17 %+v", v17.Metrics)
	}
	if num(v17.Metrics["overhead_other_samples"]) == 0 || num(v17.Metrics["overhead_other_max"]) != 18300 {
		t.Fatalf("补充观测 %+v", v17.Metrics)
	}
	if !slices.ContainsFunc(r.Items.Notes, func(n string) bool {
		return strings.Contains(n, "附加提示词约") && strings.Contains(n, "4100～22860")
	}) {
		t.Fatalf("notes %v", r.Items.Notes)
	}
	if v4 := checkOf(r, CheckMeter); v4 == nil || v4.Status != StPass {
		t.Fatalf("V4 %+v", v4)
	}
	var in, lo, med, cache, verifyCache *int64
	var src *int16
	if err := pool.QueryRow(ctx, `SELECT overhead_in_tokens, overhead_min_tokens, overhead_median_tokens, overhead_cache_ppm, overhead_cache_verify_ppm,
		overhead_cache_source FROM listings WHERE id = $1`, f.listingID).Scan(&in, &lo, &med, &cache, &verifyCache, &src); err != nil {
		t.Fatal(err)
	}
	near := func(p *int64, v int64) bool { return p != nil && *p <= v && *p > v-200 }
	if !eq(in, 22860) || !eq(lo, 4100) || !eq(med, 18300) || !near(cache, 960_000) || !near(verifyCache, 960_000) || src == nil || *src != 1 {
		t.Fatalf("listing in=%v min=%v med=%v cache=%v/%v src=%v", in, lo, med, cache, verifyCache, src)
	}
	var rmin, rmed *int64
	var per []int64
	if err := pool.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens, overhead_prompt_tokens FROM verification_reports WHERE id = $1`, rid).
		Scan(&rmin, &rmed, &per); err != nil {
		t.Fatal(err)
	}
	if !eq(rmin, 4100) || !eq(rmed, 18300) || len(per) != 1+len(overheadPrompts) || per[0] != 22860 {
		t.Fatalf("report min=%v med=%v per=%v", rmin, rmed, per)
	}
	// 原始观测：V17 与最短请求都记 overhead_observed（不封顶），其他检测项为 NULL
	var obs, nonObs int
	_ = pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE overhead_observed IS NOT NULL), count(*) FILTER (WHERE check_code = $2 AND overhead_observed IS NULL)
		FROM verification_probe_calls WHERE report_id = $1`, rid, CheckOverhead).Scan(&obs, &nonObs)
	if obs < len(overheadPrompts)+10 || nonObs != 0 {
		t.Fatalf("observed %d / V17 without %d", obs, nonObs)
	}
	// 卖家视图带分布
	gvs, _ := groupViews(r, false)
	for _, g := range gvs {
		if g.Code == GroupMetering && (num(g.Metrics["overhead_min"]) != 4100 || g.Metrics["overhead_unstable"] != true) {
			t.Fatalf("seller metrics %+v", g.Metrics)
		}
	}
	b, err := Badges(ctx, pool, []int64{f.listingID})
	if err != nil || num(b[f.listingID].Metering["overhead_min"]) != 4100 || b[f.listingID].Metering["overhead_unstable"] != true {
		t.Fatalf("badge %+v %v", b[f.listingID], err)
	}
}

// 「明显变大」按 max 比：基线 22860，抽检里有一条提示词跳到 30000 → 暂停；中位数没变也一样。
func TestOverheadIncreaseUsesMax(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 22860, overhead_min_tokens = 4100, overhead_median_tokens = 18300,
		overhead_baseline_tokens = 22860, overhead_last_tokens = 22860, overhead_measured_at = now() - interval '2 days' WHERE id = $1`, f.listingID)
	baselineForFake(t, pool, f.model, 0, 100000)
	fn := func(req ProbeRequest) int64 {
		if promptText(req) == overheadPrompts[2] {
			return 30000
		}
		return astraOverhead(req)
	}
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: fn})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	o := readOverhead(t, f)
	if o.status != enum.ListingPaused || o.pauseReason != enum.PauseOverhead || !eq(o.in, 22860) || !eq(o.last, 30000) {
		t.Fatalf("listing %+v", o)
	}
	var lo, med, lastMed *int64
	_ = pool.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens, overhead_last_median_tokens FROM listings WHERE id = $1`, f.listingID).Scan(&lo, &med, &lastMed)
	if !eq(lo, 4100) || !eq(med, 18300) || !eq(lastMed, 18300) {
		t.Fatalf("生效分布不动：min=%v med=%v last_med=%v", lo, med, lastMed)
	}
}

// 探活：按轮换提示词发请求，记原始观测；滚动汇总把探活观测合进 min / 中位数（上限不动），
// buyer 挂牌买家流量样本够时缓存命中比例改用流量中位数，不够时用验真值。
func TestOverheadLivenessAndStats(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 22860, overhead_min_tokens = 18300, overhead_median_tokens = 22860,
		overhead_baseline_tokens = 22860, overhead_last_tokens = 22860, overhead_cache_verify_ppm = 500000, overhead_cache_ppm = 500000,
		overhead_cache_source = 1, overhead_measured_at = now() - interval '1 day' WHERE id = $1`, f.listingID)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: astraOverhead})
	if err := s.livenessOne(ctx, f.listingID); err != nil {
		t.Fatal(err)
	}
	var observed *int64
	var check string
	if err := pool.QueryRow(ctx, `SELECT check_code, overhead_observed FROM verification_probe_calls WHERE listing_id = $1 AND purpose = $2`,
		f.listingID, PurposeLiveness).Scan(&check, &observed); err != nil {
		t.Fatal(err)
	}
	if check != CheckLiveness || observed == nil || (*observed != 22860 && *observed != 18300 && *observed != 4100) {
		t.Fatalf("liveness observed %v", observed)
	}
	// 再造几条探活观测：两次 4100、一次超过上限
	for _, o := range []int64{4100, 4100, 40000} {
		mustExec(t, pool, `INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, in_tokens, cache_read_tokens,
			overhead_observed, created_at) VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8, $7, now() - interval '1 hour')`,
			ids.New(), ids.NewRequestID(), f.listingID, f.sellerID, PurposeLiveness, CheckLiveness, o, o*9/10)
	}
	// 实测时间之前的观测不算
	mustExec(t, pool, `INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, in_tokens, overhead_observed, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, true, 10, 10, now() - interval '3 days')`, ids.New(), ids.NewRequestID(), f.listingID, f.sellerID, PurposeLiveness, CheckLiveness)

	// 流量样本不足（5 < 20）：缓存比例仍用验真值
	insertTraffic := func(n int, adj, cacheRead int64) {
		for i := 0; i < n; i++ {
			mustExec(t, pool, `INSERT INTO usage_records (id, litellm_call_id, user_id, listing_id, model_code, usage_source, call_type, billing_state,
				request_time, source, overhead_tokens, overhead_bearer, upstream_cache_read_tokens)
				VALUES ($1, $2, $3, $4, $5, 1, 1, $6, now() - interval '2 hours', 1, $7, 2, $8)`,
				ids.New(), ids.NewRequestID(), f.sellerID, f.listingID, f.model, enum.BillingCharged, adj, cacheRead)
		}
	}
	insertTraffic(5, 22000, 21120)
	if _, err := s.OverheadStats(ctx); err != nil {
		t.Fatal(err)
	}
	var lo, med, in, cache *int64
	var src *int16
	read := func() {
		if err := pool.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens, overhead_in_tokens, overhead_cache_ppm, overhead_cache_source
			FROM listings WHERE id = $1`, f.listingID).Scan(&lo, &med, &in, &cache, &src); err != nil {
			t.Fatal(err)
		}
	}
	read()
	// 池 = [生效中位数 22860] ∪ 探活 [x, 4100, 4100, 40000]：min 下调到 4100，中位数夹在上限内，上限不动
	if !eq(in, 22860) || !eq(lo, 4100) || med == nil || *med > 22860 || *med < 4100 || !eq(cache, 500_000) || src == nil || *src != 1 {
		t.Fatalf("after stats: min=%v med=%v in=%v cache=%v src=%v", lo, med, in, cache, src)
	}
	var liveN, aboveMax, trafficN, cacheN int
	var tMed *int64
	if err := pool.QueryRow(ctx, `SELECT live_n, above_max_n, traffic_n, traffic_cache_n, traffic_adj_median FROM listing_overhead_stats WHERE listing_id = $1`,
		f.listingID).Scan(&liveN, &aboveMax, &trafficN, &cacheN, &tMed); err != nil {
		t.Fatal(err)
	}
	if liveN != 4 || aboveMax != 1 || trafficN != 5 || cacheN != 5 || !eq(tMed, 22000) {
		t.Fatalf("stats live=%d above=%d traffic=%d cache=%d med=%v", liveN, aboveMax, trafficN, cacheN, tMed)
	}
	// 样本够了：缓存命中比例改用流量中位数（21120 / 22000 = 96%），来源 traffic
	insertTraffic(20, 22000, 21120)
	if _, err := s.OverheadStats(ctx); err != nil {
		t.Fatal(err)
	}
	read()
	if !eq(cache, 960_000) || src == nil || *src != 2 {
		t.Fatalf("traffic cache %v src %v", cache, src)
	}
	// 再验真一次：验真值更新，但来源是流量时生效值不被覆盖
	mustExec(t, pool, `UPDATE listings SET status = $2, listed_at = now() - interval '2 days' WHERE id = $1`, f.listingID, enum.ListingListed)
	baselineForFake(t, pool, f.model, 0, 100000)
	s2, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: astraOverhead, cachePPM: 300_000})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s2)
	var verify *int64
	_ = pool.QueryRow(ctx, `SELECT overhead_cache_ppm, overhead_cache_verify_ppm FROM listings WHERE id = $1`, f.listingID).Scan(&cache, &verify)
	if !eq(cache, 960_000) || !eq(verify, 300_000) {
		t.Fatalf("cache %v verify %v", cache, verify)
	}
	// 改为 seller：缓存比例回到验真值
	mustExec(t, pool, `UPDATE listings SET overhead_bearer = 1 WHERE id = $1`, f.listingID)
	if _, err := s.OverheadStats(ctx); err != nil {
		t.Fatal(err)
	}
	read()
	if !eq(cache, 300_000) || src == nil || *src != 1 {
		t.Fatalf("seller cache %v src %v", cache, src)
	}
	_ = time.Now
}
