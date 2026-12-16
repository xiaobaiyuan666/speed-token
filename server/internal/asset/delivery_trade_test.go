package asset_test

import (
	"net/http"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/report"
)

// 两家卖家分别收到同一请求的第一次尝试和重试。用三次独立计量提交模拟分批入账和
// 成功记录重投。原始尝试可追查，但买家、卖家和运营只在实际交付的挂牌上计一笔。
func TestMarketDeliveryToLogs(t *testing.T) {
	k := testkit.New(t, billing.Register, market.Register, report.Register)
	buyer, a, b := k.User(), k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	ops := k.Staff(enum.RoleOperator)
	const model = "gpt-4o"
	now := k.Clock.Now()
	from := now.Add(-time.Hour)
	k.Model(model, "OpenAI", 2_000_000, 8_000_000)
	k.Exec(`UPDATE models_catalog SET count_method=$1,meter_rebill=false WHERE model_code=$2`, enum.CountRatio, model)
	k.PlatformFee(80_000, 30_000, from)
	first := k.Listing(a.ID, "first.example.com", model, enum.ListingListed, 1_800_000, 7_200_000, from)
	second := k.Listing(b.ID, "second.example.com", model, enum.ListingListed, 1_800_000, 7_200_000, from)
	k.Exec(`INSERT INTO wallets(user_id,cash_refundable) VALUES($1,1000000)`, buyer.ID)
	base := ids.NewRequestID()
	fail := billing.Meter{RequestID: base, BaseRequestID: base, UserID: buyer.ID, ListingID: first.ListingID, CallType: enum.CallChat, StartedAt: now.Add(-time.Second), EndedAt: now, StatusCode: 502}
	in, out := int64(20000), int64(5000)
	ok := billing.Meter{RequestID: base + ".1", BaseRequestID: base, Attempt: 1, UserID: buyer.ID, ListingID: second.ListingID, CallType: enum.CallChat,
		StartedAt: now, EndedAt: now.Add(time.Second), StatusCode: 200, UsageSeen: true, ContentForwarded: true,
		Usage: engine.Usage{InputTokens: in, OutputTokens: out}, MeterIn: &in, MeterOut: &out, CountMethod: enum.CountRatio}
	k.Clock.Advance(2 * time.Second)
	svc := billing.New(k.D)
	for _, m := range []billing.Meter{fail, ok, ok} {
		if err := svc.SubmitMeters(k.Ctx(), []billing.Meter{m}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(c *testkit.Client, path string, dst any) {
		t.Helper()
		r := c.Do(http.MethodGet, path, nil)
		if r.Status != 200 {
			t.Fatalf("%s: %d %s", path, r.Status, r.Body)
		}
		r.Decode(t, dst)
	}
	type rows struct {
		Items []struct {
			ID        string `json:"listing_id"`
			Requests  int    `json:"requests"`
			Delivered *int   `json:"delivered"`
			Outcome   string `json:"delivery_outcome"`
		} `json:"items"`
	}
	firstID, secondID := ids.Format(ids.Listing, first.ListingID), ids.Format(ids.Listing, second.ListingID)
	var pub, admin rows
	get(k.Anon(), "/api/market/models/"+model+"/delivery", &pub)
	if len(pub.Items) != 2 {
		t.Fatal(pub)
	}
	for _, item := range pub.Items {
		if item.Delivered != nil || item.ID == firstID && item.Requests != 0 || item.ID == secondID && item.Requests != 1 {
			t.Fatalf("public: %+v", pub)
		}
	}
	get(ops, "/api/admin/market-supply/listing-delivery?model="+model+"&window=7d", &admin)
	if len(admin.Items) != 1 || admin.Items[0].ID != secondID || admin.Items[0].Requests != 1 || *admin.Items[0].Delivered != 1 {
		t.Fatalf("admin: %+v", admin)
	}
	for _, tc := range []struct {
		c    *testkit.Client
		id   string
		want int
	}{{a, firstID, 0}, {b, secondID, 1}} {
		var summary, logs rows
		get(tc.c, "/api/console/sell/listings/"+tc.id+"/delivery?window=7d", &summary)
		get(tc.c, "/api/console/sell/logs?listing_id="+tc.id+"&delivery_outcome=all", &logs)
		if len(summary.Items) != 1 || summary.Items[0].Requests != tc.want || len(logs.Items) != tc.want || tc.want == 1 && logs.Items[0].Outcome != "delivered" {
			t.Fatal(summary, logs)
		}
	}
	if k.Count(`SELECT count(*) FROM wallets WHERE user_id=$1 AND cash_refundable=928000`, buyer.ID) != 1 ||
		k.Count(`SELECT count(*) FROM settlement_entries WHERE buyer_id=$1 AND seller_id=$2 AND gross_amount=72000 AND platform_fee=5760`, buyer.ID, b.ID) != 1 {
		t.Fatal("expected one debit and one sale")
	}
}
