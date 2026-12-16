package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 假引擎走实际网关、入账和买家详情。即使计量表已清理、原挂牌已调价，
// 仍应区分明确指定、允许后切换、默认不切换，以及备用模型交付。
func TestGatewayBuyerReceipt(t *testing.T) {
	w := newWorld(t)
	uid, key, kid := w.buyerKey(rich, keySpec{})
	w.exec(`INSERT INTO seller_profiles (user_id, status, hold_days) VALUES ($1, 2, 8)`, w.seller)
	w.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status)
		VALUES ($1,1,0,80000,30000,now() - interval '1 day',2)`, ids.New())
	const model = "m-receipt"
	bad := w.simpleModel(model, "e500")
	good := w.listing(listingSpec{Model: model, Seller: w.seller, Tier: enum.TierFallback})
	w.fe.add(model, good, "ok")
	w.model(modelSpec{Code: "m-empty"})
	w.simpleModel("m-failing", "e500")
	w.simpleModel("m-backup", "ok")
	w.setRoutesFB(kid, "m-empty", []string{"m-backup"})
	svc := billing.New(w.d)
	call := func(name string, allow bool, status int) string {
		t.Helper()
		h := bearer(key)
		if allow {
			h["X-ST-Fallback"] = "smart"
		}
		r := w.do("POST", "/v1/chat/completions", chatBody(name, nil), h)
		if r.Status != status {
			t.Fatalf("call %s: %d %s", name, r.Status, r.Body)
		}
		return r.Header.Get("X-ST-Request-Id")
	}
	strict := call(model+"@"+bad.Short, false, http.StatusBadGateway)
	switched := call(model+"@"+bad.Short, true, http.StatusOK)
	direct := call(model+"@"+good.Short, false, http.StatusOK)
	backup := call("m-empty", false, http.StatusOK)
	w.setRoutesFB(kid, "m-failing", []string{"m-backup"})
	retried := call("m-failing", false, http.StatusOK)
	if n, err := FlushMeters(w.ctx, w.pool, w.rdb, "receipt"); err != nil || n != 7 {
		t.Fatalf("flush %d %v", n, err)
	}
	if n, err := svc.PollMeters(w.ctx, 100); err != nil || n != 7 {
		t.Fatalf("poll %d %v", n, err)
	}
	w.exec(`DELETE FROM request_meters WHERE user_id = $1`, uid)
	var oldPrice int64
	if err := w.pool.QueryRow(w.ctx, `SELECT current_price_id FROM listings WHERE id=$1`, good.ID).Scan(&oldPrice); err != nil {
		t.Fatal(err)
	}
	newPrice := ids.New()
	w.exec(`UPDATE listing_prices SET effective_to=now() WHERE id=$1`, oldPrice)
	w.exec(`INSERT INTO listing_prices(id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1,$2,1000000,4000000,1000000,1000000,now())`, newPrice, good.ID)
	w.exec(`UPDATE listings SET current_price_id=$2 WHERE id=$1`, good.ID, newPrice)

	mux := http.NewServeMux()
	billing.Register(mux, w.d)
	login := httptest.NewRecorder()
	if _, err := w.d.Sessions.Create(w.ctx, login, w.d.Sessions.User, uid, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.d.Sessions.DestroyAll(context.Background(), w.d.Sessions.User, uid) })
	get := func(id string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs/"+id, nil)
		for _, c := range login.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var d map[string]any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &d) != nil {
			t.Fatalf("request %s: %d %s", id, rec.Code, rec.Body)
		}
		return d
	}
	if d := get(strict); d["success"] != false || d["requested_listing_short_code"] != bad.Short ||
		d["fallback_allowed"] != false || d["route_changed"] != nil || d["fallback_reason"] != nil {
		t.Fatalf("strict failure %+v", d)
	}
	if d := get(direct); d["success"] != true || d["requested_listing_short_code"] != good.Short ||
		d["fallback_allowed"] != false || d["route_changed"] != false {
		t.Fatalf("direct %+v", d)
	}
	for _, id := range []string{switched, switched + ".1"} {
		d := get(id)
		if d["request_id"] != switched || d["requested_listing_short_code"] != bad.Short || d["requested_model_code"] != model ||
			d["listing_short_code"] != good.Short || d["fallback_allowed"] != true || d["route_changed"] != true ||
			d["fallback_reason"] != "pinned_failure" || d["price_id"] != ids.Format(ids.ListingPrice, oldPrice) || d["price_effective_from"] == nil {
			t.Fatalf("fallback %+v", d)
		}
		atts := d["attempts"].([]any)
		if len(atts) != 2 || atts[0].(map[string]any)["status_code"] != float64(502) ||
			d["items"].([]any)[0].(map[string]any)["unit_price_micros_per_m"] != float64(2_000_000) {
			t.Fatalf("wrong attempts or price %+v", d)
		}
	}
	if d := get(backup); d["requested_model_code"] != "m-empty" || d["model_code"] != "m-backup" ||
		d["fallback_reason"] != "model_unavailable" || d["fallback_allowed"] != nil || d["requested_listing_short_code"] != nil {
		t.Fatalf("backup %+v", d)
	}
	if d := get(retried); d["requested_model_code"] != "m-failing" || d["model_code"] != "m-backup" ||
		d["fallback_reason"] != "model_failed" || d["route_changed"] != nil {
		t.Fatalf("model retry %+v", d)
	}
}
