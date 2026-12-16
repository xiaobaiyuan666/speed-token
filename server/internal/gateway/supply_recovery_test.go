package gateway

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/report"
)

// 同模型的原生部署失败后，仅在允许转换并且仍满足重放条件时换用其他卖家。
// 经真实网关计量和入账后，首轮错误、尝试数、最终交付和一次扣费可相互核对。
func TestSmartRecoveryAfterPreference(t *testing.T) {
	w := newWorld(t)
	const model = "m-recover"
	good := w.simpleModel(model, "ok")
	seller := w.user()
	native := w.listing(listingSpec{Model: model, Seller: seller, Protocol: enum.ProtocolAnthropic})
	w.fe.add(model, native, "e500")
	w.exec(`INSERT INTO seller_profiles (user_id,status,hold_days) VALUES ($1,2,8),($2,2,8)`, w.seller, seller)
	uid, key, _ := w.buyerKey(rich, keySpec{})
	w.g.ProtocolFallback = true
	r := w.do("POST", "/v1/messages", msgBody(model, nil), bearer(key))
	reqs := w.fe.requests()
	if r.Status != 200 || len(reqs) != 2 || reqs[0].Model != native.Ext || reqs[1].Model != good.Ext || r.Header.Get("X-ST-Protocol-Converted") != "1" {
		t.Fatalf("status %d, attempts %v", r.Status, w.fe.models())
	}
	rid := r.Header.Get("X-ST-Request-Id")
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	s := billing.New(w.d)
	for _, want := range []int{2, 0} {
		if n, err := s.PollMeters(w.ctx, 10); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	var count int
	var cost, balance int64
	var first, last string
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*),sum(buyer_cost),max(attempts->0->>'listing_short_code'),max(attempts->1->>'listing_short_code')
 FROM usage_records WHERE user_id=$1 AND base_request_id=$2 AND listing_id=$3 AND billing_state=1`, uid, rid, good.ID).Scan(&count, &cost, &first, &last); err != nil {
		t.Fatal(err)
	}
	if err := w.pool.QueryRow(w.ctx, `SELECT cash_refundable FROM wallets WHERE user_id=$1`, uid).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if count != 1 || cost <= 0 || balance != rich-cost || first != native.Short || last != good.Short {
		t.Fatal(count, cost, balance, first, last)
	}
	// Key 的结果、买家回执和两家店的首轮归属须来自同一条网关重试链。
	usage := w.do("GET", "/v1/usage", nil, bearer(key))
	var v struct{ Totals UsageLine }
	if usage.Status != 200 || json.Unmarshal([]byte(usage.Body), &v) != nil || v.Totals.Requests != 1 || v.Totals.Delivered != 1 || v.Totals.Retried != 1 || v.Totals.Recovered != 1 || v.Totals.CostMicros != cost {
		t.Fatal(usage.Body)
	}
	gen := w.do("GET", "/v1/generation?id="+rid, nil, bearer(key))
	var g Generation
	if gen.Status != 200 || json.Unmarshal([]byte(gen.Body), &g) != nil || g.DeliveryOutcome == nil || *g.DeliveryOutcome != "delivered" || g.CostMicros == nil || *g.CostMicros != cost || g.Attempts != 2 || g.Listing == nil || *g.Listing != good.Short {
		t.Fatal(gen.Body)
	}
	mux := http.NewServeMux()
	report.Register(mux, w.d)
	w.h = mux
	for _, tc := range []struct{ seller, id, want int64 }{{seller, native.ID, 1}, {w.seller, good.ID, 0}} {
		cookies, _ := w.session(tc.seller)
		result := w.console("GET", "/api/console/sell/listings/"+ids.Format(ids.Listing, tc.id)+"/retry-origins?window=1h", nil, cookies, "")
		var data struct {
			Items []struct{ Retried, Recovered int64 }
		}
		if result.Status != 200 || json.Unmarshal([]byte(result.Body), &data) != nil || len(data.Items) != 1 || data.Items[0].Retried != tc.want || data.Items[0].Recovered != tc.want {
			t.Fatal(result.Status, result.Body)
		}
	}

}

func TestSmartRecoveryLimits(t *testing.T) {
	w := newRspWorld(t)
	const model = "m-recover-rsp"
	good := w.simpleModel(model, "ok")
	bad := w.nativeListing(model, "e429")
	_, key, kid := w.buyerKey(rich, keySpec{})
	post := func(extra map[string]any, want int, expected ...string) {
		t.Helper()
		n := len(w.fe.requests())
		r := w.do("POST", "/v1/responses", rspBody(model, extra), bearer(key))
		got := w.fe.requests()[n:]
		if r.Status != want || len(got) != len(expected) {
			t.Fatalf("status=%d models=%v", r.Status, w.fe.models())
		}
		for i, l := range expected {
			if got[i].Model != l {
				t.Fatal(w.fe.models())
			}
		}
	}
	post(map[string]any{"previous_response_id": "resp_previous"}, 429, bad.Ext)
	w.setRoutes(kid, model, "none", rt{bad, 1, 1})
	post(nil, 429, bad.Ext)
	w.setRoutes(kid, model, "smart", rt{bad, 1, 1})
	post(nil, 200, bad.Ext, good.Ext)
	w.exec(`UPDATE api_keys SET custom_routes='[]' WHERE id=$1`, kid)
	post(nil, 200, bad.Ext, good.Ext)
}

func TestPreferredSupplyLiveCheck(t *testing.T) {
	w := newWorld(t)
	w.g.snaps.ttl = time.Hour
	const model = "m-recover-live"
	alt := w.simpleModel(model, "ok")
	native := w.listing(listingSpec{Model: model, Seller: w.user(), Protocol: enum.ProtocolAnthropic})
	w.fe.add(model, native, "ok")
	uid, key, kid := w.buyerKey(rich, keySpec{})
	w.g.ProtocolFallback = true
	cookies, _ := w.session(uid)
	call := func(want int) {
		t.Helper()
		r := w.do("POST", "/v1/messages", msgBody(model, nil), bearer(key))
		if r.Status != want {
			t.Fatalf("got %d, models %v", r.Status, w.fe.models())
		}
	}
	call(200)
	w.exec(`INSERT INTO gateway_blocklist (id,scope,scope_id,reason) VALUES ($1,$2,$3,'test')`, ids.New(), enum.BlockListing, native.ID)
	r := w.console("GET", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid)+"/route-preview?model="+model+"&call_type=messages", nil, cookies, "")
	var v routeSummary
	if r.Status != 200 || json.Unmarshal([]byte(r.Body), &v) != nil || v.Listings != 1 || v.Sellers != 1 {
		t.Fatal(r.Status, r.Body)
	}
	call(200)
	if len(w.fe.requests()) != 2 || w.fe.last().Model != alt.Ext {
		t.Fatal(w.fe.models())
	}
	w.g.ProtocolFallback = false
	call(503)
	if len(w.fe.requests()) != 2 {
		t.Fatal(w.fe.models())
	}
}

func TestCustomRecoveryBounds(t *testing.T) {
	w := newWorld(t)
	const m = "m-cap-recovery"
	a := w.simpleModel(m, "e500")
	b := w.listing(listingSpec{Model: m, Seller: w.user()})
	c := w.listing(listingSpec{Model: m, Seller: w.user()})
	w.fe.add(m, b, "ok")
	w.fe.add(m, c, "ok")
	_, key, kid := w.buyerKey(rich, keySpec{})
	w.setRoutes(kid, m, "none", rt{a, 1, 1}, rt{b, 2, 1})
	w.exec(`UPDATE listings SET cap_tools=2 WHERE id=$1`, a.ID)
	w.g.snaps.Invalidate()
	body := chatBody(m, map[string]any{"tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{}}}}})
	r := w.do("POST", "/v1/chat/completions", body, bearer(key))
	if r.Status != 200 || len(w.fe.requests()) != 2 || w.fe.last().Model != b.Ext {
		t.Fatal(r.Status, w.fe.models())
	}
	// 明确不支持时，不能换用它，也不能走未授权的 c。
	w.exec(`UPDATE listings SET cap_tools=3 WHERE id=$1`, b.ID)
	w.g.snaps.Invalidate()
	r = w.do("POST", "/v1/chat/completions", body, bearer(key))
	if r.Status != 502 || len(w.fe.requests()) != 3 || w.fe.last().Model != a.Ext {
		t.Fatal(r.Status, w.fe.models())
	}
}

func TestNestedSupplyRecheck(t *testing.T) {
	w := newWorld(t)
	w.g.snaps.ttl = time.Hour
	w.g.ProtocolFallback = true
	const m = "m-live-custom"
	alt := w.simpleModel(m, "ok")
	preferred := w.listing(listingSpec{Model: m, Seller: w.user(), Protocol: enum.ProtocolAnthropic, PriceIn: 100_000})
	custom := w.listing(listingSpec{Model: m, Seller: w.user(), Protocol: enum.ProtocolAnthropic, PriceIn: 100_000})
	w.fe.add(m, preferred, "ok")
	w.fe.add(m, custom, "ok")
	uid, key, kid := w.buyerKey(10_000, keySpec{})
	w.setRoutes(kid, m, "smart", rt{custom, 1, 1})
	cookies, _ := w.session(uid)
	preview := func(n string) routeSummary {
		t.Helper()
		r := w.console("GET", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid)+"/route-preview?model="+m+"&call_type=messages&input_tokens="+n, nil, cookies, "")
		var v routeSummary
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &v) != nil {
			t.Fatal(r.Status, r.Body)
		}
		return v
	}
	if v := preview("10000"); v.Listings != 1 {
		t.Fatal(v)
	}
	for _, l := range []testListing{custom, preferred} {
		w.exec(`INSERT INTO gateway_blocklist (id,scope,scope_id,reason) VALUES ($1,$2,$3,'test')`, ids.New(), enum.BlockListing, l.ID)
	}
	if v := preview("10000"); v.ErrorCode != errBalanceInput.Code || v.Listings != 0 {
		t.Fatal(v)
	}
	if v := preview("10"); v.Listings != 1 || v.Sellers != 1 {
		t.Fatal(v)
	}
	r := w.do("POST", "/v1/messages", msgBody(m, nil), bearer(key))
	if r.Status != 200 || len(w.fe.requests()) != 1 || w.fe.last().Model != alt.Ext {
		t.Fatal(r.Status, r.Body, w.fe.models())
	}
}

func TestReplayWindow(t *testing.T) {
	start := time.Now()
	g := new(Gateway)
	x := exchange{ctx: t.Context(), g: g, start: start}
	g.setNow(func() time.Time { return start.Add(replayBudget - time.Nanosecond) })
	if !x.replayWindowOpen() {
		t.Fatal("cut off early")
	}
	g.setNow(func() time.Time { return start.Add(replayBudget) })
	if x.replayWindowOpen() {
		t.Fatal("retry after deadline")
	}
}
