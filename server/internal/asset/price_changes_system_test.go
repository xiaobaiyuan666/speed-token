package asset_test

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 系统代提交的改价次数：挂牌 DTO 区分系统代提交的改价（created_by 为空：自动调价规则、跟随上游成本）；计数规则不变，系统代调照旧占每 24 小时改价次数。
func TestListingPriceChangesSystem(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(s.ID, "s7.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	ins := func(createdBy any, at time.Time) {
		k.Exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, change_kind, created_by, created_at, canceled_at)
			VALUES ($1, $2, 12000000, 48000000, 12000000, 12000000, $3, 1, $4, $3, $3)`, ids.New(), f.ListingID, at, createdBy)
	}
	ins(nil, now.Add(-time.Hour))    // 系统代调
	ins(s.ID, now.Add(-2*time.Hour)) // 卖家手动
	ins(nil, now.Add(-25*time.Hour)) // 24 小时以前，不算
	r := s.Do("GET", "/api/console/sell/listings?page_size=100", nil)
	if r.Status != 200 {
		t.Fatalf("list %d %s", r.Status, r.Body)
	}
	id := ids.Format(ids.Listing, f.ListingID)
	for _, it := range r.M(t)["items"].([]any) {
		m := it.(map[string]any)
		if m["id"] != id {
			continue
		}
		if m["price_changes_system"] != float64(1) {
			t.Fatalf("price_changes_system = %v，应为 1", m["price_changes_system"])
		}
		if m["price_changes_left"] != float64(1) { // 默认每 24 小时 3 次：系统 1 + 手动 1
			t.Fatalf("price_changes_left = %v，应为 1", m["price_changes_left"])
		}
		return
	}
	t.Fatalf("没找到挂牌 %s", id)
}
