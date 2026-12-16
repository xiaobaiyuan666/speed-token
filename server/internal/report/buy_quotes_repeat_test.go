package report

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestBuyerQuoteRepeat(t *testing.T) {
	f := setup(t)
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	p := f.d.DB
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c context.Context, query string, want int) quoteRepeat {
		t.Helper()
		req := httptest.NewRequest("GET", "/x"+query, nil).WithContext(c)
		req.SetPathValue("id", ids.Format(ids.Listing, f.lA))
		rec := httptest.NewRecorder()
		httpx.Handle(f.h.buyerQuoteRepeat).ServeHTTP(rec, req)
		var out quoteRepeat
		if rec.Code != want || (want == 200 && json.Unmarshal(rec.Body.Bytes(), &out) != nil) {
			t.Fatalf("want %d got %d %.600s", want, rec.Code, rec.Body)
		}
		for _, field := range []string{"asset_id", "api_key_id", "user_id", "seller_id", "key_hash", "litellm_call_id", "error_code"} {
			if strings.Contains(rec.Body.String(), field) {
				t.Fatal(field)
			}
		}
		return out
	}
	add := func(at time.Time, key int64) int64 {
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", In: 1000, Out: 50, BuyerCost: 321, At: at})
	}
	read(context.Background(), "", 401)
	read(ctx, "?days=90", 400)
	read(ctx, "?days=7&days=30", 400)
	read(ctx, "", 404)
	other, _ := testfx.Listing(t, p, testfx.Asset(t, p, f.selfOp, "同模型", "other.example.com", false), testfx.ListingOpt{Model: "gpt-4o", PriceIn: 3000000, PriceOut: 8000000})
	exec(`SELECT st_ensure_partitions('usage_records','month',4,0)`)
	late := f.today.AddDate(0, 0, -61).Add(8 * time.Hour)
	old := add(late, f.key2)
	exec(`UPDATE usage_records SET is_stream=true WHERE id=$1`, old)
	add(late.Add(-8*24*time.Hour), f.key)
	add(late.Add(-30*24*time.Hour), f.key)
	exec(`UPDATE listings SET engine_state=$1,status_changed_at=$2`, enum.EngineActive, f.yday)
	read(ctx, "", 404)
	exec(`INSERT INTO buyer_quote_pins(user_id,listing_id,seller_id,model_code,created_at) VALUES($1,$2,$3,'gpt-4o',$4)`, f.buyer, f.lA, f.seller, late)
	read(testfx.UserCtx(context.Background(), f.selfOp), "", 404)
	a := read(ctx, "", 200)
	if a.ReferenceTier != "normal" || !a.Stream || !a.Archived || a.History.To != bjDay(late).Format(time.DateOnly) || a.History.Calls != 2 || a.History.Cost != "642" || a.History.Groups[0].Calls != 2 || a.Key != ids.Format(ids.APIKey, f.key2) || a.Last.Request != ids.Format(ids.Request, old) || a.Relisted == nil || len(a.Offers) != 2 {
		t.Fatalf("%+v", a)
	}
	if b := read(ctx, "?days=7", 200); b.History.Calls != 1 {
		t.Fatal(b)
	}
	exec(`UPDATE listings SET route_tier=$1 WHERE id=$2`, enum.TierFallback, f.lA)
	if b := read(ctx, "", 200); b.ReferenceTier != "fallback" || b.ReferencePrice == "" || len(b.Offers) != 1 || b.Offers[0].ID != ids.Format(ids.Listing, other) {
		t.Fatal(b)
	}
	exec(`UPDATE listings SET status=$1,pause_reason='seller' WHERE id=$2`, enum.ListingPaused, f.lA)
	if b := read(ctx, "", 200); b.ReferenceTier != "" || b.ReferencePrice != "" || b.Relisted != nil || len(b.Offers) != 1 || b.Offers[0].OriginalSeller || b.Offers[0].ID != ids.Format(ids.Listing, other) || b.Offers[0].PriceID == "" {
		t.Fatal(b)
	}
	exec(`UPDATE listings SET route_tier=$1 WHERE id=$2`, enum.TierFallback, other)
	if b := read(ctx, "", 200); len(b.Offers) != 0 {
		t.Fatal(b)
	}
	add(f.yday, f.key)
	cut := add(f.yday.Add(time.Hour), f.key)
	exec(`UPDATE usage_records SET is_stream=true,error_code='upstream_error' WHERE id=$1`, cut)
	estimate := add(f.yday.Add(2*time.Hour), f.key)
	exec(`UPDATE usage_records SET usage_source=$1 WHERE id=$2`, enum.UsageEstimated, estimate)
	add(f.today.AddDate(0, 0, -9), f.key)
	paid := add(f.now, f.key)
	entry, rev := ids.New(), ids.New()
	exec(`INSERT INTO settlement_entries(id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income)
			VALUES($1,$2,1,$3,$4,321,0,321)`, entry, f.seller, paid, f.buyer)
	exec(`INSERT INTO settlement_entries(id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,reverses_entry_id,reversal_seq,reversal_reason)
			VALUES($1,$2,3,$3,-321,0,-321,$4,1,$5)`, rev, f.seller, f.buyer, entry, enum.ReverseDispute)
	exec(`INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at)
			VALUES($1,$2,$3,$4,321,0,$5,$6,$7)`, ids.New(), f.buyer, enum.LedgerGift, enum.WTxDisputeReturn, enum.RefSettlementEntry, rev, f.now)
	b := read(ctx, "?days=7", 200)
	if b.Archived || b.History.Calls != 1 || b.History.Cost != "321" || b.History.Incomplete != 2 || b.History.Estimated != 1 || b.Key != ids.Format(ids.APIKey, f.key) {
		t.Fatal(b)
	}
	if b := read(ctx, "?days=30", 200); b.History.Calls != 2 {
		t.Fatal(b)
	}
	exec(`UPDATE api_keys SET status=$1 WHERE id=$2`, enum.KeyDisabled, f.key)
	if b := read(ctx, "", 200); b.Key != "" {
		t.Fatal(b)
	}
	exec(`UPDATE listings SET seller_id=$1 WHERE id=$2`, f.selfOp, f.lA)
	read(ctx, "", 404)
}
