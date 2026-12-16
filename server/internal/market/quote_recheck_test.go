package market

import (
	"context"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
)

func TestQuoteRecheck(t *testing.T) {
	w := build(t)
	c := w.h.cache
	if !c.ok() {
		t.Skip("requires redis")
	}
	ctx := context.Background()
	const model = "gpt-4o"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := w.d.DB.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	list := func() map[string]any {
		t.Helper()
		r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": model}, nil)
		if r.Code != 200 {
			t.Fatal(r.Raw)
		}
		for _, item := range r.Body["items"].([]any) {
			q := item.(map[string]any)
			if q["short_code"] == w.shA {
				return q
			}
		}
		return nil
	}
	recheck := func() {
		t.Helper()
		r := call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": w.shA}, nil)
		if r.Code != 200 {
			t.Fatal(r.Raw)
		}
	}
	key := c.quotesKey(model)
	// 每个整分都会正常淘汰报价。固定在整分开始，确保推进一秒仍在同一缓存期。
	start := w.now.Truncate(time.Minute).Add(time.Minute)
	w.d.Clock.(*clock.Fake).Set(start)
	if q := list(); q == nil || q["price_id"] == nil || q["price_id"] == "" {
		t.Fatal("missing listing or price version")
	}
	before, ok := c.get(ctx, key)
	if !ok {
		t.Fatal("missing quotes cache")
	}
	recheck()
	if _, ok = c.get(ctx, key); !ok {
		t.Fatal("unchanged price should keep cache")
	}
	next := start.Add(time.Second)
	w.d.Clock.(*clock.Fake).Set(next)
	exec("UPDATE listing_prices SET price_in=17000000 WHERE listing_id=$1", w.lA)
	if num(list()["price_in_micros_per_m"]) == 17000000 {
		t.Fatal("expected cached quote before recheck")
	}
	recheck()
	if q := list(); num(q["price_in_micros_per_m"]) != 17000000 {
		t.Fatal(q)
	}
	if err := expireOldQuotes.Run(ctx, c.R, []string{key}, before).Err(); err != nil {
		t.Fatal(err)
	}
	if _, ok = c.get(ctx, key); !ok {
		t.Fatal("concurrent fresh cache removed")
	}
	exec("UPDATE listing_prices SET price_cache_write=21000000 WHERE listing_id=$1", w.lA)
	recheck()
	if q := list(); num(q["price_cache_write_micros_per_m"]) != 21000000 {
		t.Fatal(q)
	}
	exec("UPDATE listings SET status=$1,pause_reason=$3,paused_by=$4 WHERE id=$2", enum.ListingPaused, w.lA, enum.PauseSeller, enum.PausedBySeller)
	recheck()
	if list() != nil {
		t.Fatal("paused listing kept")
	}
	exec("UPDATE listings SET status=$1,pause_reason=NULL,paused_by=NULL WHERE id=$2", enum.ListingListed, w.lA)
	recheck()
	if list() == nil {
		t.Fatal("resumed listing missing")
	}
}

func TestQuoteRecheckOverhead(t *testing.T) {
	zero := int64(0)
	q := Quote{QuoteOverhead: QuoteOverhead{OverheadBearer: enum.OverheadBearer(enum.OverheadBuyer), PerRequestOverheadMaxMicros: 20}}
	price := &PriceVersion{}
	extra := q.QuoteOverhead
	price.priceID = "prc_other"
	if q.matchesPrice(price, extra) {
		t.Fatal("same prices with a different version")
	}
	price.priceID = q.PriceID
	if !q.matchesPrice(price, extra) {
		t.Fatal("same terms")
	}
	extra.PerRequestOverheadMaxMicros++
	if q.matchesPrice(price, extra) {
		t.Fatal("overhead limit changed")
	}
	price.PriceCacheReadMicrosPerM = &zero
	if q.matchesPrice(price, q.QuoteOverhead) {
		t.Fatal("missing cache rate is not free")
	}
}

func TestQuoteGuardedExamples(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	bctx := testfx.UserCtx(ctx, w.buyer)
	const base = "/api/console/hall/quick-buy?model=gpt-4o"
	path := base + "&listing=" + w.shA
	var pid int64
	if err := w.d.DB.QueryRow(ctx, `SELECT current_price_id FROM listings WHERE id=$1`, w.lA).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	version := ids.Format(ids.ListingPrice, pid)
	guard := "&expected_price_id=" + version
	for uri, status := range map[string]int{base + guard: 400, path + "&fallback=smart" + guard: 400, path + "&expected_price_id=bad": 409, path + guard: 200} {
		r := call(t, w.h.quickBuy, bctx, uri, nil, nil)
		if r.Code != status {
			t.Fatalf("%s: %d %s", uri, r.Code, r.Raw)
		}
		if status != 200 {
			continue
		}
		examples := r.Body["examples"].(map[string]any)
		if len(examples) != 7 {
			t.Fatal("unexpected example count", len(examples))
		}
		for name, raw := range examples {
			checkGuardedExample(t, name, raw.(string), version)
		}
	}
	for _, kind := range []int16{enum.ModelEmbedding, enum.ModelRerank} {
		ex := embedExamples("https://api.example.test", "m@abcdef", kind, exampleHeader(false, version))
		if len(ex) != 3 {
			t.Fatal(kind)
		}
		for name, raw := range ex {
			checkGuardedExample(t, name, raw, version)
		}
	}
}

func checkGuardedExample(t *testing.T, name, raw, version string) {
	t.Helper()
	if strings.Count(raw, "X-ST-Expected-Price") != 1 || strings.Count(raw, version) != 1 || strings.Contains(raw, "X-ST-Fallback") || strings.Contains(raw, "%!") {
		t.Fatalf("wrong price header for %s: %s", name, raw)
	}
}
