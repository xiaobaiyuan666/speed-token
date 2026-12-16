package market

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerPriceEffect(t *testing.T) {
	today := time.Now().In(clock.Shanghai)
	now := time.Date(today.Year(), today.Month(), today.Day(), 12, 0, 0, 0, clock.Shanghai)
	d, _ := testfx.Deps(t, now)
	ctx := context.Background()
	p := d.DB
	h := handlers{d: d, cache: &Cache{}}
	testfx.Model(t, p, "demo", "test", enum.OriginDomestic, 1_000_000, 3_000_000)
	me := testfx.Seller(t, p, enum.KYCEnterprise, false)
	asset := testfx.Asset(t, p, me, "main", "demo.example", false)
	lid, _ := testfx.Listing(t, p, asset, testfx.ListingOpt{Model: "demo", PriceFrom: now.Add(-10 * 24 * time.Hour), PriceIn: 1_000_000, PriceOut: 3_000_000})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	path := map[string]string{"id": ids.Format(ids.Listing, lid)}
	effects := func(days string) []PriceEffect {
		t.Helper()
		r := call(t, h.sellerAnalyticsListing, testfx.UserCtx(ctx, me), "/?days="+days, path, nil)
		var out AnalyticsListingResp
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil || out.PriceChanges == nil || strings.Contains(r.Raw, "user_id") || strings.Contains(r.Raw, "price_id") {
			t.Fatal(r.Code, r.Raw)
		}
		return out.PriceChanges
	}
	if len(effects("7")) != 0 {
		t.Fatal("初次上架不是调价")
	}
	var first int64
	if err := p.QueryRow(ctx, `SELECT current_price_id FROM listings WHERE id=$1`, lid).Scan(&first); err != nil {
		t.Fatal(err)
	}
	change := func(old int64, start time.Time, price int64) int64 {
		t.Helper()
		exec(`UPDATE listing_prices SET effective_to=$2 WHERE id=$1`, old, start)
		next := ids.New()
		exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from,change_kind)
            VALUES($1,$2,$3,3000000,500000,1000000,$4,1)`, next, lid, price, start)
		return next
	}
	// 两次调价相距 36 小时，第二次正好在北京时间 0 点。
	left := now.Add(-4 * 24 * time.Hour)
	right := left.Add(36 * time.Hour)
	second := change(first, left, 900000)
	third := change(second, right, 800000)
	future := change(third, now.Add(time.Hour), 700000)
	exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from,change_kind,canceled_at)
        VALUES($1,$2,4000000,5000000,500000,1000000,$3,2,$4)`, ids.New(), lid, right, right.Add(-time.Hour))
	if rows := effects("7"); len(rows) != 2 || rows[0].After.Calls != 0 || rows[1].Before.Excluded != 0 {
		t.Fatalf("无成交也要显示已生效的调价 %+v", rows)
	}
	a, b := testfx.User(t, p), testfx.User(t, p)
	use := func(buyer, price int64, at time.Time, amount int64, state int16) {
		t.Helper()
		id := testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: me, ListingID: lid, Model: "demo", At: at, BuyerCost: amount, Income: amount * 9 / 10, BillingState: state})
		if price != 0 {
			exec(`UPDATE usage_records SET price_id=$2 WHERE id=$1`, id, price)
		}
	}
	use(a, first, left.Add(-36*time.Hour), 100, 0)
	use(a, first, left.Add(-36*time.Hour-time.Microsecond), 1000, 0)
	use(b, second, left, 100, 0)
	use(b, second, left.Add(13*time.Hour), 200, 0)
	use(a, second, right.Add(-time.Microsecond), 300, 0)
	use(a, third, right, 400, 0)
	use(a, third, right.Add(24*time.Hour), 500, 0)
	use(b, third, right.Add(36*time.Hour), 1000, 0)
	use(b, second, right, 1000, 0)
	use(a, 0, right.Add(time.Hour), 1000, 0)
	use(b, third, right.Add(2*time.Hour), 0, 0)
	use(b, third, right.Add(3*time.Hour), 1000, enum.BillingPlatformPaid)
	use(me, third, right.Add(4*time.Hour), 1000, 0)
	use(b, third, right.Add(5*time.Hour), 1000, enum.BillingFailed)
	exec(`UPDATE usage_records SET paid_by_cash_refundable=0,paid_by_gift=buyer_cost WHERE buyer_cost=500`)
	all := effects("7")
	if len(all) != 2 || !all[0].EffectiveAt.Equal(right) || !all[1].EffectiveAt.Equal(left) {
		t.Fatalf("调价顺序 %+v", all)
	}
	up, down := all[0], all[1]
	if !up.Start.Equal(left) || !up.End.Equal(right.Add(36*time.Hour)) || !down.Start.Equal(left.Add(-36*time.Hour)) || !down.End.Equal(right) {
		t.Fatalf("观察窗口 %+v", all)
	}
	if up.Before != down.After || !up.Before.CrossesDay || !up.After.CrossesDay || up.Before.In != 900000 || up.Before.Calls != 3 || up.Before.Gross != 600 || up.Before.Buyers != (BuyerCounts{Paid: 2, Repeat: 1}) || down.Before.Gross != 100 {
		t.Fatalf("前一时间段 %+v", all)
	}
	if up.After.In != 800000 || up.After.Calls != 2 || up.After.Excluded != 2 || up.After.Gross != 900 || up.After.Income != 810 || up.After.Buyers != (BuyerCounts{Paid: 1, Repeat: 1}) {
		t.Fatalf("新价 %+v", up.After)
	}
	if len(effects("3")) != 0 {
		t.Fatal("调价前的成交不能超出统计期")
	}
	if brief := effects("4"); len(brief) != 1 || brief[0].After.Calls != 1 || brief[0].Before.Calls != 2 || brief[0].Before.CrossesDay || brief[0].After.CrossesDay {
		t.Fatalf("统计期截短 %+v", brief)
	}
	other := testfx.Seller(t, p, enum.KYCEnterprise, false)
	if r := call(t, h.sellerAnalyticsListing, testfx.UserCtx(ctx, other), "/?days=7", path, nil); r.Code != 404 {
		t.Fatal(r.Code)
	}
	exec(`UPDATE listing_prices SET effective_to=effective_to-interval '1 minute' WHERE id=$1`, second)
	if rows := effects("7"); len(rows) != 1 || !rows[0].EffectiveAt.Equal(left) {
		t.Fatalf("不能跨越断价 %+v", rows)
	}
	exec(`UPDATE listing_prices SET change_kind=0 WHERE id=$1`, second)
	if len(effects("7")) != 0 {
		t.Fatal("跳过草稿重定价")
	}
	// 两次定价只有未启用的缓存读价不同，不应出现调价。启用缓存后可比，且只取已过去的 30 分钟。
	recent := now.Add(-30 * time.Minute)
	exec(`UPDATE listing_prices SET effective_to=$2, cache_supported=false WHERE id=$1`, third, recent)
	exec(`UPDATE listing_prices SET effective_from=$2, price_in=800000, cache_supported=false, price_cache_read=300000 WHERE id=$1`, future, recent)
	if len(effects("7")) != 0 {
		t.Fatal("未启用的缓存价变化不能算调价")
	}
	exec(`UPDATE listing_prices SET cache_supported=true WHERE id=$1`, future)
	if rows := effects("7"); len(rows) != 1 || !rows[0].Start.Equal(now.Add(-time.Hour)) || !rows[0].End.Equal(now) || rows[0].Before.Cache || !rows[0].After.Cache {
		t.Fatalf("近期调价 %+v", rows)
	}
}
