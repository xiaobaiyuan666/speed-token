package market

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerBuyerScopes(t *testing.T) {
	today := time.Now().In(clock.Shanghai)
	start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, clock.Shanghai)
	now := start.Add(time.Hour)
	d, _ := testfx.Deps(t, now)
	h := &handlers{d: d, cache: &Cache{}}
	p := d.DB
	for _, model := range []string{"oak", "fir"} {
		testfx.Model(t, p, model, "木", enum.OriginOverseas, 1_000_000, 2_000_000)
	}
	me := testfx.Seller(t, p, enum.KYCEnterprise, false)
	other := testfx.Seller(t, p, enum.KYCEnterprise, false)
	buyerA, buyerB, buyerC := testfx.User(t, p), testfx.User(t, p), testfx.User(t, p)
	excluded := testfx.User(t, p)
	asset := testfx.Asset(t, p, me, "一", "one.example", false)
	l1, _ := testfx.Listing(t, p, asset, testfx.ListingOpt{Model: "oak", PriceIn: 1_000_000, PriceOut: 2_000_000, PriceFrom: now.AddDate(0, 0, -40)})
	l2, _ := testfx.Listing(t, p, testfx.Asset(t, p, me, "二", "two.example", false), testfx.ListingOpt{Model: "oak", PriceFrom: now.Add(time.Hour), PriceIn: 5_000_000, PriceOut: 5_000_000})
	l3, _ := testfx.Listing(t, p, asset, testfx.ListingOpt{Model: "fir", PriceIn: 2_000_000, PriceOut: 3_000_000})
	notMine, _ := testfx.Listing(t, p, testfx.Asset(t, p, other, "三", "other.example", false), testfx.ListingOpt{Model: "oak", PriceIn: 500_000, PriceOut: 500_000, PriceFrom: start.AddDate(0, 0, -2)})
	ctx := testfx.UserCtx(context.Background(), me)
	if _, err := p.Exec(ctx, `UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, notMine, now); err != nil {
		t.Fatal(err)
	}
	use := func(id, uid int64, at time.Time, cost int64, bs int16) {
		seller, model := me, "oak"
		if id == l3 {
			model = "fir"
		}
		if id == notMine {
			seller = other
		}
		testfx.UsageRecord(t, p, testfx.Usage{UserID: uid, SellerID: seller, ListingID: id, Model: model, BuyerCost: cost, Income: cost, At: at, BillingState: bs})
	}
	// 北京零点前后两笔，期间在同一天重复调用、跨挂牌和跨模型调用。
	use(l1, buyerA, start.Add(-time.Second), 12, 0)
	use(l1, buyerA, start, 12, 0)
	use(l2, buyerA, start, 12, 0)
	use(l1, buyerB, start.Add(-time.Second), 12, 0)
	use(l2, buyerB, start, 12, 0)
	use(l1, buyerC, start.Add(-time.Second), 12, 0)
	use(l3, buyerC, start, 12, 0)
	use(l3, buyerC, now, 12, 0)
	use(l1, excluded, start, 0, 0)
	use(l1, excluded, start, 12, enum.BillingFailed)
	use(l1, excluded, start, 12, enum.BillingPlatformPaid)
	use(l1, me, start, 12, 0)
	use(l1, excluded, now.Add(time.Second), 12, 0)
	use(l1, excluded, start.AddDate(0, 0, -6).Add(-time.Second), 12, 0)
	use(notMine, excluded, start, 12, 0)
	check := func(m map[string]any, paid, repeat float64) {
		t.Helper()
		b := m["buyers"].(map[string]any)
		if b["paid"] != paid || b["repeat"] != repeat || len(b) != 2 {
			t.Fatalf("扣费买家或跨日复购不符 %v，期望 %v / %v", b, paid, repeat)
		}
	}
	overview := func(params string) map[string]any {
		t.Helper()
		r := call(t, h.sellerAnalytics, ctx, "/?"+params, nil, nil)
		if r.Code != 200 || strings.Contains(string(r.Raw), "user_id") || strings.Contains(string(r.Raw), "buyer_id") {
			t.Fatalf("经营分析 %d %s", r.Code, r.Raw)
		}
		return r.Body
	}
	all := overview("days=7")
	check(all, 3, 3)
	for _, item := range all["models"].([]any) {
		m := item.(map[string]any)
		if m["model_code"] == "fir" {
			check(m, 1, 0)
		} else {
			check(m, 3, 2)
		}
	}
	for _, item := range all["listings"].([]any) {
		m := item.(map[string]any)
		switch m["listing_id"] {
		case ids.Format(ids.Listing, l1):
			check(m, 3, 1)
			if m["asset_id"] != ids.Format(ids.Asset, asset) || m["price"].(map[string]any)["total"] != float64(1) {
				t.Fatal(m)
			}
		case ids.Format(ids.Listing, l2):
			check(m, 2, 0)
			if m["price"] != nil {
				t.Fatal("尚未生效的报价不参与比价")
			}
		case ids.Format(ids.Listing, l3):
			check(m, 1, 0)
		default:
			t.Fatal("非本店挂牌")
		}
	}
	trend := all["trend"].([]any)
	for i, day := range trend {
		expected := float64(0)
		if i >= 5 {
			expected = 3
		}
		if day.(map[string]any)["paid_buyers"] != expected {
			t.Fatal(day)
		}
	}
	check(overview("days=30"), 4, 3)
	check(overview("days=7&model=fir"), 1, 0)
	check(overview("days=7&model=oak"), 3, 2)
	check(overview("days=7&model=unknown"), 0, 0)
	detail := call(t, h.sellerAnalyticsListing, ctx, "/?days=7", map[string]string{"id": ids.Format(ids.Listing, l1)}, nil)
	check(detail.Body["listing"].(map[string]any), 3, 1)
	if detail.Body["trend"].([]any)[6].(map[string]any)["paid_buyers"] != float64(1) {
		t.Fatal(detail.Raw)
	}
}
