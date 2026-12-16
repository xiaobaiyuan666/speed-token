package report

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/overhead"
)

func TestBuyUsageCompare(t *testing.T) {
	f := setup(t)
	f.seed(t)
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	get := func(ctx context.Context, query string) compareUsage {
		t.Helper()
		res := call(t, f.h.buyUsageCompare, ctx, "/x?"+query)
		var out compareUsage
		if res.Code != 200 || json.Unmarshal([]byte(res.Raw), &out) != nil || strings.Contains(res.Raw, "listing_id") || strings.Contains(res.Raw, "request_id") {
			t.Fatalf("unexpected result %s", res.Raw)
		}
		return out
	}
	r := get(ctx, "")
	if r.Model != "gpt-4o" || r.Kind != "chat" || len(r.Models) != 2 || r.Calls != 3 || r.Estimated != 1 || r.Incomplete != 0 || r.Cost != "47000" || len(r.Groups) != 2 {
		t.Fatalf("only charged, non-estimated usage, default highest spend %+v", r)
	}
	for _, g := range r.Groups {
		if (g.Input == 100 && (g.Output != 10 || g.Calls != 2)) || (g.Input == 1000 && (g.Output != 200 || g.Calls != 1)) || (g.Input != 100 && g.Input != 1000) {
			t.Fatalf("bad group %+v", g)
		}
	}
	r = get(ctx, "model=qwen-max")
	if r.Calls != 1 || r.Cost != "1200" || len(r.Groups) != 1 {
		t.Fatalf("second key, platform count %+v", r)
	}
	r = get(testfx.UserCtx(context.Background(), f.seller), "model=gpt-4o")
	if len(r.Models) > 0 || r.Calls > 0 || len(r.Groups) > 0 || r.Cost != "0" {
		t.Fatalf("other buyer usage %+v", r)
	}
	if r := call(t, f.h.buyUsageCompare, context.Background(), "/x"); r.Code != 401 {
		t.Fatal(r.Raw)
	}
	if r := call(t, f.h.buyUsageCompare, ctx, "/x?days=8"); r.Code != 400 {
		t.Fatal(r.Raw)
	}
	for i, at := range []time.Time{f.today.AddDate(0, 0, -6), f.today.AddDate(0, 0, -6).Add(-time.Second), f.now.Add(time.Hour)} {
		id := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", In: 100, CacheRead: 25, CacheWrite: 5, BuyerCost: 20, Income: 20, At: at})
		_, err := f.d.DB.Exec(ctx, `UPDATE usage_records SET overhead_tokens=10,overhead_bearer=2,
			price_id=CASE WHEN $2=0 THEN (SELECT id FROM listing_prices WHERE listing_id=$3 LIMIT 1) END WHERE id=$1`, id, i, f.lA)
		if err != nil {
			t.Fatal(err)
		}
	}
	r = get(ctx, "days=7")
	if r.Calls != 4 || r.Cost != "47020" || r.Incomplete != 0 || len(r.Groups) != 3 {
		t.Fatalf("Beijing start inclusive, future excluded %+v", r)
	}
	found := false
	for _, g := range r.Groups {
		if g.Input == 120 {
			found = true
		}
	}
	if !found {
		t.Fatalf("original overhead should be removed %+v", r)
	}
	r = get(ctx, "days=30")
	if r.Incomplete != 1 || r.Calls != 4 || r.Cost != "47020" {
		t.Fatalf("missing price %+v", r)
	}
}

func TestBuyUsageCompareTokens(t *testing.T) {
	b := overhead.Buckets{Input: 10, CacheRead: 7, CacheWrite: 3}
	p := &overhead.Prices{Input: 2, CacheRead: 1, CacheWrite: 4}
	w, ok := compareTokens(enum.ModelChat, enum.CallResponses, enum.OverheadBuyer, b, 20, 5, p)
	if !ok || w != (compareWorkload{Input: 15, Output: 20, Read: 7}) {
		t.Fatalf("highest price first %+v", w)
	}
	w, ok = compareTokens(enum.ModelChat, enum.CallMessages, enum.OverheadSeller, b, 20, 5, p)
	if !ok || w != (compareWorkload{Input: 20, Output: 20, Read: 7, Write: 3}) {
		t.Fatalf("seller already deducted %+v", w)
	}
	for _, v := range []struct{ kind, call int16 }{{enum.ModelEmbedding, enum.CallEmbeddings}, {enum.ModelRerank, enum.CallRerank}} {
		g, ok := compareTokens(v.kind, v.call, enum.OverheadBuyer, overhead.Buckets{Input: 100}, 0, 5, nil)
		if !ok || g.Input != 95 {
			t.Fatalf("single input %+v", g)
		}
		if _, ok := compareTokens(v.kind, v.call, enum.OverheadSeller, b, 0, 0, nil); ok {
			t.Fatal("batch caches")
		}
		if _, ok := compareTokens(v.kind, enum.CallChat, enum.OverheadSeller, b, 0, 0, nil); ok {
			t.Fatal("model kind changed")
		}
	}
	for _, bearer := range []int16{0, enum.OverheadBuyer, 99} {
		if _, ok := compareTokens(enum.ModelChat, enum.CallChat, bearer, b, 1, 5, nil); ok {
			t.Fatal("missing rates or bearer")
		}
	}
}
