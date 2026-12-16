package gateway

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/platform/ids"
)

// 故意不刷新路由快照和 current_price_id，模拟定时调价已生效、后台任务还没跑。
func (w *world) switchPrice(l testListing, at time.Time, in, out int64) int64 {
	w.t.Helper()
	pid := ids.New()
	w.exec(`UPDATE listing_prices SET effective_to=$2 WHERE listing_id=$1 AND effective_to IS NULL AND canceled_at IS NULL`, l.ID, at)
	w.exec(`INSERT INTO listing_prices (id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from)
        VALUES ($1,$2,$3,$4,$3,$3,$5)`, pid, l.ID, in, out, at)
	return pid
}

func TestQuoteTimePreviewRouteAndCharge(t *testing.T) {
	w := newWorld(t)
	w.g.snaps.ttl = time.Hour
	const model = "m-reprice"
	a := w.simpleModel(model, "ok")
	seller := w.user()
	b := w.listing(listingSpec{Model: model, Seller: seller, PriceIn: 4_000_000})
	w.fe.add(model, b, "ok")
	w.exec(`INSERT INTO seller_profiles (user_id,status,hold_days) VALUES ($1,2,8),($2,2,8)`, w.seller, seller)
	uid, key, kid := w.buyerKey(rich, keySpec{})
	cookies, _ := w.session(uid)
	capIn := int64(3_000_000)
	w.setKeyPrefs(kid, apikey.RoutePrefs{MaxPriceIn: &capIn})
	preview := func(name string) routeSummary {
		t.Helper()
		r := w.console("GET", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid)+"/route-preview?call_type=chat&model="+url.QueryEscape(name), nil, cookies, "")
		var v routeSummary
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &v) != nil {
			t.Fatalf("preview %d %s", r.Status, r.Body)
		}
		return v
	}
	if v := preview(model); v.Listings != 1 {
		t.Fatal(v)
	}
	boundary := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
	w.switchPrice(a, boundary, 6_000_000, 8_000_000)
	cheaper := w.switchPrice(b, boundary, 1_000_000, 2_000_000)
	at := func(when time.Time) { w.g.setNow(func() time.Time { return when }) }
	call := func(name string) resp { return w.do("POST", "/v1/chat/completions", chatBody(name, nil), bearer(key)) }
	at(boundary.Add(-time.Microsecond))
	if r := call(model); r.Status != 200 || w.listingOf(r) != a.Short {
		t.Fatalf("before change: %d %s %s", r.Status, w.listingOf(r), r.Body)
	}
	at(boundary)
	r := call(model)
	if r.Status != 200 || w.listingOf(r) != b.Short {
		t.Fatalf("at change: %d %s, expected %s", r.Status, w.listingOf(r), b.Short)
	}
	rid := r.Header.Get("X-ST-Request-Id")
	w.setRoutes(kid, model, "none", rt{a, 1, 1})
	if v := preview(model); v.ErrorCode == "" || v.Listings != 0 {
		t.Fatalf("custom over cap: %+v", v)
	}
	if r := call(model); r.Status != 503 {
		t.Fatalf("custom over cap: %d %s", r.Status, r.Body)
	}
	w.setRoutes(kid, model, "smart", rt{a, 1, 1})
	if v := preview(model); v.Listings != 1 || v.ErrorCode != "" {
		t.Fatalf("smart fallback: %+v", v)
	}
	if r := call(model); r.Status != 200 || w.listingOf(r) != b.Short {
		t.Fatalf("custom fallback: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE api_keys SET custom_routes='[]', route_prefs='{}' WHERE id=$1`, kid)
	if r := call(model + ":cheap"); r.Status != 200 || w.listingOf(r) != b.Short {
		t.Fatalf("cheap: %d %s", r.Status, r.Body)
	}
	if _, err := FlushMeters(w.ctx, w.pool, w.rdb, "test"); err != nil {
		t.Fatal(err)
	}
	// 拒绝也有一条计量，但只能产生四笔付费调用。
	if n, err := billing.New(w.d).PollMeters(w.ctx, 10); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	var charges, wrong int
	if err := w.pool.QueryRow(w.ctx, `SELECT count(*),count(*) FILTER (WHERE listing_id=$2 AND request_time>=$3)
        FROM usage_records WHERE user_id=$1 AND buyer_cost>0`, uid, a.ID, boundary).Scan(&charges, &wrong); err != nil || charges != 4 || wrong != 0 {
		t.Fatal(charges, wrong, err)
	}
	var pid, amount int64
	if err := w.pool.QueryRow(w.ctx, `SELECT price_id,buyer_cost FROM usage_records WHERE user_id=$1 AND base_request_id=$2 AND listing_id=$3 AND billing_state=1`, uid, rid, b.ID).Scan(&pid, &amount); err != nil || pid != cheaper || amount <= 0 {
		t.Fatal(pid, amount, err)
	}
}

func TestQuoteTimeGapAndCanceledPrice(t *testing.T) {
	w := newWorld(t)
	w.g.snaps.ttl = time.Hour
	const model = "m-no-price"
	a := w.simpleModel(model, "ok")
	back := w.simpleModel("m-priced", "ok")
	_, key, kid := w.buyerKey(rich, keySpec{})
	h := bearer(key)
	list := func() string { return w.do("GET", "/v1/models", nil, h).Body }
	call := func(name string) resp { return w.do("POST", "/v1/chat/completions", chatBody(name, nil), h) }
	if !strings.Contains(list(), model) {
		t.Fatal("missing fixture")
	}
	w.exec(`UPDATE listing_prices SET canceled_at=now() WHERE listing_id=$1`, a.ID)
	if r := call(model + "@" + a.Short); r.Status != http.StatusServiceUnavailable || len(w.fe.requests()) != 0 {
		t.Fatalf("canceled pin %d %v", r.Status, w.fe.models())
	}
	if r := call(model); r.Status != 503 || len(w.fe.requests()) != 0 || strings.Contains(list(), model) {
		t.Fatalf("price gap %d %v", r.Status, w.fe.models())
	}
	w.setRoutesFB(kid, model, []string{"m-priced"}, rt{a, 1, 100})
	if r := call(model); r.Status != 200 || w.listingOf(r) != back.Short {
		t.Fatalf("model fallback: %d %v", r.Status, w.fe.models())
	}
	w.exec(`UPDATE listing_prices SET effective_from=now()+interval '1 hour' WHERE listing_id=$1`, back.ID)
	if r := call(model); r.Status != 503 || len(w.fe.requests()) != 1 {
		t.Fatalf("future fallback: %d %v", r.Status, w.fe.models())
	}
	w.switchPrice(a, time.Now().Add(-time.Second), 0, 0)
	if r := call(model); r.Status != 200 || w.listingOf(r) != a.Short || !strings.Contains(list(), model) {
		t.Fatalf("valid free price: %d %s", r.Status, r.Body)
	}
}

func TestQuoteTimeVersionGuard(t *testing.T) {
	w := newWorld(t)
	w.g.snaps.ttl = time.Hour
	const model = "m-guard"
	l := w.simpleModel(model, "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	call := func(name string, headers map[string]string) resp {
		headers["Authorization"] = "Bearer " + key
		return w.do("POST", "/v1/chat/completions", chatBody(name, nil), headers)
	}
	pin := model + "@" + l.Short
	r := call(pin, map[string]string{})
	original := r.Header.Get("X-ST-Price-Id")
	if r.Status != 200 || original == "" {
		t.Fatalf("missing receipt %d %v", r.Status, r.Header)
	}
	const header = "X-ST-Expected-Price"
	if r = call(pin, map[string]string{header: original}); r.Status != 200 {
		t.Fatal(r.Status, r.Body)
	}
	if w.fe.last().Header.Get(header) != "" {
		t.Fatal("forwarded internal pricing constraint to engine")
	}
	for _, tc := range []struct {
		model   string
		headers map[string]string
	}{
		{model, map[string]string{header: original}},
		{pin, map[string]string{header: original, "X-ST-Fallback": "smart"}},
		{pin, map[string]string{header: "invalid"}},
		{pin, map[string]string{header: original + "," + original}},
	} {
		if r = call(tc.model, tc.headers); r.Status != 400 {
			t.Fatal(tc, r.Status, r.Body)
		}
	}
	newer := ids.Format(ids.ListingPrice, w.switchPrice(l, time.Now().Add(-time.Second), 3_000_000, 5_000_000))
	r = call(pin, map[string]string{header: original})
	if r.Status != 409 || r.code() != "quote_changed" || len(w.fe.requests()) != 2 {
		t.Fatal("stale", r.Status, r.Body, w.fe.models())
	}
	if r = call(pin, map[string]string{header: newer}); r.Status != 200 || r.Header.Get("X-ST-Price-Id") != newer || len(w.fe.requests()) != 3 {
		t.Fatal(r.Status, r.Body)
	}
}

func TestQuoteTimeGuardedKeyTrial(t *testing.T) {
	w := newWorld(t)
	l := w.simpleModel("m-try", "ok")
	uid, key, kid := w.buyerKey(rich, keySpec{})
	ck, csrf := w.session(uid)
	body := map[string]any{"model": "m-try@" + l.Short, "expected_price_id": ids.Format(ids.ListingPrice, ids.New())}
	for _, path := range []string{"/api/console/buy/keys/" + ids.Format(ids.APIKey, kid) + "/try", "/api/console/buy/keys/try"} {
		if path == "/api/console/buy/keys/try" {
			body["key"] = key
		}
		r := w.console("POST", path, body, ck, csrf)
		var out tryResp
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &out) != nil || out.Status != 409 || out.OK || out.ErrorCode != "quote_changed" || len(w.fe.requests()) != 0 {
			t.Fatalf("trial did not stop on stale price: %d %s", r.Status, r.Body)
		}
	}
}
