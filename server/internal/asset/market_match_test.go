package asset_test

import (
	"encoding/json"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/report"
)

// 同一挂牌依次经过自选、卖家补供、站内信、计费和三端报表。
// 连通检测使用本地模拟上游，调用由网关计量事件代替，不预置成交或结算分录。
func TestMarketMatchingToCash(t *testing.T) {
	k := testkit.New(t, asset.Register, market.Register, report.Register)
	buyer, seller := k.User(), k.Seller(enum.KYCEnterprise)
	ops, finance := k.Staff(enum.RoleOperator), k.Staff(enum.RoleFinance)
	const code = "gpt-4o"
	from := k.Clock.Now().Add(-24 * time.Hour)
	k.Model(code, "OpenAI", 2_000_000, 8_000_000)
	k.PlatformFee(80_000, 30_000, from)
	k.Exec(`INSERT INTO wallets(user_id,cash_refundable) VALUES($1,1000000)`, buyer.ID)
	l := k.Listing(seller.ID, "seller.example.com", code, enum.ListingPaused, 1_800_000, 7_200_000, from)
	const testKey = "local-match"
	probeable(t, k, l.AssetID, devHost(t, fakeUpstream(t, testKey)), testKey)
	request := func(c *testkit.Client, method, path string, body, into any) {
		t.Helper()
		r := c.Do(method, path, body)
		if r.Status != 200 {
			t.Fatalf("%s %d %s", path, r.Status, r.Body)
		}
		if into != nil {
			if err := json.Unmarshal(r.Body, into); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
	}
	request(buyer, "PUT", "/api/console/hall/watchlist", map[string]any{"model_codes": []string{code}}, nil)
	const opportunities = "/api/console/sell/opportunities"
	var offers struct {
		Items []struct {
			ID      string `json:"listing_id"`
			Watched bool   `json:"watched"`
			Action  string `json:"action"`
		} `json:"items"`
	}
	request(seller, "GET", opportunities, nil, &offers)
	if len(offers.Items) != 1 || !offers.Items[0].Watched || offers.Items[0].Action != "resume" || offers.Items[0].ID != ids.Format(ids.Listing, l.ListingID) {
		t.Fatalf("missing opportunity: %+v", offers)
	}
	checkSupply := func(n int) {
		t.Helper()
		var sc struct {
			Items []struct {
				Sellers int `json:"verified_sellers"`
				Watches int `json:"watchers"`
			} `json:"items"`
		}
		request(ops, "GET", "/api/admin/market-supply", nil, &sc)
		if len(sc.Items) != 1 || sc.Items[0].Sellers != n || sc.Items[0].Watches != 1 {
			t.Fatalf("supply: %+v", sc)
		}
		task := market.Aggregator{DB: k.D.DB, Q: k.D.DB, Clock: k.Clock, Settings: k.D.Settings}
		if err := task.WatchAlertsJob(k.Ctx()); err != nil {
			t.Fatal(err)
		}
		if got := k.Count(`SELECT count(*) FROM messages WHERE user_id=$1 AND kind=$2 AND target=$3`, buyer.ID, int16(notify.KindWatchSupply), "/hall/"+code+"?view=market"); got != n {
			t.Fatalf("alerts=%d, want %d", got, n)
		}
	}
	request(seller, "POST", "/api/console/sell/listings/"+offers.Items[0].ID+"/resume", nil, nil)
	checkSupply(0) // 检测排队中不能提前报恢复。
	runProbe(t, k)
	checkSupply(1)
	checkSupply(1)
	request(seller, "GET", opportunities, nil, &offers)
	if len(offers.Items) != 0 {
		t.Fatalf("own restored supply still suggested: %+v", offers)
	}

	// 站内信使用数据库发信时间。模拟请求从这条消息之后开始。
	var sent time.Time
	if err := k.D.DB.QueryRow(k.Ctx(), `SELECT created_at FROM messages WHERE user_id=$1 AND kind=$2`,
		buyer.ID, int16(notify.KindWatchSupply)).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	k.Clock.Set(sent.Add(time.Second))
	now := k.Clock.Now()
	in, out := int64(20_000), int64(5_000)
	meter := billing.Meter{RequestID: ids.NewRequestID(), UserID: buyer.ID, ListingID: l.ListingID, CallType: enum.CallChat,
		StartedAt: now, EndedAt: now.Add(time.Second), StatusCode: 200, UsageSeen: true, ContentForwarded: true,
		Usage: engine.Usage{InputTokens: in, OutputTokens: out}, MeterIn: &in, MeterOut: &out, CountMethod: enum.CountTokenizer}
	k.Clock.Advance(2 * time.Second)
	svc := billing.New(k.D)
	for range 2 { // 同一计量重复入账仍只成交一次。
		if err := svc.SubmitMeters(k.Ctx(), []billing.Meter{meter}); err != nil {
			t.Fatal(err)
		}
	}
	var usage struct {
		Calls int
		Cost  string `json:"cost_micros"`
	}
	request(buyer, "GET", "/api/console/buy/usage/compare?days=7&model="+code, nil, &usage)
	if usage.Calls != 1 || usage.Cost != "72000" {
		t.Fatalf("historical cost: %+v", usage)
	}
	var analytics market.AnalyticsResp
	request(seller, "GET", "/api/console/sell/analytics?days=7", nil, &analytics)
	if analytics.Buyers.Paid != 1 || len(analytics.Listings) != 1 || analytics.Listings[0].IncomeMicros != 66_240 {
		t.Fatalf("seller: %+v", analytics)
	}
	var cash struct {
		Third struct {
			Calls    int
			Buyers   int   `json:"cash_buyers"`
			Recharge int64 `json:"recharge_micros"`
		}
	}
	day := now.In(clock.Shanghai).Format(time.DateOnly)
	request(finance, "GET", "/api/admin/overview/market-cash?from="+day+"&to="+day, nil, &cash)
	if cash.Third.Calls != 1 || cash.Third.Buyers != 1 || cash.Third.Recharge != 72_000 ||
		k.Count(`SELECT count(*) FROM settlement_entries WHERE seller_id=$1 AND buyer_id=$2 AND gross_amount=72000 AND platform_fee=5760`, seller.ID, buyer.ID) != 1 {
		t.Fatalf("cash and fee: %+v", cash)
	}
	checkOutcome := func(observing bool) {
		t.Helper()
		var result struct {
			Items []struct {
				Observing                    bool
				Kind                         string
				Model                        string `json:"model_code"`
				Messages, Recipients, Buyers int
			}
		}
		request(ops, "GET", "/api/admin/market-supply/watch-outcomes", nil, &result)
		for _, row := range result.Items {
			if row.Observing == observing && row.Model == code && row.Kind == "watch_supply" && row.Messages == 1 && row.Recipients == 1 && row.Buyers == 1 {
				return
			}
		}
		t.Fatalf("watch outcome: %+v", result)
	}
	checkOutcome(true)
	k.Clock.Advance(7 * 24 * time.Hour)
	checkOutcome(false)
}
