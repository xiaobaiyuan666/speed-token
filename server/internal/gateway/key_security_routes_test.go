package gateway

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// Key 级自定义路由、IP 白名单、单 Key 并发上限。

// doFrom 以指定的直连地址（RemoteAddr）发请求，模拟「直接打到业务层」或「经边界层 Nginx（内网地址）」。
func (f *fx) doFrom(remote, method, path string, body any, hdr map[string]string) resp {
	f.t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	if body == nil {
		req = httptest.NewRequest(method, path, nil)
	}
	req.RemoteAddr = remote
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return resp{Status: rec.Code, Header: rec.Header(), Body: rec.Body.String()}
}

func withHdr(base map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func (f *fx) setAllowlist(keyID int64, cidrs ...string) {
	f.t.Helper()
	ps, err := apikey.NormalizeAllowlist(cidrs)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE api_keys SET ip_allowlist = $2 WHERE id = $1`, keyID, ps)
}

func TestKeyIPAllowlist(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-ip", "ok")
	_, secret, kid := w.buyerKey(rich, keySpec{})
	w.setAllowlist(kid, "203.0.113.0/24", "2001:db8::/32", "198.51.100.7")
	h := bearer(secret)
	body := chatBody("m-ip", nil)
	ok := func(name string, r resp) {
		t.Helper()
		if r.Status != 200 {
			t.Fatalf("%s: want 200, got %d %s", name, r.Status, r.Body)
		}
	}
	deny := func(name string, r resp) {
		t.Helper()
		if r.Status != 403 || r.code() != "ip_not_allowed" {
			t.Fatalf("%s: want 403 ip_not_allowed, got %d %s", name, r.Status, r.Body)
		}
	}

	// 直连（公网地址直接打到业务层）：只看直连地址
	ok("direct v4 in cidr", w.doFrom("203.0.113.5:4000", "POST", "/v1/chat/completions", body, h))
	ok("direct single ip", w.doFrom("198.51.100.7:4000", "POST", "/v1/chat/completions", body, h))
	deny("direct single ip neighbour", w.doFrom("198.51.100.8:4000", "POST", "/v1/chat/completions", body, h))
	// 伪造：直连方不是可信代理时 X-Forwarded-For、X-Real-IP 都不认
	deny("spoofed XFF from public peer", w.doFrom("192.0.2.1:4000", "POST", "/v1/chat/completions", body,
		withHdr(h, "X-Forwarded-For", "203.0.113.5", "X-Real-IP", "203.0.113.5")))
	// 经边界层 Nginx（内网直连方）：认 Nginx 覆盖写入的 X-Real-IP
	ok("via nginx real ip", w.doFrom("10.0.0.2:5000", "POST", "/v1/chat/completions", body, withHdr(h, "X-Real-IP", "203.0.113.9")))
	// 经 Nginx 时客户端自带的 X-Forwarded-For 不起作用（Nginx 用 $remote_addr 覆盖；业务层也不读它）
	deny("via nginx, XFF ignored", w.doFrom("10.0.0.2:5000", "POST", "/v1/chat/completions", body,
		withHdr(h, "X-Real-IP", "192.0.2.1", "X-Forwarded-For", "203.0.113.9, 10.0.0.2")))
	deny("via nginx, only XFF", w.doFrom("10.0.0.2:5000", "POST", "/v1/chat/completions", body, withHdr(h, "X-Forwarded-For", "203.0.113.9")))
	// IPv6 与 CIDR
	ok("v6 in cidr", w.doFrom("[2001:db8:1::5]:443", "POST", "/v1/chat/completions", body, h))
	deny("v6 outside", w.doFrom("[2001:db9::5]:443", "POST", "/v1/chat/completions", body, h))
	ok("v6 via nginx", w.doFrom("127.0.0.1:5000", "POST", "/v1/chat/completions", body, withHdr(h, "X-Real-IP", "2001:db8:ffff::1")))
	// IPv4 映射的 IPv6 地址按 IPv4 判断
	ok("v4-mapped v6 peer", w.doFrom("[::ffff:203.0.113.77]:443", "POST", "/v1/chat/completions", body, h))
	// /v1/messages、/v1/models、count_tokens 同样受限；错误体按各自风格
	r := w.doFrom("192.0.2.1:1", "POST", "/v1/messages", msgBody("m-ip", nil), h)
	if r.Status != 403 || !strings.Contains(r.Body, `"type":"permission_error"`) || !strings.Contains(r.Body, `"code":"ip_not_allowed"`) {
		t.Fatalf("messages: %d %s", r.Status, r.Body)
	}
	deny("models", w.doFrom("192.0.2.1:1", "GET", "/v1/models", nil, h))
	ok("models allowed", w.doFrom("203.0.113.1:1", "GET", "/v1/models", nil, h))
	if r := w.doFrom("192.0.2.1:1", "POST", "/v1/messages/count_tokens", msgBody("m-ip", nil), h); r.Status != 403 {
		t.Fatalf("count_tokens: %d %s", r.Status, r.Body)
	}
	// 白名单外的来源看不到 Key 的其他状态（停用也先报 ip_not_allowed）
	w.exec(`UPDATE api_keys SET status = $2 WHERE id = $1`, kid, enum.KeyDisabled)
	deny("disabled key from outside", w.doFrom("192.0.2.1:1", "POST", "/v1/chat/completions", body, h))
	if r := w.doFrom("203.0.113.5:1", "POST", "/v1/chat/completions", body, h); r.Status != 401 {
		t.Fatalf("disabled key from inside: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE api_keys SET status = $2 WHERE id = $1`, kid, enum.KeyEnabled)

	// ST_TRUSTED_PROXIES 指定后只有这些网段的直连方能带 X-Real-IP，其他内网地址也不行
	httpx.SetTrustedProxies([]netip.Prefix{netip.MustParsePrefix("10.9.0.0/16")})
	t.Cleanup(func() { httpx.SetTrustedProxies(nil) })
	deny("untrusted private peer", w.doFrom("10.0.0.2:5000", "POST", "/v1/chat/completions", body, withHdr(h, "X-Real-IP", "203.0.113.9")))
	ok("trusted proxy", w.doFrom("10.9.3.4:5000", "POST", "/v1/chat/completions", body, withHdr(h, "X-Real-IP", "203.0.113.9")))
	httpx.SetTrustedProxies(nil)

	// 清空白名单 = 不限
	w.exec(`UPDATE api_keys SET ip_allowlist = NULL WHERE id = $1`, kid)
	ok("no allowlist", w.doFrom("192.0.2.1:1", "POST", "/v1/chat/completions", body, h))
}

func TestIPAllowedUnit(t *testing.T) {
	list, err := apikey.NormalizeAllowlist([]string{"10.1.2.3/8", "::ffff:192.0.2.9", "2001:db8::1/48", " 198.51.100.1 "})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.0.0/8", "192.0.2.9/32", "2001:db8::/48", "198.51.100.1/32"}
	for i, p := range list {
		if p.String() != want[i] {
			t.Fatalf("normalize #%d: %s want %s", i, p, want[i])
		}
	}
	cases := map[string]bool{"10.255.0.1": true, "11.0.0.1": false, "192.0.2.9": true, "::ffff:192.0.2.9": true, "192.0.2.10": false,
		"2001:db8:0:ffff::1": true, "2001:db8:1::1": false, "198.51.100.1": true, "": false, "not-an-ip": false, "fe80::1%eth0": false}
	for ip, want := range cases {
		if got := ipAllowed(list, ip); got != want {
			t.Errorf("ipAllowed(%q) = %v, want %v", ip, got, want)
		}
	}
	if !ipAllowed(nil, "") {
		t.Fatal("empty allowlist must allow")
	}
	for _, bad := range [][]string{{"0.0.0.0/0"}, {"::/0"}, {"300.1.1.1"}, {"10.0.0.0/33"}, {"fe80::1%eth0"}} {
		if _, err := apikey.NormalizeAllowlist(bad); err == nil {
			t.Fatalf("%v should be rejected", bad)
		}
	}
}

func TestKeyConcurrencyLimit(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-conc", "ok")
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE api_keys SET max_concurrency = 2 WHERE id = $1`, kid)
	keyConc := redisx.Key("gw", "keyconc:"+ids.Encode(kid))
	userConc := redisx.Key("gw", "inflight:"+ids.Encode(uid))
	t.Cleanup(func() { w.rdb.Del(w.ctx, keyConc, userConc) })

	// 已有 2 个在途：第 3 个 429，消息写明是 Key 并发上限
	seedSlots(w, keyConc, 2)
	r := w.do("POST", "/v1/chat/completions", chatBody("m-conc", nil), bearer(secret))
	if r.Status != 429 || r.code() != "rate_limit_exceeded" || !strings.Contains(r.Body, "并发上限") || r.Header.Get("Retry-After") == "" {
		t.Fatalf("over key limit: %d %s", r.Status, r.Body)
	}
	if v, _ := w.rdb.ZCard(w.ctx, keyConc).Result(); v != 2 {
		t.Fatalf("rejected request must roll back its slot: %d", v)
	}
	// 1 个在途：放行，结束后释放
	seedSlots(w, keyConc, 1)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-conc", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("under key limit: %d %s", r.Status, r.Body)
	}
	if v, _ := w.rdb.ZCard(w.ctx, keyConc).Result(); v != 1 {
		t.Fatalf("slot not released: %d", v)
	}
	// Key 上限宽松、账号级余额并发已满：仍然 429（两者都要过，取更严）
	w.rdb.Del(w.ctx, keyConc)
	seedSlots(w, userConc, 1000)
	r = w.do("POST", "/v1/chat/completions", chatBody("m-conc", nil), bearer(secret))
	if r.Status != 429 || !strings.Contains(r.Body, "余额偏低") {
		t.Fatalf("account limit still applies: %d %s", r.Status, r.Body)
	}
	if v, _ := w.rdb.ZCard(w.ctx, keyConc).Result(); v != 0 {
		t.Fatalf("key slot must be released when the account limit rejects: %d", v)
	}
	w.rdb.Del(w.ctx, userConc)
	// 不设上限：不使用 Key 计数
	w.exec(`UPDATE api_keys SET max_concurrency = NULL WHERE id = $1`, kid)
	seedSlots(w, keyConc, 999)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-conc", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("no key limit: %d %s", r.Status, r.Body)
	}
}

// ---- 自定义路由 ----

type rt struct {
	l    testListing
	prio int
	wt   int
}

func (f *fx) setRoutes(keyID int64, model, fallback string, targets ...rt) {
	f.t.Helper()
	m := apikey.RouteModel{Model: model, Fallback: fallback}
	for _, t := range targets {
		m.Targets = append(m.Targets, apikey.RouteTarget{ListingID: t.l.ID, Priority: t.prio, Weight: t.wt})
	}
	b, _ := json.Marshal([]apikey.RouteModel{m})
	f.exec(`UPDATE api_keys SET custom_routes = $2::jsonb WHERE id = $1`, keyID, string(b))
}

func (fe *fakeEngine) models() []string {
	var out []string
	for _, r := range fe.requests() {
		out = append(out, r.Model)
	}
	return out
}

func (fe *fakeEngine) reset() { fe.mu.Lock(); fe.reqs = nil; fe.mu.Unlock() }

func TestCustomRoutePriorityFallback(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-cr"})
	a := w.listing(listingSpec{Model: "m-cr", Seller: w.seller})
	b := w.listing(listingSpec{Model: "m-cr", Seller: w.user()})
	c := w.listing(listingSpec{Model: "m-cr", Seller: w.user(), Weight: 1000}) // 不在自定义路由里、平台权重最高
	w.fe.add("m-cr", a, "e500")
	w.fe.add("m-cr", b, "ok")
	w.fe.add("m-cr", c, "ok")
	_, secret, kid := w.buyerKey(rich, keySpec{})

	// 优先级 1 的 a 失败 → 降到优先级 2 的 b；不碰不在路由里的 c
	w.setRoutes(kid, "m-cr", "none", rt{a, 1, 100}, rt{b, 2, 100})
	w.fe.reset()
	r := w.do("POST", "/v1/chat/completions", chatBody("m-cr", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != b.Short {
		t.Fatalf("priority fallback: %d %s listing=%s", r.Status, r.Body, r.Header.Get("X-ST-Listing"))
	}
	if got := w.fe.models(); len(got) != 2 || got[0] != a.Ext || got[1] != b.Ext {
		t.Fatalf("engine calls: %v", got)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 2 || num(ms[0]["listing_id"]) != a.ID || ms[0]["restricted"] != true || num(ms[1]["listing_id"]) != b.ID {
		t.Fatalf("meters: %v", ms)
	}

	// 只配 a（会失败）、fallback = none：不回落，返回上游错误
	w.setRoutes(kid, "m-cr", "none", rt{a, 1, 100})
	w.fe.reset()
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cr", nil), bearer(secret))
	if r.Status != 502 || r.code() != "upstream_error" || len(w.fe.models()) != 1 {
		t.Fatalf("fallback none: %d %s calls=%v", r.Status, r.Body, w.fe.models())
	}
	// fallback = smart：自定义的都失败后改走一次平台智能路由（排除试过的 a）
	w.setRoutes(kid, "m-cr", "smart", rt{a, 1, 100})
	w.fe.reset()
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cr", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") == a.Short {
		t.Fatalf("fallback smart: %d %s", r.Status, r.Body)
	}
	if got := w.fe.models(); len(got) != 2 || got[0] != a.Ext || got[1] == a.Ext {
		t.Fatalf("fallback smart calls: %v", got)
	}

	// 「模型@短码」优先于自定义路由
	w.setRoutes(kid, "m-cr", "none", rt{b, 1, 100})
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cr@"+c.Short, nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != c.Short {
		t.Fatalf("pinned overrides custom: %d %s", r.Status, r.Body)
	}
	// 指定的挂牌失败 + X-ST-Fallback: smart：回落到这把 Key 的默认选路 = 自定义路由（b），不是平台智能路由
	w.fe.reset()
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cr@"+a.Short, nil), withHdr(bearer(secret), "X-ST-Fallback", "smart"))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != b.Short {
		t.Fatalf("pinned fallback -> custom: %d %s listing=%s", r.Status, r.Body, r.Header.Get("X-ST-Listing"))
	}

	// 挂牌暂停（含卖家等级「暂停」时挂牌被暂停）：网关快照里没有，自动跳过
	w.setRoutes(kid, "m-cr", "none", rt{b, 1, 100})
	w.exec(`UPDATE listings SET status = $2, pause_reason = 'seller' WHERE id = $1`, b.ID, enum.ListingPaused)
	w.g.snaps.Invalidate()
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cr", nil), bearer(secret))
	if r.Status != 503 || r.code() != "no_available_channel" || !strings.Contains(r.Body, "自定义路由") {
		t.Fatalf("paused + none: %d %s", r.Status, r.Body)
	}
	w.setRoutes(kid, "m-cr", "smart", rt{b, 1, 100})
	w.fe.mu.Lock()
	w.fe.behavior[a.Ext] = "ok" // 回落后是整组交给引擎（假引擎组名请求取第一个挂牌）
	w.fe.mu.Unlock()
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cr", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") == b.Short {
		t.Fatalf("paused + smart: %d %s", r.Status, r.Body)
	}
	// 别的模型没配置：照常平台智能路由
	w.simpleModel("m-other", "ok")
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-other", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("other model: %d %s", r.Status, r.Body)
	}
}

func TestCustomRouteWeights(t *testing.T) {
	w := newWorld(t)
	w.g.NoCacheAffinity = true // 本测试看分流 / 组内选路，同一请求体会被缓存亲和粘住
	w.model(modelSpec{Code: "m-wt"})
	d := w.listing(listingSpec{Model: "m-wt", Seller: w.user(), Weight: 1})
	e := w.listing(listingSpec{Model: "m-wt", Seller: w.user(), Weight: 1000})
	z := w.listing(listingSpec{Model: "m-wt", Seller: w.user()}) // 优先级 2：前面成功时不会用到
	for _, l := range []testListing{d, e, z} {
		w.fe.add("m-wt", l, "ok")
	}
	_, secret, kid := w.buyerKey(rich, keySpec{})
	w.setRoutes(kid, "m-wt", "none", rt{d, 1, 80}, rt{e, 1, 20}, rt{z, 2, 100})
	hits := map[string]int{}
	const n = 120
	for i := 0; i < n; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-wt", nil), bearer(secret))
		if r.Status != 200 {
			t.Fatalf("#%d: %d %s", i, r.Status, r.Body)
		}
		hits[r.Header.Get("X-ST-Listing")]++
	}
	// 买家权重 80 : 20（不看平台权重 1 : 1000）；二项分布 3σ ≈ 13
	if hits[z.Short] != 0 || hits[d.Short] < 80 || hits[d.Short] > 112 {
		t.Fatalf("weights: %v (d=%s e=%s z=%s)", hits, d.Short, e.Short, z.Short)
	}
}

func TestPlanPickCustomDistribution(t *testing.T) {
	l1, l2, l3 := &Listing{ID: 1, Tier: 1, Weight: 1}, &Listing{ID: 2, Tier: 1, Weight: 1}, &Listing{ID: 3, Tier: 1, Weight: 1000}
	p := &plan{custom: true, cands: []*Listing{l1, l2, l3}, tried: map[int64]bool{},
		prio: map[int64]int{1: 1, 2: 1, 3: 2}, wt: map[int64]int{1: 75, 2: 25, 3: 100}}
	cnt := map[int64]int{}
	const n = 40000
	for i := 0; i < n; i++ {
		cnt[p.pick().ID]++
	}
	if cnt[3] != 0 || math.Abs(float64(cnt[1])/n-0.75) > 0.02 {
		t.Fatalf("distribution: %v", cnt)
	}
	// 同优先级都试过之后才降到优先级 2
	p.tried[1] = true
	if got := p.pick(); got.ID != 2 {
		t.Fatalf("same priority first: %d", got.ID)
	}
	p.tried[2] = true
	if got := p.pick(); got.ID != 3 {
		t.Fatalf("then next priority: %d", got.ID)
	}
	p.tried[3] = true
	if p.pick() != nil {
		t.Fatal("exhausted")
	}
	if pr := p.primary(); pr.ID != 1 {
		t.Fatalf("primary: %d", pr.ID)
	}
	// 非自定义方案仍按 route_tier 与平台权重
	q := &plan{cands: []*Listing{l1, l3}, tried: map[int64]bool{}}
	if pr := q.primary(); pr.ID != 3 {
		t.Fatalf("smart primary: %d", pr.ID)
	}
}

// 与 self_only、只用官方直连、自买拦截、赠送余额的组合：冲突的挂牌跳过，规则不因为自定义而放宽。
func TestCustomRouteWithPreferences(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-mix"})
	platform := w.user()
	market := w.listing(listingSpec{Model: "m-mix", Seller: w.seller})
	self := w.listing(listingSpec{Model: "m-mix", Seller: platform, SelfOp: true})
	official := w.listing(listingSpec{Model: "m-mix", Seller: w.user(), Official: true})
	for _, l := range []testListing{market, self, official} {
		w.fe.add("m-mix", l, "ok")
	}

	// self_only：自定义里的市场挂牌跳过，只用自营
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	w.setRoutes(kid, "m-mix", "none", rt{market, 1, 100}, rt{self, 2, 100})
	w.exec(`INSERT INTO routing_prefs (user_id, route_source, self_only) VALUES ($1, $2, true)`, uid, enum.RouteAny)
	for i := 0; i < 4; i++ {
		if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(secret)); r.Status != 200 || r.Header.Get("X-ST-Listing") != self.Short {
			t.Fatalf("self_only + custom: %d %s", r.Status, r.Body)
		}
	}
	// 只配了市场挂牌、fallback = none：503（不会因为自定义绕过 self_only）
	w.setRoutes(kid, "m-mix", "none", rt{market, 1, 100})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(secret)); r.Status != 503 || !strings.Contains(r.Body, "自定义路由") {
		t.Fatalf("self_only + market only: %d %s", r.Status, r.Body)
	}
	// fallback = smart：回落智能路由，智能路由同样只在自营里选
	w.setRoutes(kid, "m-mix", "smart", rt{market, 1, 100})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(secret)); r.Status != 200 || r.Header.Get("X-ST-Listing") != self.Short {
		t.Fatalf("self_only + smart fallback: %d %s", r.Status, r.Body)
	}

	// 只用官方直连（Key 级或请求头）：中转挂牌跳过
	_, s2, k2 := w.buyerKey(rich, keySpec{Official: true})
	w.setRoutes(k2, "m-mix", "none", rt{market, 1, 100}, rt{official, 2, 1})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(s2)); r.Status != 200 || r.Header.Get("X-ST-Listing") != official.Short {
		t.Fatalf("official_only + custom: %d %s", r.Status, r.Body)
	}
	_, s3, k3 := w.buyerKey(rich, keySpec{})
	w.setRoutes(k3, "m-mix", "none", rt{market, 1, 100}, rt{official, 2, 1})
	r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), withHdr(bearer(s3), "X-ST-Route", "official-only"))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != official.Short {
		t.Fatalf("X-ST-Route + custom: %d %s", r.Status, r.Body)
	}

	// 不能买自己的挂牌：即使绕过 apikey 校验写进了配置，网关也跳过（卖家本人；平台采购挂牌的供应商本人同样）
	sellerKey, sk := w.key(w.seller, keySpec{})
	w.wallet(w.seller, rich, 0)
	w.fe.allowKey(w.engineKey(w.seller))
	w.setRoutes(sk, "m-mix", "none", rt{market, 1, 100})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(sellerKey)); r.Status != 503 {
		t.Fatalf("own listing in custom route: %d %s", r.Status, r.Body)
	}
	supplier := w.user()
	po := w.listing(listingSpec{Model: "m-mix", Seller: platform, SelfOp: true, AssetOwner: supplier})
	w.fe.add("m-mix", po, "ok")
	w.wallet(supplier, rich, 0)
	w.fe.allowKey(w.engineKey(supplier))
	supKey, supKID := w.key(supplier, keySpec{})
	w.setRoutes(supKID, "m-mix", "smart", rt{po, 1, 100})
	for i := 0; i < 4; i++ {
		if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(supKey)); r.Status != 200 || r.Header.Get("X-ST-Listing") == po.Short {
			t.Fatalf("supplier must not buy own procurement listing: %d %s", r.Status, r.Header.Get("X-ST-Listing"))
		}
	}

	// 只剩赠送余额：第三方挂牌跳过，只用自营
	gu := w.user()
	w.wallet(gu, 0, rich)
	w.fe.allowKey(w.engineKey(gu))
	gs, gk := w.key(gu, keySpec{})
	w.setRoutes(gk, "m-mix", "none", rt{market, 1, 100}, rt{self, 3, 100})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(gs)); r.Status != 200 || r.Header.Get("X-ST-Listing") != self.Short {
		t.Fatalf("gift + custom: %d %s", r.Status, r.Body)
	}

	// 拦截名单里的挂牌跳过
	w.exec(`INSERT INTO gateway_blocklist (id, scope, scope_id, reason) VALUES ($1, $2, $3, 'test')`, ids.New(), enum.BlockListing, official.ID)
	w.g.snaps.Invalidate()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-mix", nil), bearer(s2)); r.Status != 503 {
		t.Fatalf("blocked listing in custom route: %d %s", r.Status, r.Body)
	}
}
