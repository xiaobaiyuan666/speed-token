package verification

import (
	"context"
	"slices"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 旧口径基线（最短请求中位数 4385，luna 实测）第一次按新口径抽检测出 max 22860：只重新定基，不判明显变大、不暂停，记审计。
func TestOverheadLegacyBaselineRebase(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 4385, overhead_min_tokens = 4385, overhead_median_tokens = 4385,
		overhead_baseline_tokens = 4385, overhead_last_tokens = 4385, overhead_baseline_legacy = true,
		overhead_measured_at = now() - interval '2 days' WHERE id = $1`, f.listingID)
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: astraOverhead})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	o := readOverhead(t, f)
	if o.status != enum.ListingListed || !eq(o.in, 22860) || !eq(o.base, 22860) || !eq(o.last, 22860) {
		t.Fatalf("listing %+v", o)
	}
	var legacy bool
	var audits int
	_ = pool.QueryRow(ctx, `SELECT overhead_baseline_legacy FROM listings WHERE id = $1`, f.listingID).Scan(&legacy)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'listing.overhead_rebaseline'`).Scan(&audits)
	if legacy || audits != 1 {
		t.Fatalf("legacy=%v audits=%d", legacy, audits)
	}
	r := latestReport(t, pool, f.listingID)
	v17 := checkOf(r, CheckOverhead)
	if v17 == nil || v17.Status != StPass || v17.Metrics["overhead_rebaseline"] != true || v17.Metrics["overhead_increased"] != nil {
		t.Fatalf("V17 %+v", v17)
	}
	if !slices.ContainsFunc(r.Items.Notes, func(n string) bool { return strings.Contains(n, "更新为 22860") }) {
		t.Fatalf("notes %v", r.Items.Notes)
	}
	// 定基以后照常判：下一次抽检跳到 30000 → 明显变大（> 22860 × 1.2 且多出 ≥ 1000）
	fn := func(req ProbeRequest) int64 {
		if promptText(req) == overheadPrompts[2] {
			return 30000
		}
		return astraOverhead(req)
	}
	s2, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: fn})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s2)
	if o := readOverhead(t, f); o.status != enum.ListingPaused || o.pauseReason != enum.PauseOverhead || !eq(o.in, 22860) {
		t.Fatalf("after rebase %+v", o)
	}
}

// 抽检测出的 max 低于当前生效上限（跳档上游这次没碰到高档）时，生效上限不降；min / 中位数取本次实测。
func TestOverheadSpotCheckNeverLowersMax(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 22860, overhead_min_tokens = 4100, overhead_median_tokens = 18300,
		overhead_baseline_tokens = 22860, overhead_last_tokens = 22860, overhead_measured_at = now() - interval '2 days' WHERE id = $1`, f.listingID)
	baselineForFake(t, pool, f.model, 0, 100000)
	low := func(req ProbeRequest) int64 {
		if promptText(req) == okPrompt {
			return 18300
		}
		return 4100
	}
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: low})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	o := readOverhead(t, f)
	if o.status != enum.ListingListed || !eq(o.in, 22860) || !eq(o.base, 22860) || !eq(o.last, 18300) {
		t.Fatalf("listing %+v", o)
	}
	var lo, med *int64
	_ = pool.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens FROM listings WHERE id = $1`, f.listingID).Scan(&lo, &med)
	if !eq(lo, 4100) || !eq(med, 4100) {
		t.Fatalf("min=%v med=%v", lo, med)
	}
	// 小幅升高（未到「明显变大」）：上限跟着升
	up := func(req ProbeRequest) int64 {
		if promptText(req) == okPrompt {
			return 23500
		}
		return 4100
	}
	s2, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: up})
	if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
		t.Fatal(err)
	}
	runAll(t, s2)
	if o := readOverhead(t, f); o.status != enum.ListingListed || !eq(o.in, 23500) || !eq(o.base, 22860) {
		t.Fatalf("raise %+v", o)
	}
}

// 滚动汇总——
//   - 一次偏低的探活观测不下调 min，旧观测出了窗口后 min 回到报告值；
//   - 探活样本够、流量不够时缓存命中比例用探活中位数（来源 3）；
//   - 买家流量不封顶观测：超过上限的笔数可见；buyer 挂牌流量中位数明显高于平台中位数 → 风控事件 + 提前抽检。
func TestOverheadStatsReviewFixes(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: astraOverhead})
	// 报告：min 4100、每条提示词中位数 [22860, 4100, 4100, 4100]（中位数 4100），上限 22860；buyer 承担
	rep := ids.New()
	mustExec(t, pool, `INSERT INTO verification_reports (id, listing_id, trigger, scope, state, overhead_tokens, overhead_min_tokens, overhead_median_tokens,
		overhead_prompt_tokens, created_at, finished_at)
		SELECT $1, $2, $3, 1, $4, 22860, 4100, 4100, '{22860,4100,4100,4100}', now() - interval '1 day', now() - interval '1 day'`,
		rep, f.listingID, enum.TriggerListing, StateFinished)
	mustExec(t, pool, `UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 22860, overhead_min_tokens = 0, overhead_median_tokens = 4100,
		overhead_baseline_tokens = 22860, overhead_last_tokens = 22860, overhead_report_id = $2, overhead_cache_verify_ppm = 0, overhead_cache_ppm = 0,
		overhead_cache_source = 1, overhead_measured_at = now() - interval '1 day' WHERE id = $1`, f.listingID, rep)
	live := func(o, cr int64) {
		mustExec(t, pool, `INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, in_tokens, cache_read_tokens,
			overhead_observed, created_at) VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8, $7, now() - interval '1 hour')`,
			ids.New(), ids.NewRequestID(), f.listingID, f.sellerID, PurposeLiveness, CheckLiveness, o, cr)
	}
	// 上一轮被单次低值拉到 0 的生效 min（listings 里 0），这一轮只有一次 0 观测：min 回到报告值 4100
	live(0, 0)
	for range 5 {
		live(4100, 2050) // 探活命中 50%
	}
	if _, err := s.OverheadStats(ctx); err != nil {
		t.Fatal(err)
	}
	var lo, med *int64
	var cache *int64
	var src *int16
	read := func() {
		if err := pool.QueryRow(ctx, `SELECT overhead_min_tokens, overhead_median_tokens, overhead_cache_ppm, overhead_cache_source FROM listings WHERE id = $1`,
			f.listingID).Scan(&lo, &med, &cache, &src); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if !eq(lo, 4100) || !eq(med, 4100) || !eq(cache, 500_000) || src == nil || *src != 3 {
		t.Fatalf("min=%v med=%v cache=%v src=%v", lo, med, cache, src)
	}
	// 买家流量：25 笔，平台计数 1000，上游 1000 + 22000（卖家把 prompt_tokens 多报到接近上限；封顶 adj 看不出来）；
	// 另有 2 笔超过上限；1 笔输入侧没校准（不算）
	traffic := func(n int, up, meter int64, uncal bool) {
		for range n {
			mustExec(t, pool, `INSERT INTO usage_records (id, litellm_call_id, user_id, listing_id, model_code, usage_source, call_type, billing_state,
				request_time, source, overhead_tokens, overhead_bearer, upstream_in_tokens, meter_in, in_uncalibrated)
				VALUES ($1, $2, $3, $4, $5, 1, 1, $6, now() - interval '2 hours', 1, LEAST($7::bigint - $8::bigint, 22860), 2, $7, $8, $9)`,
				ids.New(), ids.NewRequestID(), f.sellerID, f.listingID, f.model, enum.BillingCharged, up, meter, uncal)
		}
	}
	traffic(25, 23000, 1000, false)
	traffic(2, 30000, 1000, false)
	traffic(1, 90000, 1000, true)
	if _, err := s.OverheadStats(ctx); err != nil {
		t.Fatal(err)
	}
	var rawN, above int
	var rawMed, rawMax *int64
	var check *int16
	if err := pool.QueryRow(ctx, `SELECT traffic_raw_n, traffic_raw_median, traffic_raw_max, traffic_above_max_n, buyer_check FROM listing_overhead_stats
		WHERE listing_id = $1`, f.listingID).Scan(&rawN, &rawMed, &rawMax, &above, &check); err != nil {
		t.Fatal(err)
	}
	if rawN != 27 || !eq(rawMed, 22000) || !eq(rawMax, 29000) || above != 2 || check == nil || *check != 2 {
		t.Fatalf("raw n=%d med=%v max=%v above=%d check=%v", rawN, rawMed, rawMax, above, check)
	}
	var events, sampled int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM risk_events WHERE rule_code = 'metering_mismatch' AND subject_id = $1 AND evidence->>'kind' = 'overhead_buyer_traffic'`,
		f.listingID).Scan(&events)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM verification_reports WHERE listing_id = $1 AND trigger = $2 AND state IN (1, 2)`,
		f.listingID, enum.TriggerSample).Scan(&sampled)
	if events != 1 || sampled != 1 {
		t.Fatalf("events=%d sampled=%d", events, sampled)
	}
	// 同一天再跑：不重复记事件
	if _, err := s.OverheadStats(ctx); err != nil {
		t.Fatal(err)
	}
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM risk_events WHERE rule_code = 'metering_mismatch' AND subject_id = $1`, f.listingID).Scan(&events)
	if events != 1 {
		t.Fatalf("dedupe %d", events)
	}
}

// V17 连发同一前缀，第 2 次起必然命中缓存；验真值只取第一个样本（冷缓存保守估计），热缓存中位数只作指标。
func TestOverheadCacheVerifyUsesFirstSample(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingVerifying, nil, ptr(60000))
	baselineForFake(t, pool, f.model, 0, 100000)
	pr := &fakeProber{prices: f.prices, overhead: 4000, cachePPM: 960_000, coldFirst: true, echoPass: true}
	s, _ := newTestService(t, pool, pr)
	s.OverrideParams = func(p *params) { p.RateProbeSeconds = 1; p.IDUniquenessN = 5 }
	if _, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID); err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r := latestReport(t, pool, f.listingID)
	v17 := checkOf(r, CheckOverhead)
	if v17 == nil || num(v17.Metrics["overhead_cache_hit_ppm"]) != 0 || num(v17.Metrics["overhead_cache_hit_ppm_warm"]) != 960_000 {
		t.Fatalf("V17 %+v", v17)
	}
	var verify *int64
	_ = pool.QueryRow(ctx, `SELECT overhead_cache_verify_ppm FROM listings WHERE id = $1`, f.listingID).Scan(&verify)
	if !eq(verify, 0) {
		t.Fatalf("verify %v", verify)
	}
}

// gpt-6-astra 跳档场景（真实挂牌上架验真只碰到 0～18368，已知还有约 22860 档）。抽检「只升不降」：
//   - 抽检碰到更高、但没到「明显变大」（≤ 基线 ×1.2 或多出 < 1000）的档 → 生效上限立即抬到本次 max，基线不动；
//   - 之后抽检只碰到低档 → 上限不降；
//   - 碰到 22860 档（比基线 18368 高 24.5%，多出 4492）→ 判明显变大：在售挂牌暂停、上限不动、最近实测记 22860，
//     等运营复核解除暂停时认可（基线 = 上限 = 22860，asset.resetOverheadBaseline，见 asset/overhead_test.go）。
//     「明显变大」比的是基线（18368），不是已抬高的上限（21000）。
func TestOverheadSpotCheckTierJumpAstra(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE listings SET overhead_in_tokens = 18368, overhead_min_tokens = 0, overhead_median_tokens = 18300,
		overhead_baseline_tokens = 18368, overhead_last_tokens = 18368, overhead_measured_at = now() - interval '2 days' WHERE id = $1`, f.listingID)
	baselineForFake(t, pool, f.model, 0, 100000)
	spot := func(fn func(ProbeRequest) int64) ohListing {
		t.Helper()
		s, _ := newTestService(t, pool, &fakeProber{prices: f.prices, overheadFn: fn})
		if _, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerSample, Scope: ScopeMeter}); err != nil {
			t.Fatal(err)
		}
		runAll(t, s)
		return readOverhead(t, f)
	}
	tiers := func(top int64) func(ProbeRequest) int64 {
		return func(req ProbeRequest) int64 {
			switch promptText(req) {
			case okPrompt:
				return top
			case overheadPrompts[0]:
				return 4100
			}
			return 18300
		}
	}
	// 1. 碰到 21000 档（+14%）：上限抬到 21000，基线不动
	if o := spot(tiers(21000)); o.status != enum.ListingListed || !eq(o.in, 21000) || !eq(o.base, 18368) || !eq(o.last, 21000) {
		t.Fatalf("raise to 21000: %+v", o)
	}
	// 2. 只碰到低档（max 18300）：上限不降
	if o := spot(tiers(4100)); o.status != enum.ListingListed || !eq(o.in, 21000) || !eq(o.last, 18300) {
		t.Fatalf("never lower: %+v", o)
	}
	// 3. 碰到 22860 档：明显变大 → 暂停，上限不动，最近实测 22860
	o := spot(astraOverhead)
	if o.status != enum.ListingPaused || o.pauseReason != enum.PauseOverhead || !eq(o.in, 21000) || !eq(o.base, 18368) || !eq(o.last, 22860) {
		t.Fatalf("tier jump to 22860: %+v", o)
	}
	v17 := checkOf(latestReport(t, pool, f.listingID), CheckOverhead)
	if v17 == nil || v17.Status != StFail || v17.Reason != ReasonOverheadIncreased || v17.Metrics["overhead_increased"] != true {
		t.Fatalf("V17 %+v", v17)
	}
}
