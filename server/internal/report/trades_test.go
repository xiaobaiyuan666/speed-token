package report

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestAdminTradeDetails(t *testing.T) {
	f := setup(t)
	f.seed(t)
	pool := f.d.DB
	testfx.Seller(t, pool, enum.KYCEnterprise, false) // 已过审无成交
	extra, _ := testfx.Listing(t, pool, testfx.Asset(t, pool, f.seller, "第二条", "other.example.com", false), testfx.ListingOpt{Model: "gpt-4o", PriceIn: 15_000_000, PriceOut: 75_000_000})
	testfx.UsageRecord(t, pool, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: extra, Model: "gpt-4o", BuyerCost: 1_000, Fee: 80, Income: 920, At: f.yday})
	f.rollAll(t)
	ctx := context.Background()
	fin := testfx.StaffCtx(ctx, 1, enum.RoleFinance)
	ops := testfx.StaffCtx(ctx, 2, enum.RoleOperator)
	const path = "/api/admin/overview"
	week := "?from=" + f.today.AddDate(0, 0, -6).Format(time.DateOnly) + "&to=" + f.today.Format(time.DateOnly)
	card := call(t, f.h.adminOverview, fin, path+"?range=7d&todos=0")
	c := card.Body["cards"].(map[string]any)
	sellers := func(role context.Context, query string) tradeList[tradeSeller] {
		t.Helper()
		r := call(t, f.h.adminTradeSellers, role, path+"/sellers"+week+query)
		var out tradeList[tradeSeller]
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil {
			t.Fatalf("sellers: %s", r.Raw)
		}
		return out
	}
	a := sellers(ops, "&view=active")
	if a.Total != 2 || a.Total != num(c["active_sellers"]) || a.Gross != nil || a.Items[0].Gross != nil || a.Items[0].Fee != nil {
		t.Fatalf("active role or count: %+v", a)
	}
	all := sellers(fin, "&view=gross&page_size=1")
	third := sellers(fin, "&view=gross&ownership=third")
	self := sellers(fin, "&view=gross&ownership=self")
	if len(all.Items) != 1 || all.Total != 2 || *all.Gross != num(c["gross_micros"]) || *all.Gross != *self.Gross+*third.Gross || *third.Gross != num(c["third_party_gross_micros"]) || *third.Gross != 63000 || *self.Gross != 1200 || self.Items[0].Fee != nil || *third.Items[0].Fee != num(c["platform_fee_micros"]) || third.Items[0].Listings != 2 || third.Items[0].Buyers != 1 {
		t.Fatalf("sales totals: %+v %+v %+v cards=%v", all, third, self, c)
	}
	seller := ids.Format(ids.User, f.seller)
	calls := func(window string) tradeList[tradeCall] {
		t.Helper()
		r := call(t, f.h.adminTradeCalls, fin, path+"/trades"+window+"&seller_id="+seller+"&page_size=1")
		var out tradeList[tradeCall]
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil {
			t.Fatalf("calls: %s", r.Raw)
		}
		return out
	}
	if rows := calls(week); rows.Total != 5 || len(rows.Items) != 1 || rows.Items[0].RequestID == "" || *rows.Gross != *third.Gross {
		t.Fatalf("calls: %+v", rows)
	}
	day := f.yday.Format(time.DateOnly)
	if rows := calls("?from=" + day + "&to=" + day); *rows.Gross < 11000 || rows.Items[0].RequestTime.Before(f.yday) || !rows.Items[0].RequestTime.Before(f.today) {
		t.Fatalf("Beijing day: %+v", rows)
	}
	// 迟到的记录先出现在原始扣款明细，不能悄悄算进报表汇总。
	testfx.UsageRecord(t, pool, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: extra, Model: "gpt-4o", BuyerCost: 20, Fee: 2, Income: 18, At: f.yday})
	if *calls(week).Gross != 63020 || *sellers(fin, "&view=gross&ownership=third").Gross != 63000 {
		t.Fatal("late call")
	}
	for _, tc := range []struct {
		role   context.Context
		query  string
		status int
	}{
		{ctx, week + "&view=active", 401}, {ops, week + "&view=gross", 403}, {fin, week + "&view=active&ownership=relay", 400}, {fin, "?view=gross", 400}, {fin, "?view=gross&from=2020-01-01&to=2020-05-01", 400},
	} {
		if r := call(t, f.h.adminTradeSellers, tc.role, path+"/sellers"+tc.query); r.Code != tc.status {
			t.Fatalf("access %d: %s", tc.status, r.Raw)
		}
	}
	if r := call(t, f.h.adminTradeCalls, ops, path+"/trades"+week+"&seller_id="+seller); r.Code != 403 {
		t.Fatalf("ops calls %s", r.Raw)
	}
}
