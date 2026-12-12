package gateway

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 路由偏好「只用自营挂牌」（方案 6.3）：智能路由只在自营挂牌里选（同一套权重，不置顶），没有自营挂牌时 503 不改走市场卖家；
// 指定市场卖家的挂牌 403 route_preference_conflict；偏好经 /api/console/buy/routing 读写，部分更新不动其他两项。
func TestSelfOnlyRouting(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-self"})
	platform := w.user()
	market := w.listing(listingSpec{Model: "m-self", Seller: w.seller, PriceIn: 1_000_000})
	self := w.listing(listingSpec{Model: "m-self", Seller: platform, SelfOp: true, PriceIn: 3_000_000})
	w.fe.add("m-self", market, "ok")
	w.fe.add("m-self", self, "ok")
	w.model(modelSpec{Code: "m-market"})
	only := w.listing(listingSpec{Model: "m-market", Seller: w.seller})
	w.fe.add("m-market", only, "ok")

	uid, secret, _ := w.buyerKey(rich, keySpec{})
	w.exec(`INSERT INTO routing_prefs (user_id, route_source, self_only) VALUES ($1, $2, true)`, uid, enum.RouteAny)
	for i := 0; i < 6; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-self", nil), bearer(secret))
		if r.Status != 200 || r.Header.Get("X-ST-Listing") != self.Short {
			t.Fatalf("self-only #%d: %d %s listing=%s", i, r.Status, r.Body, r.Header.Get("X-ST-Listing"))
		}
	}
	r := w.do("POST", "/v1/chat/completions", chatBody("m-market", nil), bearer(secret))
	if r.Status != 503 || r.code() != "no_available_channel" || !strings.Contains(r.Body, "只用自营挂牌") {
		t.Fatalf("no self listing: %d %s", r.Status, r.Body)
	}
	r = w.do("POST", "/v1/chat/completions", chatBody("m-self@"+market.Short, nil), bearer(secret))
	if r.Status != 403 || r.code() != "route_preference_conflict" {
		t.Fatalf("pinned market listing: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-self@"+self.Short, nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("pinned self listing: %d %s", r.Status, r.Body)
	}

	// 控制台读写：部分更新
	ck, csrf := w.session(uid)
	r = w.console("GET", "/api/console/buy/routing", nil, ck, "")
	if r.Status != 200 || !strings.Contains(r.Body, `"self_only":true`) || !strings.Contains(r.Body, `"models_with_self":1`) {
		t.Fatalf("get routing: %d %s", r.Status, r.Body)
	}
	r = w.console("PUT", "/api/console/buy/routing", map[string]any{"self_only": false}, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, `"self_only":false`) || !strings.Contains(r.Body, `"route_source":"any"`) {
		t.Fatalf("put routing: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-market", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("self-only off: %d %s", r.Status, r.Body)
	}
}
