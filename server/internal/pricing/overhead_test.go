package pricing_test

import (
	"context"
	"math"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// 附加提示词的比价：P_min 只在 seller 挂牌里取，buyer 挂牌 Sp 截断到 1；组里加入 buyer 挂牌不改变 seller 挂牌的权重。
func TestComputeWeightsOverhead(t *testing.T) {
	p := pricing.WeightParams{MinSamples: 50}
	sellers := []pricing.WeightInput{
		{ListingID: 1, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
		{ListingID: 2, Composite: 150, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
	}
	alone := pricing.ComputeWeights(sellers, p)
	// buyer 挂牌的有效综合单价（60）低于 seller 最低价：不进 P_min，Sp 截断到 1
	mixed := pricing.ComputeWeights(append(append([]pricing.WeightInput{}, sellers...),
		pricing.WeightInput{ListingID: 3, Composite: 60, Buyer: true, SR: f64(0.99), TTFTms: f64(400), Samples: 100}), p)
	for i := range alone {
		if alone[i].Weight != mixed[i].Weight || alone[i].Score != mixed[i].Score {
			t.Fatalf("seller weight changed by buyer listing: %+v vs %+v", alone[i], mixed[i])
		}
	}
	if mixed[2].Weight != mixed[0].Weight || mixed[2].Score > 1+1e-9 {
		t.Fatalf("buyer Sp must clamp to 1: %+v", mixed[2])
	}
	// 有效单价高于 seller 最低价时按它降分
	dear := pricing.ComputeWeights(append(append([]pricing.WeightInput{}, sellers...),
		pricing.WeightInput{ListingID: 4, Composite: 400, Buyer: true, SR: f64(0.99), TTFTms: f64(400), Samples: 100}), p)
	if want := 0.5*0.25 + 0.3*clampTest((0.99-0.80)/(0.995-0.80)) + 0.2; math.Abs(dear[2].Score-want) > 1e-9 {
		t.Fatalf("buyer score %v want %v", dear[2].Score, want)
	}
	// 组里只有 buyer 挂牌：P_min 在全组取
	onlyBuyer := pricing.ComputeWeights([]pricing.WeightInput{
		{ListingID: 5, Composite: 200, Buyer: true, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
		{ListingID: 6, Composite: 400, Buyer: true, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
	}, p)
	if onlyBuyer[0].Weight <= onlyBuyer[1].Weight {
		t.Fatalf("only buyer group must still rank by price: %+v", onlyBuyer)
	}
}

func clampTest(x float64) float64 { return math.Max(0, math.Min(1, x)) }

// RunWeights 按有效综合单价（综合单价 + 附加量 × 输入价 ÷ overhead_ref_request_tokens）给 buyer 挂牌打分，seller 挂牌不受影响。
func TestRunWeightsOverheadEffectiveComposite(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("glm-4-plus", "智谱", 5_000_000, 5_000_000)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	clean := k.Listing(s.ID, "c.example.com", "glm-4-plus", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-30*24*time.Hour))
	buyer := k.Listing(s.ID, "b.example.com", "glm-4-plus", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-30*24*time.Hour))
	k.Exec(`UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 22000 WHERE id = $1`, buyer.ListingID)
	k.Exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, sample_n) VALUES ($1, 2, 990000, 400, 200), ($2, 2, 990000, 400, 200)`,
		clean.ListingID, buyer.ListingID)
	if err := pricing.RunWeights(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	score := func(id int64) (int, int) {
		var ppm, w int
		_ = k.D.DB.QueryRow(ctx, `SELECT route_score_ppm, weight FROM listings WHERE id = $1`, id).Scan(&ppm, &w)
		return ppm, w
	}
	// 综合单价 (3×2 + 8)/4 = 3.5 元/M；有效 = 3.5 + 22000 × 2 ÷ 4000 = 14.5 元/M → Sp = 3.5/14.5
	ss := clampTest((0.99 - 0.80) / (0.995 - 0.80))
	wantClean := 0.5 + 0.3*ss + 0.2
	wantBuyer := 0.5*(3.5/14.5) + 0.3*ss + 0.2
	cs, cw := score(clean.ListingID)
	bs, bw := score(buyer.ListingID)
	if cs != int(math.Round(wantClean*1e6)) || bs != int(math.Round(wantBuyer*1e6)) || bw >= cw {
		t.Fatalf("scores clean %d/%d buyer %d/%d, want %v %v", cs, cw, bs, bw, wantClean, wantBuyer)
	}
	// 参考请求规模调大，buyer 挂牌吃亏变少
	k.Setting("overhead_ref_request_tokens", "44000")
	if err := pricing.RunWeights(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if bs2, _ := score(buyer.ListingID); bs2 != int(math.Round((0.5*(3.5/4.5)+0.3*ss+0.2)*1e6)) {
		t.Fatalf("ref 44000 score %d", bs2)
	}
	if cs2, _ := score(clean.ListingID); cs2 != cs {
		t.Fatalf("clean score changed %d → %d", cs, cs2)
	}
	// 比价用期望值——中位数 11000（上限 22000 不参与），附加部分一半命中缓存、缓存读价 0.2 元/M：
	// 折算输入价 = 0.5×0.2 + 0.5×2 = 1.1 元/M；有效 = 3.5 + 11000 × 1.1 ÷ 4000 = 6.525 元/M
	k.Setting("overhead_ref_request_tokens", "4000")
	k.Exec(`UPDATE listings SET overhead_median_tokens = 11000, overhead_min_tokens = 4000, overhead_cache_ppm = 500000, overhead_cache_source = 1 WHERE id = $1`, buyer.ListingID)
	k.Exec(`UPDATE listing_prices SET price_cache_read = 200000 WHERE listing_id = $1`, buyer.ListingID)
	if err := pricing.RunWeights(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if bs3, _ := score(buyer.ListingID); bs3 != int(math.Round((0.5*(3.5/6.525)+0.3*ss+0.2)*1e6)) {
		t.Fatalf("expected-cost score %d want %d", bs3, int(math.Round((0.5*(3.5/6.525)+0.3*ss+0.2)*1e6)))
	}
}

// 承担方式到期切换（seller→buyer 公示期满）：pricing.apply_scheduled 同一轮切换、清掉待生效、写审计；未到点的不动。
func TestApplyScheduledOverheadBearer(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("deepseek-chat", "DeepSeek", 2_000_000, 8_000_000)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	due := k.Listing(s.ID, "d.example.com", "deepseek-chat", enum.ListingListed, 1_800_000, 7_000_000, now.Add(-time.Hour))
	later := k.Listing(s.ID, "l.example.com", "deepseek-chat", enum.ListingListed, 1_800_000, 7_000_000, now.Add(-time.Hour))
	k.Exec(`UPDATE listings SET overhead_in_tokens = 22000, overhead_bearer_pending = 2, overhead_bearer_effective_at = $2 WHERE id = $1`,
		due.ListingID, now.Add(-time.Minute))
	k.Exec(`UPDATE listings SET overhead_in_tokens = 22000, overhead_bearer_pending = 2, overhead_bearer_effective_at = $2 WHERE id = $1`,
		later.ListingID, now.Add(time.Hour))
	if err := pricing.RunApplyScheduled(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	read := func(id int64) (int16, *int16, *time.Time) {
		var b int16
		var p *int16
		var at *time.Time
		_ = k.D.DB.QueryRow(ctx, `SELECT overhead_bearer, overhead_bearer_pending, overhead_bearer_effective_at FROM listings WHERE id = $1`, id).Scan(&b, &p, &at)
		return b, p, at
	}
	if b, p, at := read(due.ListingID); b != enum.OverheadBuyer || p != nil || at != nil {
		t.Fatalf("due not switched: %d %v %v", b, p, at)
	}
	if b, p, at := read(later.ListingID); b != enum.OverheadSeller || p == nil || at == nil {
		t.Fatalf("later switched early: %d %v %v", b, p, at)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.overhead_bearer_apply' AND object_id = $1`, ids.Format(ids.Listing, due.ListingID)); n != 1 {
		t.Fatalf("audit %d", n)
	}
	// 不同步引擎（承担方式不进 deployment）
	if n := k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1`, ids.Format(ids.Listing, due.ListingID)); n != 0 {
		t.Fatalf("engine sync %d", n)
	}
	// 再跑一次幂等；到点后另一条也切换
	k.Clock.Advance(2 * time.Hour)
	if err := pricing.RunApplyScheduled(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if b, p, _ := read(later.ListingID); b != enum.OverheadBuyer || p != nil {
		t.Fatalf("later not switched: %d %v", b, p)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.overhead_bearer_apply'`); n != 2 {
		t.Fatalf("audit total %d", n)
	}
}

// 最低价只取纯净计费挂牌：定价提示（sell-hint → MarketMinPrice）与 PriceRank 忽略单价更低的 buyer 挂牌。
func TestMarketMinAndRankExcludeBuyer(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	me := k.Seller(enum.KYCEnterprise)
	other := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	k.PlatformFee(80_000, 30_000, now.Add(-time.Hour))
	mine := k.Listing(me.ID, "me.example.com", "gpt-4o", enum.ListingListed, 10_000_000, 40_000_000, now.Add(-time.Hour))
	k.Listing(other.ID, "o.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-time.Hour))
	cheap := k.Listing(other.ID, "c.example.com", "gpt-4o", enum.ListingListed, 4_000_000, 16_000_000, now.Add(-time.Hour))
	k.Exec(`UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 22000 WHERE id = $1`, cheap.ListingID)

	r := me.Do("GET", "/api/console/hall/sell-hint?model=gpt-4o", nil)
	var h pricing.Hint
	r.Decode(t, &h)
	if r.Status != 200 || h.MarketMin == nil || h.MarketMin.In != 12_000_000 {
		t.Fatalf("market min must skip buyer listing: %d %+v", r.Status, h.MarketMin)
	}
	mm, err := pricing.MarketMinPrice(ctx, k.D.DB, k.D.Settings, k.Clock.Now(), "gpt-4o", 0)
	if err != nil || mm == nil || mm.ListingID != mine.ListingID {
		t.Fatalf("MarketMinPrice %+v %v", mm, err)
	}
	w := pricing.CompositeWeights(ctx, k.D.Settings)
	// seller 挂牌的名次只和 seller 挂牌比；buyer 挂牌自己也有名次（排在它的单价位置）
	if rank, total, err := pricing.PriceRank(ctx, k.D.DB, w, mine.ListingID); err != nil || rank != 1 || total != 2 {
		t.Fatalf("seller rank %d/%d %v", rank, total, err)
	}
	if rank, total, err := pricing.PriceRank(ctx, k.D.DB, w, cheap.ListingID); err != nil || rank != 1 || total != 3 {
		t.Fatalf("buyer rank %d/%d %v", rank, total, err)
	}
}
