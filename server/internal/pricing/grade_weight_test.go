package pricing_test

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/pricing"
)

// 卖家等级「观察」的挂牌权重乘 seller_grade_watch_weight_ppm（ComputeWeights 的 GradeFactor）；1 与 0 都不降权。
func TestComputeWeightsGradeFactor(t *testing.T) {
	p := pricing.WeightParams{MinSamples: 50}
	in := []pricing.WeightInput{
		{ListingID: 1, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100},
		{ListingID: 2, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100, GradeFactor: 0.5},
		{ListingID: 3, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 100, GradeFactor: 1},
		{ListingID: 4, Composite: 100, SR: f64(0.99), TTFTms: f64(400), Samples: 5, GradeFactor: 0.5}, // 本挂牌样本不足也降（等级是卖家 30 天汇总）
	}
	got := pricing.ComputeWeights(in, p)
	full := got[0].Weight
	if got[2].Weight != full {
		t.Fatalf("factor 1 changed weight: %+v", got)
	}
	if d := got[1].Weight*2 - full; d < -1 || d > 1 {
		t.Fatalf("watch weight %d, full %d", got[1].Weight, full)
	}
	if got[1].Tier != enum.TierNormal {
		t.Fatalf("watch must stay in normal tier: %+v", got[1])
	}
	in[3].GradeFactor = 0
	base := pricing.ComputeWeights(in, p)[3].Weight
	if got[3].Weight >= base {
		t.Fatalf("insufficient-sample listing not demoted: %d vs %d", got[3].Weight, base)
	}
}

// RunWeights 读 seller_grades：观察卖家的挂牌权重减半（系数可配），其他等级不变；没有等级行按正常。
func TestRunWeightsSellerGrade(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("glm-4-plus", "智谱", 5_000_000, 5_000_000)
	now := k.Clock.Now()
	sA, sB, sC := k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	la := k.Listing(sA.ID, "a.example.com", "glm-4-plus", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-30*24*time.Hour))
	lb := k.Listing(sB.ID, "b.example.com", "glm-4-plus", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-30*24*time.Hour))
	lc := k.Listing(sC.ID, "c.example.com", "glm-4-plus", enum.ListingListed, 2_000_000, 8_000_000, now.Add(-30*24*time.Hour))
	for _, id := range []int64{la.ListingID, lb.ListingID, lc.ListingID} {
		k.Exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, ttft_p50_ms, sample_n) VALUES ($1, 2, 990000, 400, 200)`, id)
	}
	k.Exec(`INSERT INTO seller_grades (seller_id, grade, is_new, grade_day, computed_at, changed_at) VALUES ($1, 3, false, '2026-11-14', now(), now()),
		($2, 1, false, '2026-11-14', now(), now())`, sB.ID, sC.ID) // B 观察、C 优选、A 没有等级行
	weight := func(id int64) int {
		var w int
		if err := k.D.DB.QueryRow(ctx, `SELECT weight FROM listings WHERE id = $1`, id).Scan(&w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	if err := pricing.RunWeights(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	wa, wb, wc := weight(la.ListingID), weight(lb.ListingID), weight(lc.ListingID)
	if wc != wa || wb*2 < wa-1 || wb*2 > wa+1 {
		t.Fatalf("weights A %d B(watch) %d C(preferred) %d", wa, wb, wc)
	}
	k.Setting("seller_grade_watch_weight_ppm", "250000")
	if err := pricing.RunWeights(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if wb2 := weight(lb.ListingID); wb2*4 < wa-2 || wb2*4 > wa+2 {
		t.Fatalf("watch factor 0.25: A %d B %d", wa, wb2)
	}
}
