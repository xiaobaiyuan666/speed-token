package report

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestBuyerQuoteAlerts(t *testing.T) {
	f := setup(t)
	db := f.d.DB
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	lid := ids.Format(ids.Listing, f.lA)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE listings SET engine_state=$1,status_changed_at=$2`, enum.EngineActive, f.yday)
	testfx.UsageRecord(t, db, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", In: 1000, Out: 50, BuyerCost: 321, At: f.yday})
	var price int64
	if err := db.QueryRow(ctx, `SELECT id FROM listing_prices WHERE listing_id=$1 AND effective_from<=$2 ORDER BY effective_from DESC LIMIT 1`, f.lA, f.now).Scan(&price); err != nil {
		t.Fatal(err)
	}
	save := func(json string) {
		t.Helper()
		r := httptest.NewRequest("PUT", "/x", strings.NewReader(json)).WithContext(ctx)
		r.SetPathValue("id", lid)
		rec := httptest.NewRecorder()
		httpx.Handle(f.h.pinBuyerQuote).ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	save(fmt.Sprintf(`{"pinned":true,"repeat_plan":{"alerts_enabled":true,"days":30,"budget_micros":"3156789","reference_price_id":%q}}`, ids.Format(ids.ListingPrice, price)))
	read := call(t, f.h.buyerQuotes, ctx, "/x?pinned=1&listing="+lid)
	if !strings.Contains(read.Raw, `"alerts_enabled":true`) {
		t.Fatal(read.Raw)
	}
	var version string
	if err := db.QueryRow(ctx, `SELECT repeat_version FROM buyer_quote_pins WHERE user_id=$1 AND listing_id=$2`, f.buyer, f.lA).Scan(&version); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		for i := 0; i < 2; i++ {
			if err := RunRepeatAlerts(ctx, f.d); err != nil {
				t.Fatal(err)
			}
		}
		var all, own int
		if err := db.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE user_id=$2 AND target=$3 AND body NOT LIKE '%3156789%')
   FROM messages WHERE kind=$1`, notify.KindRepeatQuote, f.buyer, "/me?repeat="+lid).Scan(&all, &own); err != nil {
			t.Fatal(err)
		}
		if all != want || own != want {
			t.Fatalf("all=%d own=%d want=%d", all, own, want)
		}
	}
	check(0)
	pause := func() {
		exec(`UPDATE listings SET status=$1,pause_reason='seller' WHERE id=$2`, enum.ListingPaused, f.lA)
	}
	resume := func() { exec(`UPDATE listings SET status=$1,pause_reason=NULL WHERE id=$2`, enum.ListingListed, f.lA) }
	pause()
	check(1)
	resume()
	exec(`UPDATE listings SET status_changed_at=$1 WHERE id=$2`, f.now.Add(time.Second), f.lA)
	check(1)
	exec(`UPDATE listings SET status_changed_at=$1 WHERE id=$2`, f.now, f.lA)
	check(2)
	pause()
	check(2)
	resume()
	check(2)
	exec(`UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2`, f.now, f.lA)
	exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,cache_supported,effective_from)
 VALUES ($1,$2,14000000,76000000,0,0,false,$3)`, ids.New(), f.lA, f.now)
	check(3)
	if !strings.Contains(call(t, f.h.buyerQuotes, ctx, "/x?pinned=1&listing="+lid).Raw, `"change":"repriced"`) {
		t.Fatal("notification rewrote saved price")
	}
	save(fmt.Sprintf(`{"pinned":true,"clear_plan":true,"repeat_version":%q}`, version))
	pause()
	check(3)
}
