package pricing_test

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
)

// 批量入账的内存求值（PriceHistory.At、FeeRateFrom）必须与逐条查库的 PriceAt、FeeRateAt 逐点一致。
func TestHistoryMatchesPointQueries(t *testing.T) {
	k := testkit.New(t, pricing.Register)
	ctx := context.Background()
	k.Model("deepseek-chat", "DeepSeek", 2_000_000, 8_000_000)
	seller := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(seller.ID, "a.example.com", "deepseek-chat", enum.ListingListed, 1_800_000, 7_000_000, now.Add(-time.Hour))
	path := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID) + "/price-changes"
	// 降价（下一整分钟生效）→ 涨价（24 小时后生效，并作废尚未生效的降价）→ 再降价：有已作废、已截止、未来生效的版本
	for _, p := range [][2]int64{{1_500_000, 6_000_000}, {1_900_000, 7_000_000}, {1_700_000, 7_000_000}} {
		if r := seller.Do("POST", path, map[string]any{"price_in_micros_per_m": p[0], "price_out_micros_per_m": p[1]}); r.Status != 200 {
			t.Fatalf("price change %d %s", r.Status, r.Body)
		}
		k.Clock.Advance(90 * time.Second)
	}
	// 服务费：平台两段（第二段下限更高）、卖家特殊一段、一条未通过的（不参与）
	k.PlatformFee(80_000, 30_000, now.Add(-2*time.Hour))
	k.Exec(`UPDATE service_fee_rules SET effective_to = $1 WHERE scope = 1`, now.Add(10*time.Minute))
	k.PlatformFee(90_000, 60_000, now.Add(10*time.Minute))
	k.Exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, effective_to, status) VALUES ($1, 2, $2, 50000, 0, $3, $4, 2)`,
		ids.New(), seller.ID, now.Add(-30*time.Minute), now.Add(30*time.Minute))
	k.Exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES ($1, 2, $2, 10000, 0, $3, 1)`,
		ids.New(), seller.ID, now.Add(-time.Hour))

	h, err := pricing.LoadPriceHistory(ctx, k.D.DB, f.ListingID)
	if err != nil {
		t.Fatal(err)
	}
	plat, err := pricing.LoadPlatformFeeRules(ctx, k.D.DB)
	if err != nil {
		t.Fatal(err)
	}
	sel, err := pricing.LoadSellerFeeRules(ctx, k.D.DB, seller.ID)
	if err != nil {
		t.Fatal(err)
	}
	for d := -3 * time.Hour; d <= 26*time.Hour; d += 37 * time.Second {
		at := now.Add(d)
		want, werr := pricing.PriceAt(ctx, k.D.DB, f.ListingID, at)
		got, gerr := h.At(at)
		if (werr == nil) != (gerr == nil) || (werr == nil && want.ID != got.ID) {
			t.Fatalf("price at %v: db=%v/%v mem=%v/%v", d, want, werr, got, gerr)
		}
		wf, werr := pricing.FeeRateAt(ctx, k.D.DB, seller.ID, at)
		gf, gerr := pricing.FeeRateFrom(plat, sel, at)
		if (werr == nil) != (gerr == nil) || wf != gf {
			t.Fatalf("fee at %v: db=%+v/%v mem=%+v/%v", d, wf, werr, gf, gerr)
		}
		if d > 25*time.Hour {
			d += 30 * time.Minute // 远端稀疏一些
		}
	}
}
