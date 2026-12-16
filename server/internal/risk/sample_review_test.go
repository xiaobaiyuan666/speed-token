package risk

import (
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement/settletest"
)

func TestSamplePreview(t *testing.T) {
	k := settletest.New(t)
	s := New(k.S, nil)
	a, b, c := k.User(0, "", true), k.User(0, "", true), k.User(0, "", true)
	testfx.Model(t, k.DB, "review-1", "openai", 2, 100, 200)
	listing := func(seller int64) int64 {
		asset := testfx.Asset(t, k.DB, seller, "demo", "example.test", false)
		id, _ := testfx.Listing(t, k.DB, asset, testfx.ListingOpt{Model: "review-1", PriceIn: 100, PriceOut: 200})
		return id
	}
	first, second := listing(a), listing(b)
	k.Exec(`UPDATE system_settings SET value='2' WHERE key='market_min_samples'`)
	add := func(listing, buyer, seller, out int64, ago time.Duration) int64 {
		id := ids.New()
		k.Exec(`INSERT INTO usage_records(id,litellm_call_id,user_id,seller_id,listing_id,model_code,in_tokens,out_tokens,usage_source,call_type,billing_state,request_time,source)
    VALUES($1,$2,$3,$4,$5,'review-1',10,$6,1,1,1,$7,1)`, id, ids.NewRequestID(), buyer, seller, listing, out, k.Clk.Now().Add(-ago))
		return id
	}
	add(first, b, a, 4, time.Minute)
	add(first, b, a, 5, time.Minute)
	add(first, c, a, 0, time.Minute)
	add(second, a, b, 30, 2*time.Hour)
	check := func(d time.Duration, n int) sampleReport {
		t.Helper()
		out, err := s.previewSamples(k.Ctx, d)
		if err != nil || len(out.Items) != n {
			t.Fatalf("preview %+v %v", out, err)
		}
		return out
	}
	check(time.Hour, 0)
	add(first, b, a, 1, time.Minute)
	row := check(time.Hour, 1).Items[0]
	if row.ShortCount != 2 || row.Reciprocal != 0 || row.Requests != 4 || row.Volume != 50 {
		t.Fatal(row)
	}
	row = check(24*time.Hour, 2).Items[0]
	if row.ShortCount != 2 || row.Reciprocal != 3 || row.Both != 2 || row.ReciprocalTokens != 40 || row.Success != 4 {
		t.Fatal(row)
	}
	if k.Int64(`SELECT count(*) FROM risk_events`) != 0 || k.Int64(`SELECT count(*) FROM usage_records WHERE billing_state=1`) != 5 {
		t.Fatal("预览不应改变交易或生成处置")
	}
}
