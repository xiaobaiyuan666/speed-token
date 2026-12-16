package asset_test

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/report"
)

// 走控制台、站内信、实际计费与管理报表。只有网关计量由本地样例提供。
func TestDemandToCharge(t *testing.T) {
	k := testkit.New(t, market.Register, report.Register)
	buyer, seller, other := k.User(), k.Seller(enum.KYCEnterprise), k.Seller(enum.KYCEnterprise)
	ops := k.Staff(enum.RoleOperator)
	const code = "gpt-4o"
	const buy = "/api/console/buy/demands"
	const sell = "/api/console/sell/demands"
	from := k.Clock.Now().Add(-time.Hour)
	k.Model(code, "OpenAI", 2_000_000, 8_000_000)
	k.PlatformFee(80_000, 30_000, from)
	k.Exec(`INSERT INTO wallets(user_id,cash_refundable) VALUES($1,1000000)`, buyer.ID)
	l := k.Listing(seller.ID, "seller.example.com", code, enum.ListingListed, 1800000, 7200000, from)
	k.Exec(`UPDATE listings SET engine_state=2 WHERE id=$1`, l.ListingID)
	request := func(c *testkit.Client, method, path string, body any, want int) testkit.Resp {
		t.Helper()
		r := c.Do(method, path, body)
		if r.Status != want {
			t.Fatalf("%s %d: %s", path, r.Status, r.Body)
		}
		return r
	}
	stats := func(wait, responded, charged int) {
		t.Helper()
		var got struct {
			Items []struct{ Published, Waiting, Responded, Charged int }
		}
		request(ops, "GET", "/api/admin/market-supply/demands", nil, 200).Decode(t, &got)
		if len(got.Items) != 1 || got.Items[0].Published != 1 || got.Items[0].Waiting != wait || got.Items[0].Responded != responded || got.Items[0].Charged != charged {
			t.Fatalf("admin %d/%d/%d: %+v", wait, responded, charged, got)
		}
	}
	terms := map[string]any{"model_code": code, "max_in_micros_per_m": 1800000, "max_out_micros_per_m": 7200000}
	published := request(buyer, "POST", buy, terms, 200).M(t)
	id := published["id"].(string)
	mine := buy + "/" + id
	pending := sell + "/" + id
	if published["kind"] != "chat" || published["state"] != "open" {
		t.Fatal(published)
	}
	stats(1, 0, 0)
	const alerts = "/api/console/sell/demand-alerts"
	request(buyer, "PUT", alerts, map[string]bool{"enabled": true}, 403)
	request(seller, "PUT", alerts, map[string]bool{}, 400)
	request(seller, "PUT", alerts, map[string]bool{"enabled": true}, 200)
	job := market.New(k.D)
	if err := job.DemandAlertsJob(k.Ctx()); err != nil {
		t.Fatal(err)
	}
	if k.Count(`SELECT count(*) FROM messages WHERE user_id=$1 AND kind=$2 AND target='/sell?demands=ready'`, seller.ID, int16(notify.KindDemandReady)) != 1 {
		t.Fatal("seller did not receive a match")
	}
	outcomes := func(responded, charged int) {
		t.Helper()
		var got struct {
			Demands struct{ Responded, Charged int }
		}
		request(seller, "GET", "/api/console/sell/analytics?days=7&model="+code, nil, 200).Decode(t, &got)
		if got.Demands.Responded != responded || got.Demands.Charged != charged {
			t.Fatalf("seller outcomes: %+v", got)
		}
	}
	outcomes(0, 0)
	request(other, "GET", mine+"/charges", nil, 404)
	request(buyer, "POST", buy, terms, 409)
	request(other, "GET", mine, nil, 404)
	request(other, "POST", mine+"/close", nil, 404)
	request(buyer, "GET", sell, nil, 403)
	list := request(seller, "GET", sell+"?model=GPT-4&page_size=8", nil, 200)
	if !strings.Contains(string(list.Body), id) || strings.Contains(string(list.Body), "buyer_id") {
		t.Fatal(string(list.Body))
	}
	var ls struct{ Items []map[string]any }
	request(seller, "GET", pending+"/listings", nil, 200).Decode(t, &ls)
	if len(ls.Items) != 1 || ls.Items[0]["price_id"] != ids.Format(ids.ListingPrice, l.PriceID) {
		t.Fatalf("choices: %+v", ls)
	}
	body := map[string]any{"short_code": ls.Items[0]["short_code"], "price_id": ls.Items[0]["price_id"]}
	request(other, "POST", pending+"/offers", body, 409)
	offer := request(seller, "POST", pending+"/offers", body, 200).M(t)
	if again := request(seller, "POST", pending+"/offers", body, 200).M(t); again["id"] != offer["id"] || again["active"] != true {
		t.Fatal(again)
	}
	if k.Count(`SELECT count(*) FROM messages WHERE user_id=$1 AND kind=$2 AND target=$3`, buyer.ID, int16(notify.KindDemandOffer), "/hall/"+code+"?demand="+id) != 1 {
		t.Fatal("inbox dedupe")
	}
	for _, tc := range []struct {
		client *testkit.Client
		path   string
		found  bool
	}{
		{buyer, mine, true}, {buyer, buy + "?model=" + code, true}, {seller, sell + "?mine=1", true}, {other, sell, false}, {other, sell + "?mine=1", false},
	} {
		got := string(request(tc.client, "GET", tc.path, nil, 200).Body)
		if strings.Contains(got, offer["id"].(string)) != tc.found || strings.Contains(got, "seller_id") || strings.Contains(got, "buyer_id") {
			t.Fatal(got)
		}
	}
	stats(0, 1, 0)
	outcomes(1, 0)
	if rows := request(seller, "GET", sell+"?ready=1", nil, 200).M(t); rows["total"] != float64(0) {
		t.Fatalf("already quoted: %+v", rows)
	}
	k.Clock.Advance(time.Second)
	now := k.Clock.Now()
	in, out := int64(20000), int64(5000)
	meter := billing.Meter{RequestID: ids.NewRequestID(), UserID: buyer.ID, ListingID: l.ListingID, CallType: enum.CallChat,
		StartedAt: now, EndedAt: now.Add(time.Second), StatusCode: 200, UsageSeen: true, ContentForwarded: true,
		Usage: engine.Usage{InputTokens: in, OutputTokens: out}, MeterIn: &in, MeterOut: &out, CountMethod: enum.CountTokenizer}
	k.Clock.Advance(2 * time.Second)
	svc := billing.New(k.D)
	for range 2 {
		if err := svc.SubmitMeters(k.Ctx(), []billing.Meter{meter}); err != nil {
			t.Fatal(err)
		}
	}
	stats(0, 1, 1)
	outcomes(1, 1)
	original := meter.RequestID
	checkReceipt := func() {
		t.Helper()
		r := request(buyer, "GET", mine+"/charges?page_size=5", nil, 200)
		var list struct {
			Total int
			Items []struct {
				Request string `json:"request_id"`
				Cost    int    `json:"cost_micros"`
			}
		}
		r.Decode(t, &list)
		if list.Total != 1 || len(list.Items) != 1 || list.Items[0].Request != original || list.Items[0].Cost != 72000 || strings.Contains(string(r.Body), "seller_id") {
			t.Fatalf("unexpected receipt: %s", r.Body)
		}
	}
	checkReceipt()
	if k.Count(`SELECT count(*) FROM settlement_entries WHERE seller_id=$1 AND buyer_id=$2 AND gross_amount=72000 AND platform_fee=5760`, seller.ID, buyer.ID) != 1 {
		t.Fatal("wrong deal")
	}
	for range 2 {
		closed := request(buyer, "POST", mine+"/close", nil, 200)
		if !strings.Contains(string(closed.Body), `"active":false`) || closed.M(t)["state"] != "closed" {
			t.Fatal(string(closed.Body))
		}
	}
	k.Clock.Advance(time.Minute)
	meter.RequestID = ids.NewRequestID()
	meter.StartedAt, meter.EndedAt = k.Clock.Now(), k.Clock.Now().Add(time.Second)
	k.Clock.Advance(2 * time.Second)
	if err := svc.SubmitMeters(k.Ctx(), []billing.Meter{meter}); err != nil {
		t.Fatal(err)
	}
	checkReceipt()
	outcomes(1, 1)
	request(seller, "GET", pending+"/listings", nil, 404)
	request(seller, "POST", pending+"/offers", body, 404)
	stats(0, 1, 1)
}
