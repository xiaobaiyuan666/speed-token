package report

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestBuyerQuoteRepeatPlan(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	other := testfx.UserCtx(context.Background(), f.selfOp)
	listing := ids.Format(ids.Listing, f.lA)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	update := func(c context.Context, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest("PUT", "/x", strings.NewReader(body)).WithContext(c)
		req.SetPathValue("id", listing)
		rec := httptest.NewRecorder()
		httpx.Handle(f.h.pinBuyerQuote).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("want %d, got %d %s", want, rec.Code, rec.Body.String())
		}
		var out struct {
			Version string `json:"repeat_version"`
		}
		if want == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return out.Version
	}
	read := func(c context.Context, want int) buyerQuote {
		t.Helper()
		resp := call(t, f.h.buyerQuotes, c, "/x?pinned=1&listing="+listing)
		var list buyerQuotePage
		if resp.Code != 200 || json.Unmarshal([]byte(resp.Raw), &list) != nil || len(list.Items) != want {
			t.Fatalf("list %s", resp.Raw)
		}
		if want == 0 {
			return buyerQuote{}
		}
		return list.Items[0]
	}
	price := func() quoteRepeat {
		t.Helper()
		req := httptest.NewRequest("GET", "/x", nil).WithContext(ctx)
		req.SetPathValue("id", listing)
		rec := httptest.NewRecorder()
		httpx.Handle(f.h.buyerQuoteRepeat).ServeHTTP(rec, req)
		var out quoteRepeat
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatal(rec.Body.String())
		}
		return out
	}
	exec(`UPDATE listings SET engine_state=$1`, enum.EngineActive)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", In: 1000, Out: 50, BuyerCost: 321, At: f.yday})
	for _, invalid := range []string{`{"days":0}`, `{"days":7,"budget_alerts_enabled":true}`, `{"days":90}`, `{"days":7,"budget_micros":"-1"}`, `{"days":7,"budget_micros":"1.0"}`, `{"days":7,"budget_micros":"9223372036854775808"}`, `{"days":7,"budget_micros":10}`, `{"days":7,"reference_price_id":"abc"}`} {
		update(ctx, `{"pinned":true,"repeat_plan":`+invalid+`}`, 400)
	}
	update(ctx, `{"pinned":false,"repeat_plan":{"days":7}}`, 400)
	update(ctx, `{"pinned":true,"clear_plan":true}`, 400)
	offer := price()
	if offer.ReferencePrice == "" || offer.RepeatVersion != "" {
		t.Fatal(offer)
	}
	plan := func(version, price, budget string) string {
		return fmt.Sprintf(`{"pinned":true,"repeat_version":%q,"repeat_plan":{"days":7,"budget_alerts_enabled":true,"budget_micros":%q,"reference_price_id":%q}}`, version, budget, price)
	}
	first := plan("", offer.ReferencePrice, "1")
	update(other, first, 404)
	update(ctx, plan("", "", "1"), 409)
	read(ctx, 0) // 价格变化时不能留下半份置顶。
	version := update(ctx, first, 200)
	saved := read(ctx, 1)
	if version == "" || saved.RepeatVersion != version || price().RepeatVersion != version || saved.Plan == nil || !saved.Plan.BudgetAlerts || saved.Plan.Alerts || saved.Plan.Days != 7 || *saved.Plan.Budget != "1" || saved.Plan.Change != "" {
		t.Fatal(saved)
	}
	read(other, 0)
	exec(`UPDATE buyer_quote_pins SET repeat_saved_at=$1 WHERE user_id=$2 AND listing_id=$3`, f.yday, f.buyer, f.lA)
	exec(`UPDATE listings SET status_changed_at=$1 WHERE id=$2`, f.now, f.lA)
	if read(ctx, 1).Plan.Change != "restored" {
		t.Fatal("relisted with same price version")
	}

	update(ctx, first, 409)
	update(ctx, `{"pinned":false}`, 409)
	if update(ctx, `{"pinned":true}`, 200) != version {
		t.Fatal("idempotent pin changed revision")
	}
	exec(`UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2`, f.now, f.lA)
	exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,cache_supported,effective_from)
 VALUES ($1,$2,14000000,76000000,0,0,false,$3)`, ids.New(), f.lA, f.now)
	update(ctx, plan(version, offer.ReferencePrice, "9999999999999999"), 409)
	if read(ctx, 1).Plan.Change != "repriced" {
		t.Fatal("price change not visible")
	}
	next := update(ctx, plan(version, price().ReferencePrice, "9999999999999999"), 200)
	if next == version || *read(ctx, 1).Plan.Budget != "9999999999999999" {
		t.Fatal("large amount rounded")
	}
	clear := func(v string) string { return fmt.Sprintf(`{"pinned":true,"repeat_version":%q,"clear_plan":true}`, v) }
	update(ctx, clear(version), 409)
	update(other, clear(next), 409)
	exec(`UPDATE listings SET status=$1,pause_reason='seller' WHERE id=$2`, enum.ListingPaused, f.lA)
	if read(ctx, 1).Plan.Change != "unavailable" {
		t.Fatal("not marked unavailable")
	}
	next = update(ctx, fmt.Sprintf(`{"pinned":true,"repeat_version":%q,"repeat_plan":{"days":30}}`, next), 200)
	exec(`UPDATE listings SET status=$1,pause_reason=NULL WHERE id=$2`, enum.ListingListed, f.lA)
	resumed := read(ctx, 1)
	if resumed.Plan.Change != "restored" || resumed.Plan.Budget != nil || resumed.Plan.BudgetAlerts || resumed.Plan.Days != 30 {
		t.Fatal(resumed)
	}
	cleared := update(ctx, clear(next), 200)
	if read(ctx, 1).Plan != nil {
		t.Fatal("clear should retain pin without plan")
	}
	latest := update(ctx, plan(cleared, price().ReferencePrice, "0"), 200)
	unpin := func(v string) string { return fmt.Sprintf(`{"pinned":false,"repeat_version":%q}`, v) }
	update(ctx, unpin(cleared), 409)
	update(ctx, unpin(latest), 200)
	read(ctx, 0)
	update(ctx, clear(latest), 409)
	read(ctx, 0)

	// 同一请求最终由另一条挂牌交付时，不能从中间尝试创建置顶和订阅。
	peer := testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.selfOp, ListingID: f.lB, Model: "qwen-max", In: 1000, Out: 50, BuyerCost: 321, At: f.now})
	exec(`UPDATE usage_records SET base_request_id='req-repeat-final' WHERE user_id=$1 AND (listing_id=$2 OR id=$3)`, f.buyer, f.lA, peer)
	update(ctx, `{"pinned":true}`, 404)
	read(ctx, 0)
}
