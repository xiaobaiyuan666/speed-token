package market

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestDemandRequote(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	d, clk := testfx.Deps(t, now)
	h := &handlers{d: d}
	p := d.DB
	seller := testfx.Seller(t, p, enum.KYCEnterprise, false)
	other := testfx.Seller(t, p, enum.KYCEnterprise, false)
	buyer := testfx.User(t, p)
	ctx := testfx.UserCtx(context.Background(), seller)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const model = "fir-requote"
	testfx.Model(t, p, model, "local", enum.OriginOverseas, 2000000, 8000000)
	asset := testfx.Asset(t, p, seller, "east", "east.example", false)
	listing, short := testfx.Listing(t, p, asset, testfx.ListingOpt{Model: model, PriceIn: 1800000, PriceOut: 7200000})
	exec("UPDATE listings SET engine_state=$1 WHERE id=$2", enum.EngineActive, listing)
	var price int64
	if err := p.QueryRow(ctx, "SELECT current_price_id FROM listings WHERE id=$1", listing).Scan(&price); err != nil {
		t.Fatal(err)
	}
	r := demandPost(h.publishDemand, buyer, "", demandTerms{model, 1800000, 7200000})
	if r.Code != 200 {
		t.Fatal(r.Raw)
	}
	id := r.Body["id"].(string)
	toggle := func(on bool) {
		t.Helper()
		if r := demandPost(h.setDemandAlerts, seller, "", map[string]bool{"enabled": on}); r.Code != 200 {
			t.Fatal(r.Raw)
		}
	}
	answer := func() resp {
		body := map[string]string{"short_code": short, "price_id": ids.Format(ids.ListingPrice, price)}
		return demandPost(h.answerDemand, seller, id, body)
	}
	send := func() {
		t.Helper()
		if r := answer(); r.Code != 200 || r.Body["active"] != true {
			t.Fatal(r.Raw)
		}
	}
	reprice := func() {
		t.Helper()
		exec("UPDATE listing_prices SET effective_to=$2 WHERE id=$1", price, clk.Now())
		price = ids.New()
		// 同样的单价换了版本，旧指针暂时不变，仍然要重新报价。
		exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from)
              VALUES ($1,$2,1800000,7200000,500000,1500000,$3)`, price, listing, clk.Now())
	}
	run := func(want int) {
		t.Helper()
		jobs := make(chan error, 3)
		for range cap(jobs) {
			go func() { jobs <- New(d).DemandAlertsJob(ctx) }()
		}
		for range cap(jobs) {
			if err := <-jobs; err != nil {
				t.Fatal(err)
			}
		}
		var count int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM messages WHERE kind=$1 AND user_id=$2 AND target='/sell?demands=ready'`,
			int16(notify.KindDemandReady), seller).Scan(&count); err != nil || count != want {
			t.Fatalf("got %d reminders, want %d: %v", count, want, err)
		}
	}
	check := func(ready, stale int) {
		t.Helper()
		summary := call(t, h.sellerOpportunities, ctx, "/", nil, nil)
		if summary.Code != 200 || summary.Body["ready_demands"] != float64(ready) || summary.Body["stale_demands"] != float64(stale) {
			t.Fatal(summary.Raw)
		}
		for path, want := range map[string]int{
			"/?stale=1&model=FIR&page_size=1": stale,
			"/?stale=1&mine=1&ready=1":        min(ready, stale),
			"/?stale=1&model=none":            0,
		} {
			list := call(t, h.sellerDemands, ctx, path, nil, nil)
			if list.Code != 200 || list.Body["total"] != float64(want) || (want == 1) != strings.Contains(list.Raw, id) ||
				strings.Contains(list.Raw, "buyer_id") || strings.Contains(list.Raw, "charged") {
				t.Fatalf("want %d at %s: %s", want, path, list.Raw)
			}
		}
		peer := call(t, h.sellerDemands, testfx.UserCtx(ctx, other), "/?stale=1", nil, nil)
		if peer.Code != 200 || peer.Body["total"] != float64(0) {
			t.Fatal(peer.Raw)
		}
	}

	toggle(true)
	check(1, 0)
	run(1)
	// 模拟另一个提醒任务对需求外键持有共享锁，不能阻塞本次回应。
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT id FROM market_demands WHERE buyer_id=$1 FOR KEY SHARE", buyer); err != nil {
		t.Fatal(err)
	}
	result := make(chan resp, 1)
	go func() { result <- answer() }()
	select {
	case r := <-result:
		if r.Code != 200 || r.Body["active"] != true {
			t.Fatal(r.Raw)
		}
	case <-time.After(3 * time.Second):
		_ = tx.Rollback(ctx)
		<-result
		t.Fatal("demand FK check blocked the seller")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	send()
	check(0, 0)
	// 原报价暂停且暂无替代，只列入失效，不产生提醒。恢复原版后无需重新报价。
	exec("UPDATE listings SET status=$1,pause_reason='seller',paused_by=1 WHERE id=$2", enum.ListingPaused, listing)
	clk.Advance(time.Hour)
	check(0, 1)
	run(1)
	exec("UPDATE listings SET status=$1,pause_reason=NULL,paused_by=NULL WHERE id=$2", enum.ListingListed, listing)
	check(0, 0)
	run(1)

	reprice()
	check(1, 1)
	toggle(false)
	run(1)
	toggle(true)
	run(2)
	var renewed int
	if err := p.QueryRow(ctx, `SELECT count(*) FROM messages WHERE user_id=$1 AND kind=$2
      AND body LIKE '%其中 1 条的原报价已失效%'`, seller, int16(notify.KindDemandReady)).Scan(&renewed); err != nil || renewed != 1 {
		t.Fatalf("renewed alerts %d: %v", renewed, err)
	}
	clk.Advance(time.Hour)
	toggle(false)
	toggle(true)
	run(2)
	send()
	check(0, 0)

	// 本人回应已有对应扣费，保持手动重报入口，不再发送自动提醒。
	clk.Advance(time.Minute)
	usage := testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, ListingID: listing, SellerID: seller, Model: model, BuyerCost: 21, Income: 21, At: clk.Now()})
	exec("UPDATE usage_records SET price_id=$2 WHERE id=$1", usage, price)
	clk.Advance(time.Hour)
	reprice()
	check(1, 1)
	run(2)
	send()
	clk.Advance(time.Hour)
	reprice()
	run(2) // 历史成交不因换价重报消失。
	if r := demandPost(h.closeDemand, buyer, id, nil); r.Code != 200 {
		t.Fatal(r.Raw)
	}
	check(0, 0)
	run(2)
}
