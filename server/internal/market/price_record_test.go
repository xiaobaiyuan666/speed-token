package market

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/ids"
)

func TestPublicPriceRecord(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	now := w.now.Truncate(time.Minute).Add(10 * time.Second)
	fc := w.d.Clock.(*clock.Fake)
	fc.Set(now)
	p := w.d.DB
	run := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// 上架前改过一次草稿价，此后撤销过多轮调价。只剩一组有效的现价和待生效价。
	next := now.Add(10 * time.Second)
	run(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1`, w.lA, next)
	run(`INSERT INTO listing_prices(id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, effective_to)
		SELECT $2, listing_id, 100, 200, 0, 0, effective_from - interval '1 day', effective_from
		FROM listing_prices WHERE listing_id=$1`, w.lA, ids.New())
	run(`INSERT INTO listing_prices(id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, change_kind)
		VALUES ($1, $2, 17700000, 79000000, 2100000, 11000000, $3, 2)`, ids.New(), w.lA, next)
	run(`INSERT INTO listing_prices(id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, canceled_at, change_kind)
		SELECT $1::bigint + i, $2, 100, 200, 300, 400, $3::timestamptz + (i-1) * interval '1 minute', $3::timestamptz - interval '2 minutes', 2
		FROM generate_series(0, 22) i`, ids.New(), w.lA, now)

	quote := func() map[string]any {
		t.Helper()
		r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
		if r.Code != 200 {
			t.Fatalf("quotes: %s", r.Raw)
		}
		for _, row := range r.Body["items"].([]any) {
			q := row.(map[string]any)
			if q["short_code"] == w.shA {
				return q
			}
		}
		t.Fatal("missing quote")
		return nil
	}
	versions := func() []any {
		t.Helper()
		r := call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": w.shA}, nil)
		if r.Code != 200 {
			t.Fatalf("listing: %s", r.Raw)
		}
		ps := r.Body["prices"].([]any)
		if len(ps) != 2 {
			t.Fatalf("want two published versions, got %v", ps)
		}
		return ps
	}
	if q := quote(); num(q["price_in_micros_per_m"]) != 15_000_000 || num(q["price_cache_read_micros_per_m"]) != 1_500_000 {
		t.Fatalf("current quote: %v", q)
	}
	prices := versions()
	if prices[0].(map[string]any)["scheduled"] != true || prices[1].(map[string]any)["current"] != true ||
		num(prices[0].(map[string]any)["price_in_micros_per_m"]) != 17_700_000 {
		t.Fatalf("scheduled: %v", prices)
	}
	in, out, id, ok, err := MarketMin(ctx, p, w.d.Settings, now, "gpt-4o", 0)
	if err != nil || !ok || id != w.lA || in != 15_000_000 || out != 75_000_000 {
		t.Fatalf("market minimum: %d %d %d %v %v", id, in, out, ok, err)
	}
	if _, err := RefreshModelStats(ctx, p, now, LoadWeights(ctx, w.d.Settings), 10, "gpt-4o"); err != nil {
		t.Fatal(err)
	}
	tick, err := LoadTicker(ctx, p, now, 10)
	if err != nil || len(tick.Items) != 1 {
		t.Fatalf("ticker: %v %v", err, tick)
	}
	row := tick.Items[0]
	if row.MinPriceInMicrosPerM == nil || *row.MinPriceInMicrosPerM != in ||
		row.MinPriceCacheReadMicrosPerM == nil || *row.MinPriceCacheReadMicrosPerM != 1_500_000 {
		t.Fatalf("ticker price: %+v", row)
	}

	// 服务时钟刚好跨过生效边界时，即使 Redis 物理上还有缓存，也不能再用旧价。
	fc.Set(next)
	if q := quote(); num(q["price_in_micros_per_m"]) != 17_700_000 || num(q["price_cache_write_micros_per_m"]) != 11_000_000 {
		t.Fatalf("new quote: %v", q)
	}
	prices = versions()
	if prices[0].(map[string]any)["current"] != true || prices[1].(map[string]any)["current"] != false ||
		prices[0].(map[string]any)["scheduled"] != false || prices[1].(map[string]any)["scheduled"] != false {
		t.Fatalf("effective: %v", prices)
	}
}

func TestQuoteExpiry(t *testing.T) {
	at := time.Date(2026, 12, 15, 8, 9, 0, 0, time.UTC)
	if got := quoteExpiry(at, nil); !got.Equal(at.Add(QuotesTTL)) {
		t.Fatal(got)
	}
	if got := quoteExpiry(at.Add(59*time.Second), nil); !got.Equal(at.Add(time.Minute)) {
		t.Fatal(got)
	}
	early, late := at.Add(time.Second), at.Add(4*time.Second)
	if got := quoteExpiry(at, []quoteRow{{priceEnd: &early}, {}, {priceEnd: &late}}); !got.Equal(early) {
		t.Fatal(got)
	}
}
