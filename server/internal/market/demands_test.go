package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func demandPost(h httpx.HandlerFunc, uid int64, key string, body any) resp {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/", strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", key)
	if uid != 0 {
		req = req.WithContext(testfx.UserCtx(req.Context(), uid))
	}
	w := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(w, req)
	out := resp{Code: w.Code, Raw: w.Body.String()}
	_ = json.Unmarshal(w.Body.Bytes(), &out.Body)
	return out
}

func TestDemandPublication(t *testing.T) {
	d, clk := testfx.Deps(t, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	h := &handlers{d: d}
	buyer := testfx.User(t, d.DB)
	ctx := testfx.UserCtx(context.Background(), buyer)
	for i := 0; i <= maxOpenDemands; i++ {
		testfx.Model(t, d.DB, fmt.Sprintf("m%d", i), "local", enum.OriginOverseas, 1000000, 3000000)
	}
	chat := demandTerms{"m0", 1, 1}
	if got := demandPost(h.publishDemand, 0, "", chat); got.Code != 401 {
		t.Fatal(got.Raw)
	}
	for _, bad := range []demandTerms{{"unknown", 1, 1}, {"m0", -1, 1}, {"m0", 1, 0}, {"m0", 1, maxDemandPrice + 1}, {"m0", maxDemandPrice + 1, 1}} {
		if got := demandPost(h.publishDemand, buyer, "", bad); got.Code != 400 {
			t.Fatal(got.Raw)
		}
	}
	if _, err := d.DB.Exec(ctx, `UPDATE models_catalog SET kind=2 WHERE model_code='m1'`); err != nil {
		t.Fatal(err)
	}
	if got := demandPost(h.publishDemand, buyer, "", demandTerms{"m1", 100, 100}); got.Code != 400 {
		t.Fatal(got.Raw)
	}
	if got := demandPost(h.publishDemand, buyer, "", demandTerms{"m1", 100, 0}); got.Code != 200 || got.Body["kind"] != "embedding" {
		t.Fatal(got.Raw)
	}
	results := make(chan resp, 6)
	for range cap(results) {
		go func() { results <- demandPost(h.publishDemand, buyer, "", chat) }()
	}
	var id string
	for range cap(results) {
		r := <-results
		switch r.Code {
		case 200:
			if id != "" {
				t.Fatal("duplicate open demand")
			}
			id = r.Body["id"].(string)
		case 409:
		default:
			t.Fatalf("publish: %d %s", r.Code, r.Raw)
		}
	}
	if id == "" {
		t.Fatal("publication failed")
	}
	for i := 2; i <= maxOpenDemands; i++ {
		want := 200
		if i == maxOpenDemands {
			want = 409
		}
		if r := demandPost(h.publishDemand, buyer, "", demandTerms{fmt.Sprintf("m%d", i), maxDemandPrice, 5}); r.Code != want {
			t.Fatal(i, r.Raw)
		}
	}
	clk.Advance(demandLifetime)
	r := call(t, h.buyerDemand, ctx, "/", map[string]string{"id": id}, nil)
	if r.Code != 200 || r.Body["state"] != "expired" {
		t.Fatal(r.Raw)
	}
	if got := demandPost(h.closeDemand, buyer, id, nil); got.Body["state"] != "expired" {
		t.Fatal(got.Raw)
	}
	if got := demandPost(h.publishDemand, buyer, "", chat); got.Code != 200 || got.Body["id"] == id {
		t.Fatal(got.Raw)
	}
}

func TestDemandEligibility(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	d, clk := testfx.Deps(t, now)
	h := &handlers{d: d}
	p := d.DB
	buyer := testfx.Seller(t, p, enum.KYCEnterprise, false)
	seller := testfx.Seller(t, p, enum.KYCEnterprise, false)
	ctx := testfx.UserCtx(context.Background(), seller)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const model = "vendor.name-v1"
	testfx.Model(t, p, model, "test", enum.OriginOverseas, 2000000, 8000000)
	a := testfx.Asset(t, p, seller, "sell", "seller.example", false)
	l, short := testfx.Listing(t, p, a, testfx.ListingOpt{Model: model, PriceIn: 1800000, PriceOut: 7200000})
	own := testfx.Asset(t, p, buyer, "own", "owner.example", false)
	delegated, _ := testfx.Listing(t, p, own, testfx.ListingOpt{Model: model, PriceIn: 1000000, PriceOut: 1000000})
	exec(`UPDATE listings SET engine_state=2,seller_id=$1 WHERE id=$2`, seller, delegated)
	exec(`UPDATE listings SET engine_state=2 WHERE id=$1`, l)
	create := func(in, out int64) string {
		t.Helper()
		r := demandPost(h.publishDemand, buyer, "", demandTerms{model, in, out})
		if r.Code != 200 {
			t.Fatal(r.Raw)
		}
		return r.Body["id"].(string)
	}
	id := create(1799999, 7200000)
	choices := func(n int) []demandListing {
		t.Helper()
		r := call(t, h.demandListings, ctx, "/", map[string]string{"id": id}, nil)
		var list struct{ Items []demandListing }
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &list) != nil || len(list.Items) != n {
			t.Fatalf("want %d candidates: %s", n, r.Raw)
		}
		return list.Items
	}
	alternatives := func(n int) []demandAlternative {
		t.Helper()
		r := call(t, h.buyerDemand, testfx.UserCtx(ctx, buyer), "/?alternatives=1", map[string]string{"id": id}, nil)
		var order buyerRequest
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &order) != nil || order.Alternatives == nil ||
			order.Alternatives.Items == nil || len(order.Alternatives.Items) != n || order.Alternatives.Truncated ||
			strings.Contains(r.Raw, "price_id") || strings.Contains(r.Raw, "seller_id") || strings.Contains(r.Raw, "pause_reason") {
			t.Fatalf("want %d alternatives: %s", n, r.Raw)
		}
		return order.Alternatives.Items
	}
	choices(0)
	alternatives(0)
	if r := demandPost(h.closeDemand, buyer, id, nil); r.Code != 200 {
		t.Fatal(r.Raw)
	}
	id = create(1800000, 7199999)
	choices(0)
	alternatives(0)
	if r := demandPost(h.closeDemand, buyer, id, nil); r.Code != 200 {
		t.Fatal(r.Raw)
	}
	id = create(1800000, 7200000)
	item := choices(1)[0]
	if item.Short != short || alternatives(1)[0].Short != short {
		t.Fatal("self supplied offer")
	}
	body := map[string]string{"short_code": short, "price_id": item.PriceID}
	if got := demandPost(h.answerDemand, buyer, id, body); got.Code != 404 {
		t.Fatal(got.Raw)
	}
	for _, pair := range [][2]string{{"verify_status=2", "verify_status=1"}, {"engine_state=1", "engine_state=2"}, {"route_tier=2", "route_tier=1"}, {"overhead_bearer=2", "overhead_bearer=1"}} {
		exec("UPDATE listings SET "+pair[0]+" WHERE id=$1", l)
		choices(0)
		alternatives(0)
		if got := demandPost(h.answerDemand, seller, id, body); got.Code != 409 {
			t.Fatalf("%v %s", pair, got.Raw)
		}
		exec("UPDATE listings SET "+pair[1]+" WHERE id=$1", l)
	}
	replies := make(chan resp, 5)
	for range cap(replies) {
		go func() { replies <- demandPost(h.answerDemand, seller, id, body) }()
	}
	var responseID string
	for range cap(replies) {
		r := <-replies
		if r.Code != 200 || responseID != "" && responseID != r.Body["id"] {
			t.Fatal(r.Raw)
		}
		responseID = r.Body["id"].(string)
	}
	verify := func(reason string, count int) {
		t.Helper()
		r := call(t, h.buyerDemand, testfx.UserCtx(ctx, buyer), "/", map[string]string{"id": id}, nil)
		var order buyerRequest
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &order) != nil || len(order.Offers) != 1 ||
			order.Offers[0].Active != (reason == "") || order.Offers[0].InactiveReason != reason || order.Alternatives != nil {
			t.Fatalf("inactive %q: %s", reason, r.Raw)
		}
		var n int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM messages WHERE user_id=$1 AND target=$2`, buyer, "/hall/vendor.name-v1?demand="+id).Scan(&n); err != nil || n != count {
			t.Fatalf("notifications %d %v", n, err)
		}
	}
	checkReady := func(want int) {
		t.Helper()
		r := call(t, h.sellerDemands, ctx, "/?ready=1&mine=1", nil, nil)
		if r.Code != 200 || r.Body["total"] != float64(want) {
			t.Fatalf("want %d to quote again, got %s", want, r.Raw)
		}
	}
	verify("", 1)
	if r := call(t, h.buyerDemand, ctx, "/?alternatives=1", map[string]string{"id": id}, nil); r.Code != 404 {
		t.Fatal(r.Raw)
	}
	alternatives(0)
	exec(`UPDATE listings SET status=$2,pause_reason=$3,paused_by=$4 WHERE id=$1`, l, enum.ListingPaused, enum.PauseSeller, enum.PausedBySeller)
	verify("paused", 1)
	alternatives(0)
	exec(`UPDATE listings SET status=$2,pause_reason=NULL,paused_by=NULL WHERE id=$1`, l, enum.ListingListed)
	checkReady(0)
	exec(`UPDATE seller_profiles SET status=$1 WHERE user_id=$2`, enum.SellerFrozen, seller)
	verify("unavailable", 1)
	choices(0)
	exec(`UPDATE seller_profiles SET status=$1 WHERE user_id=$2`, enum.SellerApproved, seller)
	next := now.Add(time.Hour)
	exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, l, next)
	exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from)
        VALUES ($1,$2,1700000,6800000,500000,1500000,$3)`, ids.New(), l, next)
	verify("", 1)
	alternatives(0)
	checkReady(0)
	clk.Set(next)
	verify("price_changed", 1)
	alt := alternatives(1)[0]
	if alt.Short != short || alt.SellerRef != SellerRef(seller) || !alt.From.Equal(next) || alt.In != 1700000 || alt.Out != 6800000 ||
		alt.Read == nil || *alt.Read != 500000 || alt.Write == nil || *alt.Write != 1500000 {
		t.Fatalf("wrong alternative: %+v", alt)
	}
	checkReady(1)
	if got := demandPost(h.answerDemand, seller, id, body); got.Code != 409 {
		t.Fatal(got.Raw)
	}
	body["price_id"] = choices(1)[0].PriceID
	if got := demandPost(h.answerDemand, seller, id, body); got.Code != 200 || got.Body["id"] == responseID {
		t.Fatal(got.Raw)
	}
	verify("", 2)
	alternatives(0)
	checkReady(0)
	clk.Set(now.Add(demandLifetime))
	verify("ended", 2)
	if r := call(t, h.buyerDemand, testfx.UserCtx(ctx, buyer), "/?alternatives=1", map[string]string{"id": id}, nil); r.Code != 200 || r.Body["alternatives"] != nil {
		t.Fatal(r.Raw)
	}
	if got := demandPost(h.answerDemand, seller, id, body); got.Code != 409 {
		t.Fatal(got.Raw)
	}
}
