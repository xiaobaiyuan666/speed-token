package asset_test

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 卖家挂牌 DTO 的近 1 小时质量档位由后端给：与报价表同一函数 market.QualityTier——
// 成功率 ≥ 95% 正常、80%–95% 降权、< 80% 或 route_tier = 兜底层为兜底；样本不足 market_min_samples 时只看路由层级。
func TestSellerListingQualityTier(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	from := k.Clock.Now().Add(-30 * 24 * time.Hour)
	mk := func(host string, sr, n int, tier int16) string {
		f := k.Listing(s.ID, host, "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
		k.Exec(`INSERT INTO listing_metrics (listing_id, time_window, success_rate_ppm, sample_n) VALUES ($1, $2, $3, $4)`, f.ListingID, enum.Window1h, sr, n)
		k.Exec(`UPDATE listings SET route_tier = $2 WHERE id = $1`, f.ListingID, tier)
		return ids.Format(ids.Listing, f.ListingID)
	}
	want := map[string]string{
		mk("qt1.example.com", 990_000, 100, enum.TierNormal):   "normal",
		mk("qt2.example.com", 950_000, 100, enum.TierNormal):   "normal",
		mk("qt3.example.com", 949_999, 100, enum.TierNormal):   "degraded",
		mk("qt4.example.com", 790_000, 100, enum.TierNormal):   "fallback",
		mk("qt5.example.com", 500_000, 10, enum.TierNormal):    "normal", // 样本不足
		mk("qt6.example.com", 990_000, 100, enum.TierFallback): "fallback",
	}
	r := s.Do("GET", "/api/console/sell/listings?page_size=50", nil)
	if r.Status != 200 {
		t.Fatalf("list %d %s", r.Status, r.Body)
	}
	seen := 0
	for _, it := range r.M(t)["items"].([]any) {
		m := it.(map[string]any)
		if w, ok := want[m["id"].(string)]; ok {
			seen++
			if m["quality_tier"] != w {
				t.Errorf("%s: quality_tier %v want %s (metrics %v)", m["id"], m["quality_tier"], w, m["metrics_1h"])
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("seen %d of %d", seen, len(want))
	}
}
