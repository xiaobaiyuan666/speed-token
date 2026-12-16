package market

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
)

func TestDemandAlerts(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	d, clk := testfx.Deps(t, now)
	h := &handlers{d: d}
	p := d.DB
	seller := testfx.Seller(t, p, enum.KYCEnterprise, false)
	ctx := testfx.UserCtx(context.Background(), seller)
	const model = "fir-chat"
	testfx.Model(t, p, model, "local", enum.OriginOverseas, 2000000, 8000000)
	create := func(uid, maxOut int64) string {
		t.Helper()
		r := demandPost(h.publishDemand, uid, "", demandTerms{model, 1800000, maxOut})
		if r.Code != 200 {
			t.Fatal(r.Raw)
		}
		return r.Body["id"].(string)
	}
	create(seller, 7200000)
	create(testfx.User(t, p), 7199999)
	create(testfx.User(t, p), 7200000)
	create(testfx.User(t, p), 7200000)
	closedBy := testfx.User(t, p)
	if got := demandPost(h.closeDemand, closedBy, create(closedBy, 7200000), nil); got.Code != 200 {
		t.Fatal(got.Raw)
	}
	expect := func(n int, enabled bool) {
		t.Helper()
		r := call(t, h.sellerDemands, ctx, "/?model=FIR&ready=1&page_size=1", nil, nil)
		if r.Code != 200 || r.Body["total"] != float64(n) || r.Body["alerts_enabled"] != enabled || strings.Contains(r.Raw, "buyer_id") || n > 0 && !strings.Contains(r.Raw, `"ready":true`) {
			t.Fatalf("want %d, enabled=%v: %s", n, enabled, r.Raw)
		}
		o := call(t, h.sellerOpportunities, ctx, "/", nil, nil)
		if o.Code != 200 || o.Body["ready_demands"] != float64(n) {
			t.Fatalf("overview: %s", o.Raw)
		}
	}
	run := func(messages, seen int) {
		t.Helper()
		errs := make(chan error, 3)
		for range cap(errs) {
			go func() { errs <- New(d).DemandAlertsJob(ctx) }()
		}
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		var m, s int
		err := p.QueryRow(ctx, `SELECT (SELECT count(*) FROM messages WHERE user_id=$1 AND kind=$2 AND target='/sell?demands=ready'),
            (SELECT count(*) FROM market_demand_notified WHERE seller_id=$1)`, seller, int16(notify.KindDemandReady)).Scan(&m, &s)
		if err != nil || m != messages || s != seen {
			t.Fatalf("messages=%d, seen=%d: %v", m, s, err)
		}
	}
	toggle := func(on bool, code int) {
		t.Helper()
		if got := demandPost(h.setDemandAlerts, seller, "", map[string]bool{"enabled": on}); got.Code != code {
			t.Fatal(got.Raw)
		}
	}
	expect(0, false)
	toggle(true, 200)
	run(0, 0)
	toggle(false, 200)
	for _, name := range []string{"east", "west"} {
		a := testfx.Asset(t, p, seller, name, name+".example", false)
		testfx.Listing(t, p, a, testfx.ListingOpt{Model: model, PriceIn: 1800000, PriceOut: 7200000})
	}
	expect(0, false)
	if _, err := p.Exec(ctx, `UPDATE listings SET engine_state=$1 WHERE seller_id=$2`, enum.EngineActive, seller); err != nil {
		t.Fatal(err)
	}
	expect(2, false)
	run(0, 0)
	toggle(true, 200)
	expect(2, true)
	run(1, 2)
	create(testfx.User(t, p), 7200000)
	clk.Advance(time.Hour - time.Second)
	toggle(false, 200)
	toggle(true, 200)
	run(1, 2)
	clk.Advance(time.Second)
	status := func(state int16) {
		if _, err := p.Exec(ctx, `UPDATE seller_profiles SET status=$1 WHERE user_id=$2`, state, seller); err != nil {
			t.Fatal(err)
		}
	}
	status(enum.SellerFrozen)
	expect(0, true)
	run(1, 2)
	toggle(false, 200)
	toggle(true, 403)
	status(enum.SellerApproved)
	toggle(true, 200)
	run(2, 3)
	clk.Advance(time.Hour)
	run(2, 3)
	clk.Set(now.Add(demandLifetime))
	expect(0, true)
	run(2, 0)
}
