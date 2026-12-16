package report

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestBuyerQuotes(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	other := testfx.UserCtx(context.Background(), f.selfOp)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c context.Context, q string) buyerQuotePage {
		t.Helper()
		res := call(t, f.h.buyerQuotes, c, "/x?"+q)
		var out buyerQuotePage
		if res.Code != 200 || json.Unmarshal([]byte(res.Raw), &out) != nil || out.Items == nil {
			t.Fatalf("buyer quotes %d %s", res.Code, res.Raw)
		}
		for _, k := range []string{"seller_id", "api_key_id", "key_hash", "key_prefix", "key_tail", "user_id", "asset_id", "error_code", "litellm_call_id"} {
			if strings.Contains(res.Raw, k) {
				t.Fatal("unexpected raw field", k)
			}
		}
		return out
	}
	pin := func(c context.Context, id int64, body string, code int) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/x", strings.NewReader(body)).WithContext(c)
		req.SetPathValue("id", ids.Format(ids.Listing, id))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		httpx.Handle(f.h.pinBuyerQuote).ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatalf("want %d, got %d %s", code, rec.Code, rec.Body.String())
		}
	}
	const yes = `{"pinned":true}`
	const no = `{"pinned":false}`
	if call(t, f.h.buyerQuotes, context.Background(), "/x").Code != 401 {
		t.Fatal("anonymous")
	}
	for _, q := range []string{"listing=abc", "listing=lst_0000000000000", "q=%00", "pinned=false", "page_size=0", "page=-1"} {
		if call(t, f.h.buyerQuotes, ctx, "/x?"+q).Code != 400 {
			t.Fatal(q)
		}
	}
	pin(context.Background(), f.lA, yes, 401)
	pin(ctx, f.lA, "{}", 400)
	pin(ctx, f.lA, yes, 404)
	exec(`UPDATE listings SET engine_state=$1`, enum.EngineActive)
	add := func(state, status int16, cost int64, at time.Time) int64 {
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, ListingID: f.lA, SellerID: f.seller, Model: "gpt-4o", In: 200,
			Out: 10, At: at, BillingState: state, BuyerCost: cost, StatusCode: status})
	}
	start := f.today.AddDate(0, 0, -29)
	add(enum.BillingCharged, 200, 888, start.Add(-time.Microsecond))
	add(enum.BillingCharged, 200, 888, f.now.Add(time.Microsecond))
	add(enum.BillingFailed, 503, 0, f.now)
	add(enum.BillingFailed, 429, 0, f.now)
	add(enum.BillingFailed, 499, 0, f.now)
	add(enum.BillingCharged, 200, 0, f.yday)
	add(enum.BillingBlocked, 403, 0, f.now)
	add(enum.BillingPlatformPaid, 200, 0, f.now)
	broken := add(enum.BillingCharged, 200, 0, f.now)
	exec(`UPDATE usage_records SET error_code='stream_error' WHERE id=$1`, broken)
	if read(ctx, "").Total != 0 {
		t.Fatal("no positive charge")
	}
	pin(ctx, f.lA, yes, 404)
	request := add(enum.BillingCharged, 200, 999, start)
	exec(`UPDATE usage_records SET price_id=(SELECT current_price_id FROM listings WHERE id=$1),overhead_bearer=$2,api_key_id=$4 WHERE id=$3`, f.lA, enum.OverheadBuyer, request, f.key2)
	exec(`UPDATE listing_prices SET effective_to=$1 WHERE listing_id=$2`, f.now, f.lA)
	exec(`INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,cache_supported,effective_from)
         VALUES ($1,$2,14000000,76000000,0,0,false,$3)`, ids.New(), f.lA, f.now)
	// 同一买家的同一请求先后入账时，补录的失败不应多算一次，也不能替换实际成交。
	late := add(enum.BillingFailed, 502, 0, f.now)
	exec(`UPDATE usage_records SET base_request_id=$1 WHERE id=$2`, ids.Format(ids.Request, request), late)
	out := read(ctx, "q=GPT-4")
	if out.Total != 1 || len(out.Items) != 1 {
		t.Fatal(out)
	}
	it := out.Items[0]
	if it.Success != 2 || it.Failed != 2 || it.Disconnected != 1 || it.Limited != 1 || it.Cost != "999" ||
		it.LastPaid == nil || !it.LastPaid.Equal(start) || it.Request == nil || *it.Request != ids.Format(ids.Request, request) ||
		it.Previous == nil || it.Previous.Input != 15000000 || it.Previous.Read == nil || it.Previous.Bearer == nil || int16(*it.Previous.Bearer) != enum.OverheadBuyer ||
		it.Current == nil || it.Current.Input != 14000000 || it.Current.Output != 76000000 || it.Current.Read != nil ||
		it.Seller != market.SellerRef(f.seller) || !it.Enabled || it.Source == nil || it.Pinned {
		t.Fatalf("%+v prev=%+v now=%+v", it, it.Previous, it.Current)
	}
	// 较新的失败、零扣费等使用了别的 Key，不能替代上一次实际扣费的 Key。
	if it.LastKeyID == nil || *it.LastKeyID != ids.Format(ids.APIKey, f.key2) {
		t.Fatal("wrong repeat key")
	}
	exec(`UPDATE api_keys SET status=$1 WHERE id=$2`, enum.KeyDeleted, f.key2)
	if read(ctx, "").Items[0].LastKeyID != nil {
		t.Fatal("deleted key")
	}
	another := testfx.APIKey(t, p, f.selfOp, "其他买家", enum.KeyEnabled, nil, nil)
	exec(`UPDATE usage_records SET api_key_id=$1 WHERE id=$2`, another, request)
	if read(ctx, "").Items[0].LastKeyID != nil {
		t.Fatal("foreign key")
	}
	if read(other, "listing="+it.ID).Total != 0 || read(ctx, "pinned=1").Total != 0 {
		t.Fatal("wrong scope")
	}
	pin(other, f.lA, yes, 404)
	pin(ctx, f.lA, yes, 200)
	pin(ctx, f.lA, yes, 200)
	pin(other, f.lA, no, 200)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, ListingID: f.lB, SellerID: f.selfOp, Model: "qwen-max", In: 30, At: f.yday, BuyerCost: 50})
	if out := read(ctx, "page_size=1"); out.Total != 2 || len(out.Items) != 1 || !out.Items[0].Pinned || out.Items[0].ID != it.ID {
		t.Fatal(out)
	}
	if out := read(ctx, "page_size=1&page=2"); out.Total != 2 || out.Items[0].Pinned || out.Items[0].Previous != nil {
		t.Fatal(out)
	}
	if out := read(ctx, "q="+it.Short); out.Total != 1 || out.Items[0].ID != it.ID {
		t.Fatal(out)
	}
	exec(`UPDATE listings SET status=$1,pause_reason='seller' WHERE id=$2`, enum.ListingPaused, f.lA)
	paused := read(ctx, "listing="+it.ID).Items[0]
	if paused.Current != nil || paused.Reason == nil || *paused.Reason != "paused" || paused.Source != nil || paused.Previous == nil {
		t.Fatal(paused)
	}
	// 置顶后挂牌转交，即便新卖家也有成交，原置顶仍不可直接复用。
	exec(`UPDATE listings SET seller_id=$1,status=$2 WHERE id=$3`, f.selfOp, enum.ListingListed, f.lA)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.selfOp, ListingID: f.lA, Model: "gpt-4o", In: 20, At: f.now, BuyerCost: 8})
	if transferred := read(ctx, "listing="+it.ID); transferred.Total != 1 || transferred.Items[0].Current != nil ||
		!transferred.Items[0].Pinned || transferred.Items[0].Cost != "999" {
		t.Fatal(transferred)
	}
	exec(`UPDATE listings SET seller_id=$1 WHERE id=$2`, f.seller, f.lA)
	exec(`DELETE FROM usage_records WHERE user_id=$1`, f.buyer)
	expired := read(ctx, "pinned=1").Items[0]
	if expired.LastPaid != nil || expired.Request != nil || expired.LastKeyID != nil || expired.Previous != nil || !expired.Pinned || expired.Cost != "0" {
		t.Fatal(expired)
	}
	exec(`UPDATE models_catalog SET status=$1 WHERE model_code='gpt-4o'`, enum.CatalogDisabled)
	if read(ctx, "").Items[0].Enabled {
		t.Fatal("disabled model")
	}
	pin(ctx, f.lA, no, 200)
	pin(ctx, f.lA, no, 200)
	if read(ctx, "").Total != 0 {
		t.Fatal("expired pin not removed")
	}
	exec(`UPDATE models_catalog SET status=$1 WHERE model_code='gpt-4o'`, enum.CatalogEnabled)
	add(enum.BillingCharged, 200, 2000, f.now)
	exec(`UPDATE assets SET seller_id=$1 WHERE id=(SELECT asset_id FROM listings WHERE id=$2)`, f.buyer, f.lA)
	if read(ctx, "").Total != 0 {
		t.Fatal("self supplied")
	}
	pin(ctx, f.lA, yes, 404)
	exec(`UPDATE users SET status=$1 WHERE id=$2`, enum.UserDisabled, f.buyer)
	pin(ctx, f.lB, no, 403)
	exec(`UPDATE users SET status=$1 WHERE id=$2`, enum.UserActive, f.buyer)
	for range maxQuotePins {
		asset := testfx.Asset(t, p, f.seller, "云栈", "relay.example.com", false)
		listing, _ := testfx.Listing(t, p, asset, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 200, PriceOut: 300})
		testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: listing, Model: "gpt-4o", In: 20, At: f.now, BuyerCost: 8})
		pin(ctx, listing, yes, 200)
		pin(ctx, listing, yes, 200)
	}
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.selfOp, ListingID: f.lB, Model: "qwen-max", In: 20, At: f.now, BuyerCost: 8})
	pin(ctx, f.lB, yes, 409)
	if n := read(ctx, "pinned=1").Total; n != maxQuotePins {
		t.Fatal(n)
	}

}

func TestBuyerQuotesRecovery(t *testing.T) {
	f := setup(t)
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.d.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func() buyerQuote {
		t.Helper()
		res := call(t, f.h.buyerQuotes, ctx, "/x?listing="+ids.Format(ids.Listing, f.lA))
		var page buyerQuotePage
		if res.Code != 200 || json.Unmarshal([]byte(res.Raw), &page) != nil || len(page.Items) != 1 {
			t.Fatal(res.Code, res.Raw)
		}
		return page.Items[0]
	}
	base := f.now.Add(-time.Hour)
	add := func(minutes int, status int16, cost int64) int64 {
		t.Helper()
		state := int16(enum.BillingCharged)
		if status != 200 {
			state = enum.BillingFailed
		}
		return testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller,
			ListingID: f.lA, Model: "gpt-4o", BillingState: state, StatusCode: status, BuyerCost: cost, In: 20,
			At: base.Add(time.Duration(minutes) * time.Minute)})
	}
	req := func(id int64) string { return ids.Format(ids.Request, id) }
	full := add(0, 200, 72000)
	if row := read(); row.LastIncomplete != nil || row.Compare == nil || row.Compare.Request != req(full) {
		t.Fatal(row)
	}
	broken := add(10, 200, 18000)
	exec(`UPDATE usage_records SET is_stream=true,error_code='upstream_error',ended_at=$1 WHERE id=$2`, base.Add(15*time.Minute), broken)
	row := read()
	issue := row.LastIncomplete
	if issue == nil || issue.Request != req(broken) || !issue.At.Equal(base.Add(10*time.Minute)) ||
		issue.Outcome != "stream_errors" || issue.Cost != "18000" || issue.Recovery != nil ||
		row.Request == nil || *row.Request != req(broken) || row.Compare == nil || row.Compare.Request != req(full) ||
		!row.Compare.At.Equal(base) || row.Cost != "90000" {
		t.Fatalf("wrong charge or quote reference: %+v %+v", row, issue)
	}

	// 并发请求、其他买家和其他挂牌的成功不代表本次中断后又交付过。
	add(14, 200, 0)
	add(15, 200, 0)
	exec(`UPDATE usage_records SET user_id=$1 WHERE id=$2`, f.selfOp, add(16, 200, 72000))
	// 同一平台请求跨卖家重试成功，中间失败不能覆盖本挂牌的断流。
	retry := add(17, 502, 0)
	testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.selfOp,
		ListingID: f.lB, Model: "qwen-max", At: base.Add(18 * time.Minute), BuyerCost: 100})
	exec(`UPDATE usage_records SET base_request_id=$1 WHERE listing_id=$2 AND user_id=$3`, req(retry), f.lB, f.buyer)
	exec(`UPDATE usage_records SET error_code='content_blocked' WHERE id=$1`, add(19, 403, 0))
	exec(`UPDATE usage_records SET billing_state=$1 WHERE id=$2`, enum.BillingBlocked, add(20, 429, 0))
	exec(`UPDATE usage_records SET billing_state=$1 WHERE id=$2`, enum.BillingPlatformPaid, add(21, 200, 0))
	if row = read(); row.LastIncomplete == nil || row.LastIncomplete.Request != req(broken) ||
		row.LastIncomplete.Recovery != nil || row.Failed != 1 || row.Limited != 0 || row.Success != 3 {
		t.Fatal(row, row.LastIncomplete)
	}

	// 估算计费的成功只作为后续完整交付的证据，不进入可复用的用量。
	recovery := add(22, 200, 123)
	exec(`UPDATE usage_records SET usage_source=$1 WHERE id=$2`, enum.UsagePlatformEstimated, recovery)
	row = read()
	if row.LastIncomplete == nil || row.LastIncomplete.Recovery == nil || row.LastIncomplete.Recovery.Request != req(recovery) ||
		!row.LastIncomplete.Recovery.At.Equal(base.Add(22*time.Minute)) || row.Compare == nil || row.Compare.Request != req(full) {
		t.Fatal(row)
	}
	limited := add(23, 429, 0)
	if issue = read().LastIncomplete; issue == nil || issue.Outcome != "limited" || issue.Request != req(limited) || issue.Recovery != nil || issue.Cost != "0" {
		t.Fatal(issue)
	}
	exec(`UPDATE usage_records SET client_disconnected=true WHERE id=$1`, add(24, 200, 1800))
	exec(`DELETE FROM usage_records WHERE id=$1`, full)
	if row = read(); row.LastIncomplete == nil || row.LastIncomplete.Outcome != "disconnected" || row.LastIncomplete.Cost != "1800" || row.Compare != nil {
		t.Fatal(row)
	}
}

func TestBuyerQuoteInterruptedCharges(t *testing.T) {
	f := setup(t)
	ctx := testfx.UserCtx(context.Background(), f.buyer)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.d.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(ago time.Duration, broken bool) (int64, int64) {
		t.Helper()
		id := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA,
			Model: "gpt-4o", BuyerCost: 100, At: f.now.Add(-ago)})
		exec(`UPDATE usage_records SET ended_at=request_time+interval '1 second' WHERE id=$1`, id)
		if broken {
			exec(`UPDATE usage_records SET is_stream=true,error_code='upstream_error' WHERE id=$1`, id)
		}
		entry := ids.New()
		exec(`INSERT INTO settlement_entries(id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income)
            VALUES($1,$2,1,$3,$4,100,0,100)`, entry, f.seller, id, f.buyer)
		return id, entry
	}
	refund := func(entry, amount int64, ledger int16, seq int) {
		rev := ids.New()
		exec(`INSERT INTO settlement_entries(id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,reverses_entry_id,reversal_seq,reversal_reason)
            VALUES($1,$2,3,$3,-$4::bigint,0,-$4::bigint,$5,$6,$7)`, rev, f.seller, f.buyer, amount, entry, seq, enum.ReverseDispute)
		exec(`INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at)
            VALUES($1,$2,$3,$4,$5,0,$6,$7,$8)`, ids.New(), f.buyer, ledger, enum.WTxDisputeReturn, amount, enum.RefSettlementEntry, rev, f.now)
	}
	dispute := func(id int64, active bool) string {
		k := ids.New()
		status := enum.DisputeWithdrawn
		if active {
			status = enum.DisputeSellerReply
		}
		exec(`INSERT INTO disputes(id,dispute_no,buyer_id,seller_id,reason,status)
          VALUES($1,'DP-'||$1::bigint,$2,$3,2,$4)`, k, f.buyer, f.seller, status)
		exec(`INSERT INTO dispute_items(id,dispute_id,usage_record_id,amount,active) VALUES($1,$2,$3,100,$4)`, ids.New(), k, id, active)
		return ids.Format(ids.Dispute, k)
	}
	older, _ := add(9*24*time.Hour, false)
	_, complete := add(8*24*time.Hour, false)
	refund(complete, 100, enum.LedgerGift, 1)
	expired, _ := add(7*24*time.Hour+time.Second, true)
	pending, _ := add(6*time.Hour, true)
	active := dispute(pending, true)
	dispute(pending, false)
	closed, partial := add(5*time.Hour, true)
	done := dispute(closed, false)
	refund(partial, 40, enum.LedgerCashTransferred, 1)
	full, returned := add(4*time.Hour, true)
	refund(returned, 60, enum.LedgerCashRefundable, 1)
	refund(returned, 40, enum.LedgerGift, 2)
	todo, _ := add(3*time.Hour, true)
	limited := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA,
		Model: "gpt-4o", BillingState: enum.BillingFailed, StatusCode: 429, At: f.now.Add(-time.Minute)})
	req := func(id int64) string { return ids.Format(ids.Request, id) }
	read := func() buyerQuote {
		t.Helper()
		r := call(t, f.h.buyerQuotes, ctx, "/x?interrupted=1")
		var b buyerQuotePage
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &b) != nil || b.Total != 1 {
			t.Fatal(r.Code, r.Raw)
		}
		return b.Items[0]
	}
	if q := read(); q.LastIncomplete == nil || q.LastIncomplete.Request != req(limited) || q.Interrupted != 5 || q.InterruptedNet != "360" ||
		q.Returned != "240" || q.Net != "460" || q.Compare == nil || q.Compare.Request != req(older) {
		t.Fatalf("%+v", q)
	}
	if r := call(t, f.h.buyerQuotes, ctx, "/x?interrupted=0"); r.Code != 400 {
		t.Fatal(r.Raw)
	}
	details := func(c context.Context, path string, code int) interruptedCharges {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil).WithContext(c)
		r.SetPathValue("id", ids.Format(ids.Listing, f.lA))
		rec := httptest.NewRecorder()
		httpx.Handle(f.h.buyerQuoteInterruptions).ServeHTTP(rec, r)
		var out interruptedCharges
		if rec.Code != code || (code == 200 && json.Unmarshal(rec.Body.Bytes(), &out) != nil) || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal(rec.Code, rec.Body.String())
		}
		for _, secret := range []string{"seller_id", "user_id", "litellm_call_id", "entry_id", "buyer_id", "api_key_id", "error_code"} {
			if strings.Contains(rec.Body.String(), secret) {
				t.Fatal(secret)
			}
		}
		return out
	}
	details(context.Background(), "/x", 401)
	details(ctx, "/x?page=0", 400)
	if b := details(testfx.UserCtx(context.Background(), f.selfOp), "/x", 200); b.Total != 0 || len(b.Items) > 0 {
		t.Fatal(b)
	}
	first := details(ctx, "/x?page_size=2", 200)
	if first.Total != 5 || len(first.Items) != 2 || first.Items[0].Request != req(todo) || !first.Items[0].CanCheck ||
		first.Items[1].Dispute != active || !first.Items[1].Active || first.Items[1].CanCheck {
		t.Fatal(first)
	}
	all := details(ctx, "/x", 200)
	seen := map[string]interruptedCharge{}
	for _, item := range all.Items {
		seen[item.Request] = item
	}
	if c := seen[req(closed)]; c.Dispute != done || c.Active || c.CanCheck || c.Returned != "40" || c.Net != "60" {
		t.Fatal(c)
	}
	if c := seen[req(full)]; c.CanCheck || c.Net != "0" || c.Returned != "100" {
		t.Fatal(c)
	}
	if c := seen[req(expired)]; c.CanCheck || c.Deadline == nil || !c.Deadline.Equal(f.now) {
		t.Fatal(c)
	}
	exec(`DELETE FROM usage_records WHERE id=$1`, older)
	if read().Compare != nil {
		t.Fatal("fully returned bill must not be reused")
	}
}
