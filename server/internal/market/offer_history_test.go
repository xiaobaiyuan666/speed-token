package market

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestPublicOfferHistory(t *testing.T) {
	w := build(t)
	ctx, p := context.Background(), w.d.DB
	run := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	local := w.now.In(clock.Shanghai)
	now := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 13579, clock.Shanghai)
	w.d.Clock.(*clock.Fake).Set(now)
	start := time.Date(local.Year(), local.Month(), local.Day()-29, 0, 0, 0, 0, clock.Shanghai)
	const day = 24 * time.Hour
	endpoint := "/api/market/listings/" + w.shC
	get := func() offerHistory {
		t.Helper()
		r := call(t, w.h.listing, ctx, endpoint+"?history=1", map[string]string{"short_code": w.shC}, nil)
		var d struct{ History offerHistory }
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &d) != nil {
			t.Fatal(r.Raw)
		}
		h := d.History
		if h.From != bjDay(start) || h.Days == nil || h.MinSamples != 50 || !h.AsOf.Equal(now.Truncate(time.Microsecond)) {
			t.Fatalf("%+v", h)
		}
		body, _ := json.Marshal(r.Body["history"])
		for _, hidden := range []string{"listing_id", "seller_id", "user_id", "buyer_cost", "asset_id", "request_id", "income", "tokens", "created_by"} {
			if strings.Contains(string(body), hidden) {
				t.Fatal(hidden)
			}
		}
		return h
	}
	if r := call(t, w.h.listing, ctx, endpoint, map[string]string{"short_code": w.shC}, nil); r.Code != 200 || r.Body["history"] != nil {
		t.Fatal("ordinary listing unexpectedly queried history")
	}
	if h := get(); len(h.Days) != 0 || !h.Prices.Complete {
		t.Fatalf("%+v", h)
	}
	for _, s := range []testfx.Stat{
		{Bucket: start.Add(-time.Minute), Req: 90, Success: 90},
		{Bucket: start, Req: 31, Success: 27, E429: 3, ReversedN: 2},
		{Bucket: start.Add(day - time.Minute), Req: 24, Success: 24},
		{Bucket: start.Add(day), Req: 60, Success: 49, E429: 11},
		{Bucket: start.Add(2 * day), Req: 60, E429: 60},
		{Bucket: now.Add(-time.Hour), Req: 100},
		{Bucket: now.Add(time.Hour), Req: 199},
	} {
		testfx.Stats(t, p, w.lC, s)
	}
	h := get()
	if d := h.Days; len(d) != 4 || d[0].Requests != 100 || d[0].Success == nil || *d[0].Success != 0 || d[1].Limited != 60 || d[1].Success != nil || d[2].Success != nil ||
		d[3].Day != h.From || d[3].Requests != 53 || d[3].Limited != 3 || d[3].Success == nil || *d[3].Success != 980000 {
		t.Fatalf("daily %+v", d)
	}
	run(`UPDATE listing_prices SET effective_from=$2,effective_to=$3,price_in=1000,price_out=1000,cache_supported=false WHERE listing_id=$1`, w.lC, start.Add(-day), start)
	run(`UPDATE listings SET listed_at=$2 WHERE id=$1`, w.lC, start.Add(-day))
	// 24 份已生效的相邻版本。含首日零点调价，之后多次同价重存、未启用的缓存价变化、启用缓存及混合调价。
	run(`INSERT INTO listing_prices(id,listing_id,effective_from,effective_to,price_in,price_out,cache_supported,price_cache_read,price_cache_write,change_kind)
		SELECT $1::bigint+i,$2,$3::timestamptz+i*interval '1 day',
			CASE WHEN i=23 THEN NULL ELSE $3::timestamptz+(i+1)*interval '1 day' END,
			CASE WHEN i=0 THEN 1100 WHEN i<=2 THEN 1000 ELSE 900 END,
			CASE WHEN i<=2 THEN 1000 ELSE 1100 END,i>=2,
			CASE i WHEN 1 THEN 200 WHEN 4 THEN 300 ELSE 100 END,100,2
		FROM generate_series(0,23)i`, int64(7200000), w.lC, start)
	run(`INSERT INTO listing_prices(id,listing_id,effective_from,price_in,price_out,price_cache_read,price_cache_write,change_kind,canceled_at)
		VALUES ($1,$2,$3,100,100,100,100,2,$3)`, ids.New(), w.lC, start.Add(day))
	want := priceActivity{Up: 2, Down: 2, Mixed: 1, CacheChanges: 1, Complete: true, CoveredSeconds: int64(now.Sub(start) / time.Second)}
	if got := get().Prices; got != want {
		t.Fatalf("price changes %+v want %+v", got, want)
	}
	run(`UPDATE listing_prices SET effective_to=effective_to-interval '1 hour' WHERE listing_id=$1 AND effective_from=$2`, w.lC, start)
	want.CoveredSeconds -= 3600
	want.Complete = false
	want.Down--
	if got := get().Prices; got != want {
		t.Fatalf("gap %+v want %+v", got, want)
	}
	run(`UPDATE models_catalog SET kind=$1 WHERE model_code='gpt-4o'`, enum.ModelEmbedding)
	if got := get().Prices; got.Up != 1 || got.Down != 1 || got.CacheChanges != 0 || got.Mixed != 0 {
		t.Fatalf("input only %+v", got)
	}
	run(`UPDATE listings SET listed_at=$2 WHERE id=$1`, w.lC, now.Add(-time.Hour))
	if got := get().Prices; got != (priceActivity{CoveredSeconds: 3600}) {
		t.Fatalf("first listed %+v", got)
	}
	r := call(t, w.h.listing, ctx, endpoint, map[string]string{"short_code": w.shC}, nil)
	var detail struct{ Prices []PriceVersion }
	if json.Unmarshal([]byte(r.Raw), &detail) != nil || len(detail.Prices) != 1 || !detail.Prices[0].EffectiveFrom.Equal(now.Add(-time.Hour).Truncate(time.Microsecond)) {
		t.Fatalf("public price before listing: %+v", detail.Prices)
	}
	run(`UPDATE listings SET listed_at=NULL WHERE id=$1`, w.lC)
	if got := get().Prices; got != (priceActivity{}) {
		t.Fatalf("missing listing date %+v", got)
	}
	if got, err := loadPriceActivity(ctx, p, w.lB, start, w.now); err != nil || got.Up != 0 || got.Down != 0 || !got.Complete {
		t.Fatalf("future price %+v %v", got, err)
	}
	run(`UPDATE listings SET status=$1 WHERE id=$2`, enum.ListingDelisted, w.lC)
	if r := call(t, w.h.listing, ctx, endpoint+"?history=1", map[string]string{"short_code": w.shC}, nil); r.Code != 404 {
		t.Fatal("delisted")
	}
}
