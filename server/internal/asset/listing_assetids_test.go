package asset_test

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 我的挂牌只拉本页资产下的挂牌（GET /sell/listings?asset_ids=a,b），不传时照旧全部；格式不对 400。
func TestSellerListingsByAssetIDs(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	from := k.Clock.Now().Add(-30 * 24 * time.Hour)
	a := k.Listing(s.ID, "p6a.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	b := k.Listing(s.ID, "p6b.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)
	c := k.Listing(s.ID, "p6c.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, from)

	got := func(q string) map[string]bool {
		t.Helper()
		r := s.Do("GET", "/api/console/sell/listings?page_size=100"+q, nil)
		if r.Status != 200 {
			t.Fatalf("list %s: %d %s", q, r.Status, r.Body)
		}
		out := map[string]bool{}
		for _, it := range r.M(t)["items"].([]any) {
			out[it.(map[string]any)["asset_id"].(string)] = true
		}
		return out
	}
	fa, fb, fc := ids.Format(ids.Asset, a.AssetID), ids.Format(ids.Asset, b.AssetID), ids.Format(ids.Asset, c.AssetID)
	if m := got("&asset_ids=" + fa + "," + fb); len(m) != 2 || !m[fa] || !m[fb] || m[fc] {
		t.Fatalf("asset_ids 筛选不对：%v", m)
	}
	if m := got(""); !m[fa] || !m[fb] || !m[fc] {
		t.Fatalf("不传 asset_ids 应返回全部：%v", m)
	}
	if r := s.Do("GET", "/api/console/sell/listings?asset_ids=bad", nil); r.Status != 400 {
		t.Fatalf("格式不对应 400，得到 %d", r.Status)
	}
}
