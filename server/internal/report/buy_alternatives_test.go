package report

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

func TestBuyAlternatives(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(userCtx context.Context, short string) unavailableListings {
		t.Helper()
		path := "/api/console/buy/usage/alternatives"
		if short != "" {
			path += "?listing=" + short
		}
		r := call(t, f.h.buyAlternatives, userCtx, path)
		var out unavailableListings
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil || out.Items == nil {
			t.Fatalf("alternatives: %d %s", r.Code, r.Raw)
		}
		for _, field := range []string{"user_id", "seller_id", "api_key_id", "request_id", "asset_id", "buyer_cost"} {
			if strings.Contains(r.Raw, field) {
				t.Fatal("private field:", field)
			}
		}
		return out
	}
	if call(t, f.h.buyAlternatives, context.Background(), "/x").Code != 401 || call(t, f.h.buyAlternatives, ctx, "/x?listing=xyz").Code != 400 {
		t.Fatal("access or invalid short code")
	}
	const model = "gpt-4o"
	add := func(seller int64, short string, from time.Time) int64 {
		a := testfx.Asset(t, p, seller, short, short+".example", false)
		id, _ := testfx.Listing(t, p, a, testfx.ListingOpt{Model: model, PriceIn: 200, PriceOut: 800, PriceFrom: from, Short: short})
		exec(`UPDATE listings SET engine_state=$2 WHERE id=$1`, id, enum.EngineActive)
		return id
	}
	original := add(f.seller, "start1", f.yday)
	peer := add(f.selfOp, "other1", f.now)
	exec(`UPDATE listings SET engine_state=$2 WHERE id=$1`, f.lA, enum.EngineActive)
	offline := add(f.selfOp, "other3", f.yday)
	exec(`UPDATE listings SET engine_state=$2 WHERE id=$1`, offline, enum.EngineSyncFailed)
	blocked := add(f.selfOp, "other4", f.yday)
	exec(`INSERT INTO gateway_blocklist(id,scope,scope_id,reason) VALUES (1,$1,$2,'test')`, enum.BlockListing, blocked)
	add(f.selfOp, "later1", f.now.Add(time.Minute))
	add(f.buyer, "owned1", f.yday)
	supplied := add(f.buyer, "owned2", f.yday)
	exec(`UPDATE listings SET seller_id=$2 WHERE id=$1`, supplied, f.selfOp)
	unverified := add(f.selfOp, "other2", f.yday)
	exec(`UPDATE listings SET verify_status=$2 WHERE id=$1`, unverified, enum.VerifyRechecking)
	exec(`UPDATE listings SET status=$2,pause_reason='seller' WHERE id=$1`, original, enum.ListingPaused)
	use := func(id, user, key, cost int64, when time.Time) {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: user, KeyID: key, SellerID: f.seller, ListingID: id,
			Model: model, In: 100, Out: 25, BuyerCost: cost, Income: cost, At: when})
	}
	first := f.today.AddDate(0, 0, -6)
	use(original, f.buyer, f.key, 123, first)
	use(original, f.buyer, f.key, 666, first.Add(-time.Microsecond))
	use(original, f.buyer, f.key, 666, f.now.Add(time.Second))
	use(original, f.buyer, f.key, 0, f.yday)
	use(original, f.selfOp, 0, 222, f.now)
	use(f.lA, f.buyer, f.key, 777, f.yday)
	if out := read(ctx, ""); len(out.Items) != 0 {
		t.Fatalf("one positive call %+v", out)
	}
	use(original, f.buyer, f.key2, 234, f.now)
	out := read(ctx, "")
	if len(out.Items) != 1 || len(out.Eligible) != 0 {
		t.Fatal(out)
	}
	item := out.Items[0]
	if item.Model != model || item.Short != "start1" || item.Reason != "paused" || item.Calls != 2 || item.Seller != market.SellerFoldKey(f.d.Hasher, f.seller) || !item.LastUsed.Equal(f.now) {
		t.Fatal(item)
	}
	if other := read(testfx.UserCtx(context.Background(), f.selfOp), "start1"); len(other.Items)+len(other.Eligible) != 0 {
		t.Fatal(other)
	}
	if candidates := read(ctx, "start1").Eligible; len(candidates) != 2 || !slices.Contains(candidates, "other1") {
		t.Fatalf("eligible: %v", candidates)
	}
	exec(`UPDATE seller_profiles SET status=$2 WHERE user_id=$1`, f.selfOp, enum.SellerFrozen)
	if candidates := read(ctx, "start1").Eligible; len(candidates) != 1 || slices.Contains(candidates, "other1") {
		t.Fatalf("frozen: %v", candidates)
	}
	exec(`UPDATE seller_profiles SET status=$2 WHERE user_id=$1`, f.selfOp, enum.SellerApproved)
	exec(`UPDATE listing_prices SET canceled_at=$2 WHERE listing_id=$1`, peer, f.now)
	if candidates := read(ctx, "start1").Eligible; len(candidates) != 1 || slices.Contains(candidates, "other1") {
		t.Fatalf("canceled: %v", candidates)
	}
	res := call(t, f.h.buyUsageCompare, ctx, "/x?listing=start1&model=gpt-4o")
	var history compareUsage
	if res.Code != 200 || json.Unmarshal([]byte(res.Raw), &history) != nil || history.Cost != "357" || history.Calls != 2 || history.Listing != "start1" {
		t.Fatal(res.Raw)
	}
	for _, q := range []string{"listing=start1", "listing=start1&model=gpt-4o&days=30", "model=gpt-4o&listing="} {
		if r := call(t, f.h.buyUsageCompare, ctx, "/x?"+q); r.Code != 400 {
			t.Fatalf("invalid: %s %s", q, r.Raw)
		}
	}
	check := func(reason string) {
		t.Helper()
		out := read(ctx, "start1")
		if reason == "" {
			if len(out.Items)+len(out.Eligible) != 0 {
				t.Fatal(out)
			}
		} else if len(out.Items) != 1 || out.Items[0].Reason != reason {
			t.Fatal(reason, out)
		}
	}
	exec(`UPDATE listings SET status=$2 WHERE id=$1`, original, enum.ListingDelisted)
	check("delisted")
	exec(`UPDATE listings SET status=$2,verify_status=$3 WHERE id=$1`, original, enum.ListingListed, enum.VerifyRechecking)
	check("unverified")
	exec(`UPDATE listings SET verify_status=$2 WHERE id=$1`, original, enum.VerifyVerified)
	check("")
	exec(`UPDATE listings SET engine_state=$2 WHERE id=$1`, original, enum.EngineBlocked)
	check("offline")
	exec(`UPDATE listings SET engine_state=$2 WHERE id=$1`, original, enum.EngineActive)
	exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, original, f.now)
	check("unpriced")
	exec(`UPDATE models_catalog SET status=$2 WHERE model_code=$1`, model, enum.CatalogDisabled)
	check("")
}
