package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 附加提示词的路由（A 第 6 条 M4）：智能路由默认排除 buyer 挂牌、清空时 503 no_clean_listing、
// 指定挂牌放行、X-ST-Fallback: smart 回退同样过滤、开了偏好后参与选路（组内没有被排除的挂牌时仍走组名）、
// buyer 挂牌「输入 + 附加量」超出上下文时跳过、余额预检加每次固定成本。

func (w *world) buyerListing(l testListing, tokens int64) {
	w.t.Helper()
	w.exec(`UPDATE listings SET overhead_bearer = $2, overhead_in_tokens = $3 WHERE id = $1`, l.ID, enum.OverheadBuyer, tokens)
	w.g.snaps.Invalidate()
}

func (w *world) allowOverhead(uid int64, on bool) {
	w.t.Helper()
	w.exec(`INSERT INTO routing_prefs (user_id, route_source, allow_overhead) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET allow_overhead = EXCLUDED.allow_overhead`, uid, enum.RouteAny, on)
}

func TestOverheadSmartRouteExcludesBuyer(t *testing.T) {
	w := newWorld(t)
	w.g.NoCacheAffinity = true // 本测试看分流 / 组内选路，同一请求体会被缓存亲和粘住
	// 混合组：seller 挂牌单价高、buyer 挂牌单价低
	w.model(modelSpec{Code: "m-mix"})
	clean := w.listing(listingSpec{Model: "m-mix", Seller: w.seller, PriceIn: 3_000_000})
	buy := w.listing(listingSpec{Model: "m-mix", Seller: w.seller, PriceIn: 1_000_000})
	w.buyerListing(buy, 22_000)
	w.fe.add("m-mix", clean, "ok")
	w.fe.add("m-mix", buy, "ok")
	// 只有 buyer 挂牌的组
	w.model(modelSpec{Code: "m-only"})
	only := w.listing(listingSpec{Model: "m-only", Seller: w.seller})
	w.buyerListing(only, 22_000)
	w.fe.add("m-only", only, "ok")
	// 没有 buyer 挂牌的组：仍走组名（防止性能回退）
	w.simpleModel("m-plain", "ok")

	uid, secret, _ := w.buyerKey(rich, keySpec{})

	// 未开偏好：混合组只命中 seller 挂牌（受限选路，以挂牌 ID 调用）
	for i := 0; i < 8; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(secret))
		if r.Status != 200 || r.Header.Get("X-ST-Listing") != clean.Short || w.fe.last().Model != clean.Ext {
			t.Fatalf("mix #%d: %d %s model=%s", i, r.Status, r.Body, w.fe.last().Model)
		}
	}
	// 只剩 buyer 挂牌：503 no_clean_listing，中文提示；不调引擎
	before := len(w.fe.requests())
	r := w.do("POST", "/v1/chat/completions", chatBody("m-only", nil), bearer(secret))
	if r.Status != 503 || r.code() != "no_clean_listing" || !strings.Contains(r.Body, "允许附加提示词的挂牌") || !strings.Contains(r.Body, "@短码") {
		t.Fatalf("only buyer: %d %s", r.Status, r.Body)
	}
	r = w.do("POST", "/v1/messages", msgBody("m-only", nil), bearer(secret))
	var an struct{ Error struct{ Type, Code string } }
	_ = json.Unmarshal([]byte(r.Body), &an)
	if r.Status != 503 || an.Error.Code != "no_clean_listing" || an.Error.Type != "overloaded_error" {
		t.Fatalf("only buyer messages: %d %s", r.Status, r.Body)
	}
	if n := len(w.fe.requests()); n != before {
		t.Fatalf("engine called on 503: %d", n-before)
	}
	// 被拦截的请求也写计量（入账记「未计费（拦截）」）
	if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != 1 || ms[0]["error_code"] != "no_clean_listing" {
		t.Fatalf("reject meter %+v", ms)
	}
	// 指定挂牌不拦
	r = w.do("POST", "/v1/chat/completions", chatBody("m-only@"+only.Short, nil), bearer(secret))
	if r.Status != 200 || w.fe.last().Model != only.Ext {
		t.Fatalf("pinned buyer: %d %s", r.Status, r.Body)
	}
	// 没有 buyer 挂牌的组照旧走组名
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-plain", nil), bearer(secret)); r.Status != 200 || w.fe.last().Model != "m-plain" {
		t.Fatalf("plain group: %d model=%s", r.Status, w.fe.last().Model)
	}

	// 开了偏好：只有 buyer 挂牌的组可用；混合组候选集 = 全组，交给引擎组内选路（权重已按有效综合单价算）
	w.allowOverhead(uid, true)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-only", nil), bearer(secret)); r.Status != 200 || w.fe.last().Model != "m-only" {
		t.Fatalf("allowed only: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(secret)); r.Status != 200 || w.fe.last().Model != "m-mix" {
		t.Fatalf("allowed mix group: %d model=%s", r.Status, w.fe.last().Model)
	}
	// 只用官方直连先判：没有官方挂牌仍是 no_official_listing，不被附加提示词那一道改写
	w.allowOverhead(uid, false)
	hdr := bearer(secret)
	hdr["X-ST-Route"] = "official-only"
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-only", nil), hdr); r.Status != 503 || r.code() != "no_official_listing" {
		t.Fatalf("official first: %d %s", r.Status, r.Body)
	}
}

func TestOverheadFallbackSmartFilters(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-fb"})
	badBuyer := w.listing(listingSpec{Model: "m-fb", Seller: w.seller})
	w.buyerListing(badBuyer, 5_000)
	otherBuyer := w.listing(listingSpec{Model: "m-fb", Seller: w.seller})
	w.buyerListing(otherBuyer, 5_000)
	w.fe.add("m-fb", badBuyer, "e500")
	w.fe.add("m-fb", otherBuyer, "ok")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	hdr := bearer(secret)
	hdr["X-ST-Fallback"] = "smart"

	// 指定的 buyer 挂牌失败，回退经过 smartPlan：剩下的也是 buyer 挂牌、没开偏好 → 不回退，返回原错误
	r := w.do("POST", "/v1/chat/completions", chatBody("m-fb@"+badBuyer.Short, nil), hdr)
	if r.Status != 502 || r.code() != "upstream_error" {
		t.Fatalf("fallback filtered: %d %s", r.Status, r.Body)
	}
	for _, q := range w.fe.requests() {
		if q.Model == otherBuyer.Ext || q.Model == "m-fb" {
			t.Fatalf("fallback reached buyer listing: %s", q.Model)
		}
	}
	// 加一个 seller 挂牌后，回退命中它
	clean := w.listing(listingSpec{Model: "m-fb", Seller: w.seller})
	w.fe.add("m-fb", clean, "ok")
	r = w.do("POST", "/v1/chat/completions", chatBody("m-fb@"+badBuyer.Short, nil), hdr)
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != clean.Short || w.fe.last().Model != clean.Ext {
		t.Fatalf("fallback to clean: %d %s", r.Status, r.Body)
	}
}

func TestOverheadContextSkip(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-ctx"})
	w.exec(`UPDATE models_catalog SET context_length = 22100 WHERE model_code = 'm-ctx'`)
	buy := w.listing(listingSpec{Model: "m-ctx", Seller: w.seller})
	w.buyerListing(buy, 22_000)
	w.fe.add("m-ctx", buy, "ok")
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	w.allowOverhead(uid, true)

	// 短输入：计数 + 22000 ≤ 22100，可选
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-ctx", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("short: %d %s", r.Status, r.Body)
	}
	// 长输入：超出上下文，buyer 挂牌被跳过；只剩它时 503（上下文文案）
	long := map[string]any{"model": "m-ctx", "messages": []map[string]any{{"role": "user", "content": strings.Repeat("hello world ", 200)}}}
	r := w.do("POST", "/v1/chat/completions", long, bearer(secret))
	if r.Status != 503 || r.code() != "no_clean_listing" || !strings.Contains(r.Body, "上下文") {
		t.Fatalf("long only buyer: %d %s", r.Status, r.Body)
	}
	// 有 seller 挂牌时改走 seller 挂牌（受限选路）
	clean := w.listing(listingSpec{Model: "m-ctx", Seller: w.seller})
	w.fe.add("m-ctx", clean, "ok")
	r = w.do("POST", "/v1/chat/completions", long, bearer(secret))
	if r.Status != 200 || w.fe.last().Model != clean.Ext {
		t.Fatalf("long with clean: %d model=%s", r.Status, w.fe.last().Model)
	}
	// 指定挂牌不做上下文跳过（上游自己会拒绝或截断）
	if r := w.do("POST", "/v1/chat/completions", map[string]any{"model": "m-ctx@" + buy.Short, "messages": long["messages"]}, bearer(secret)); r.Status != 200 {
		t.Fatalf("pinned long: %d %s", r.Status, r.Body)
	}
}

func TestOverheadBalanceEstimate(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-ohbal"})
	buy := w.listing(listingSpec{Model: "m-ohbal", Seller: w.seller})
	w.buyerListing(buy, 22_000) // 22000 × 2 元/M = 0.044 元
	clean := w.listing(listingSpec{Model: "m-ohbal", Seller: w.seller})
	w.exec(`UPDATE listings SET overhead_in_tokens = 22000 WHERE id = $1`, clean.ID) // seller 挂牌的附加量不计入预估
	w.g.snaps.Invalidate()
	w.fe.add("m-ohbal", buy, "ok")
	w.fe.add("m-ohbal", clean, "ok")
	_, secret, _ := w.buyerKey(20_000, keySpec{}) // 0.02 元
	r := w.do("POST", "/v1/chat/completions", chatBody("m-ohbal@"+buy.Short, nil), bearer(secret))
	if r.Status != 402 || !strings.Contains(r.Body, "预估输入成本") {
		t.Fatalf("pinned buyer estimate: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-ohbal@"+clean.Short, nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("pinned seller: %d %s", r.Status, r.Body)
	}
	// 余额预检按全价上限（max × 输入价），不按期望值：中位数很小、缓存全命中也照样 402
	w.exec(`UPDATE listings SET overhead_min_tokens = 100, overhead_median_tokens = 100, overhead_cache_ppm = 1000000, overhead_cache_source = 2 WHERE id = $1`, buy.ID)
	w.g.snaps.Invalidate()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-ohbal@"+buy.Short, nil), bearer(secret)); r.Status != 402 {
		t.Fatalf("precheck must use full max: %d %s", r.Status, r.Body)
	}

	// 纯函数：只取候选里 buyer 挂牌的最大值
	p := &plan{prices: []*Listing{
		{PriceIn: 2_000_000, OverheadBearer: enum.OverheadSeller, OverheadIn: 50_000},
		{PriceIn: 2_000_000, OverheadBearer: enum.OverheadBuyer, OverheadIn: 22_000},
		{PriceIn: 3_000_000, OverheadBearer: enum.OverheadBuyer, OverheadIn: 1},
	}}
	if got := p.maxOverheadCost(); got != 44_000 {
		t.Fatalf("maxOverheadCost %d", got)
	}
	if got := (&plan{prices: []*Listing{{PriceIn: 2_000_000, OverheadBearer: enum.OverheadSeller, OverheadIn: 9}}}).maxOverheadCost(); got != 0 {
		t.Fatalf("seller only %d", got)
	}
}

// 路由偏好部分更新：只传一项时另一项不变；两项都不传 400；GET 带 allow_overhead 与纯净挂牌统计。
func TestRoutingPrefsAllowOverhead(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-p1"})
	w.listing(listingSpec{Model: "m-p1", Seller: w.seller, Official: true})
	w.model(modelSpec{Code: "m-p2"})
	b := w.listing(listingSpec{Model: "m-p2", Seller: w.seller})
	w.buyerListing(b, 3000)
	uid := w.user()
	w.wallet(uid, 1_000_000, 0)
	ck, csrf := w.session(uid)

	get := func() RoutingDTO {
		t.Helper()
		r := w.console("GET", "/api/console/buy/routing", nil, ck, "")
		var v RoutingDTO
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &v) != nil {
			t.Fatalf("get: %d %s", r.Status, r.Body)
		}
		return v
	}
	v := get()
	if v.AllowOverhead || v.ModelsWithClean != 1 || len(v.ModelsWithoutClean) != 1 || v.ModelsWithoutClean[0].ModelCode != "m-p2" {
		t.Fatalf("initial %+v", v)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{}, ck, csrf); r.Status != 400 {
		t.Fatalf("empty put: %d %s", r.Status, r.Body)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"allow_overhead": true}, ck, csrf); r.Status != 200 ||
		!strings.Contains(r.Body, `"allow_overhead":true`) || !strings.Contains(r.Body, `"route_source":"any"`) {
		t.Fatalf("put allow (no row yet): %d %s", r.Status, r.Body)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"route_source": "official_only"}, ck, csrf); r.Status != 200 {
		t.Fatalf("put route: %d %s", r.Status, r.Body)
	}
	if rs, ao, err := AccountRoutingPrefs(w.ctx, w.pool, uid); err != nil || rs != enum.RouteOfficialOnly || !ao {
		t.Fatalf("after route_source only: %d %v %v", rs, ao, err)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"allow_overhead": false}, ck, csrf); r.Status != 200 {
		t.Fatalf("put allow off: %d %s", r.Status, r.Body)
	}
	if rs, ao, _ := AccountRoutingPrefs(w.ctx, w.pool, uid); rs != enum.RouteOfficialOnly || ao {
		t.Fatalf("after allow_overhead only: %d %v", rs, ao)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"allow_overhead": "yes"}, ck, csrf); r.Status != 400 {
		t.Fatalf("bad allow: %d %s", r.Status, r.Body)
	}
	// authenticate 能读到账号偏好
	_, secret, _ := w.buyerKey(rich, keySpec{})
	c, e := w.g.authenticate(w.ctx, secret)
	if e != nil || c.AllowOverhead {
		t.Fatalf("auth default: %+v %v", c, e)
	}
	w.allowOverhead(c.UserID, true)
	if c, e := w.g.authenticate(w.ctx, secret); e != nil || !c.AllowOverhead {
		t.Fatalf("auth allow: %+v %v", c, e)
	}
}
