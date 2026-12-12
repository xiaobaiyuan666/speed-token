package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// 数据库 + Redis + 假引擎的网关测试。

const rich = 100_000_000 // 100 元

type world struct {
	*fx
	fe     *fakeEngine
	seller int64
}

func newWorld(t *testing.T) *world {
	fe := newFakeEngine(t)
	f := newFx(t, fe.srv.URL)
	return &world{fx: f, fe: fe, seller: f.user()}
}

// buyerKey 建买家并登记引擎 Key。
func (w *world) buyerKey(cash int64, ks keySpec) (int64, string, int64) {
	uid, secret, kid, ek := w.buyer(cash, ks)
	w.fe.allowKey(ek)
	return uid, secret, kid
}

func (w *world) simpleModel(code string, behavior string) testListing {
	w.model(modelSpec{Code: code, MaxOutput: 4096})
	l := w.listing(listingSpec{Model: code, Seller: w.seller})
	w.fe.add(code, l, behavior)
	return l
}

func TestAuthFailures(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-auth", "ok")
	past := time.Now().Add(-time.Hour)
	_, good, _ := w.buyerKey(rich, keySpec{})
	_, disabled, _ := w.buyerKey(rich, keySpec{Status: enum.KeyDisabled})
	_, deleted, _ := w.buyerKey(rich, keySpec{Status: enum.KeyDeleted})
	_, expired, _ := w.buyerKey(rich, keySpec{ExpiresAt: &past})
	bu, banned, _ := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE users SET status = $2 WHERE id = $1`, bu, enum.UserDisabled)
	_, blockedKey, bkid := w.buyerKey(rich, keySpec{})
	w.exec(`INSERT INTO gateway_blocklist (id, scope, scope_id, reason) VALUES ($1, $2, $3, 't')`, ids.New(), enum.BlockKey, bkid)
	bu2, blockedUser, _ := w.buyerKey(rich, keySpec{})
	w.exec(`INSERT INTO gateway_blocklist (id, scope, scope_id, reason) VALUES ($1, $2, $3, 't')`, ids.New(), enum.BlockUser, bu2)

	body := chatBody("m-auth", nil)
	for name, hdr := range map[string]map[string]string{
		"missing":      nil,
		"garbage":      bearer("sk-st-nope"),
		"wrong-prefix": bearer("sk-abc"),
		"disabled":     bearer(disabled),
		"deleted":      bearer(deleted),
		"expired":      bearer(expired),
		"user-off":     bearer(banned),
		"blocked-key":  bearer(blockedKey),
		"blocked-user": bearer(blockedUser),
		"xapikey-chat": {"x-api-key": good}, // chat 不接受 x-api-key
	} {
		r := w.do("POST", "/v1/chat/completions", body, hdr)
		if r.Status != 401 || r.code() != "invalid_api_key" || r.Header.Get("X-ST-Request-Id") == "" {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
	}
	if n := len(w.fe.requests()); n != 0 {
		t.Fatalf("engine must not be called, got %d", n)
	}
	// messages 接受 x-api-key；Anthropic 风格错误体
	r := w.do("POST", "/v1/messages", msgBody("m-auth", nil), map[string]string{"x-api-key": "sk-st-bad"})
	var an struct {
		Type  string `json:"type"`
		Error struct{ Type, Code string }
	}
	_ = json.Unmarshal([]byte(r.Body), &an)
	if r.Status != 401 || an.Type != "error" || an.Error.Code != "invalid_api_key" || an.Error.Type != "authentication_error" {
		t.Fatalf("anthropic 401: %d %s", r.Status, r.Body)
	}
	r = w.do("POST", "/v1/messages", msgBody("m-auth", nil), map[string]string{"x-api-key": good})
	if r.Status != 200 {
		t.Fatalf("x-api-key on messages: %d %s", r.Status, r.Body)
	}
	// Authorization 与 x-api-key 不一致时以 Authorization 为准
	r = w.do("POST", "/v1/messages", msgBody("m-auth", nil), map[string]string{"x-api-key": good, "Authorization": "Bearer " + disabled})
	if r.Status != 401 {
		t.Fatalf("authorization precedence: %d", r.Status)
	}
	if w.fe.last().Header.Get("x-api-key") != "" {
		t.Fatal("x-api-key must not be forwarded")
	}
}

func TestChatHappyPathHeadersBodyAndMeter(t *testing.T) {
	w := newWorld(t)
	l := w.simpleModel("m-ok", "ok")
	w.exec(`UPDATE models_catalog SET aliases = '{m-ok-20250101}' WHERE model_code = 'm-ok'`)
	w.g.snaps.Invalidate()
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	hdr := bearer(secret)
	hdr["x-litellm-call-id"] = "req_forged"
	hdr["x-litellm-tags"] = "x"
	hdr["X-Forwarded-For"] = "1.2.3.4"
	hdr["X-ST-Route"] = "any"
	r := w.do("POST", "/v1/chat/completions?beta=true", chatBody("m-ok-20250101", map[string]any{
		"metadata": map[string]any{"user_id": "u"}, "api_base": "http://evil", "user": "me", "seed": json.RawMessage("98765432109876543210")}), hdr)
	if r.Status != 200 {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	rid := r.Header.Get("X-ST-Request-Id")
	if !strings.HasPrefix(rid, "req_") || r.Header.Get("X-ST-Listing") != l.Short || r.Header.Get("X-ST-Source") != "relay" {
		t.Fatalf("headers: %v", r.Header)
	}
	for k := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-litellm") || lk == "server" || lk == "x-upstream-host" {
			t.Fatalf("header leaked: %s", k)
		}
	}
	if !strings.Contains(r.Body, "98765432109876543210") {
		t.Fatalf("big int altered: %s", r.Body)
	}
	fr := w.fe.last()
	if fr.Header.Get("x-litellm-call-id") != rid || fr.Header.Get("x-litellm-tags") != "" || fr.Header.Get("X-Forwarded-For") != "" ||
		fr.Header.Get("X-ST-Route") != "" || fr.Model != "m-ok" {
		t.Fatalf("forwarded headers/model wrong: model=%s %v", fr.Model, fr.Header)
	}
	for _, k := range []string{"metadata", "api_base", "user", "num_retries"} {
		if _, ok := fr.Body[k]; ok {
			t.Fatalf("body key %s forwarded", k)
		}
	}
	if string(fr.Body["seed"]) != "98765432109876543210" {
		t.Fatalf("seed: %s", fr.Body["seed"])
	}
	ms := w.meters(rid)
	if len(ms) != 1 {
		t.Fatalf("meters %d", len(ms))
	}
	m := ms[0]
	if num(m["listing_id"]) != l.ID || num(m["user_id"]) != uid || num(m["api_key_id"]) != kid || m["usage_seen"] != true ||
		num(m["upstream_in"]) != 10 || num(m["upstream_cache_read"]) != 2 || num(m["upstream_out"]) != 20 || num(m["in_count"]) <= 0 ||
		num(m["out_count"]) <= 0 || m["engine_cost_raw"] != "0.000123" || m["content_forwarded"] != true || num(m["status_code"]) != 200 ||
		m["restricted"] != false || m["pinned"] != false || num(m["call_type"]) != int64(enum.CallChat) || m["model_code"] != "m-ok" {
		t.Fatalf("meter: %+v", m)
	}
	var last *time.Time
	_ = w.pool.QueryRow(w.ctx, `SELECT last_used_at FROM api_keys WHERE id = $1`, kid).Scan(&last)
	for i := 0; i < 20 && last == nil; i++ {
		time.Sleep(50 * time.Millisecond)
		_ = w.pool.QueryRow(w.ctx, `SELECT last_used_at FROM api_keys WHERE id = $1`, kid).Scan(&last)
	}
	if last == nil {
		t.Fatal("last_used_at not touched")
	}
	// 调用 IP 信号（identity_signals kind 5，只存 HMAC）
	var sig int
	for i := 0; i < 20 && sig == 0; i++ {
		_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind = $2`, uid, enum.SignalCallIP).Scan(&sig)
		time.Sleep(50 * time.Millisecond)
	}
	if sig != 1 {
		t.Fatalf("call ip signal: %d", sig)
	}
}

func TestModelResolutionErrors(t *testing.T) {
	w := newWorld(t)
	l := w.simpleModel("m-a", "ok")
	w.simpleModel("m-b", "ok")
	paused := w.listing(listingSpec{Model: "m-a", Seller: w.seller, Status: enum.ListingPaused})
	uid, secret, _ := w.buyerKey(rich, keySpec{Scope: []string{"m-a"}})
	own := w.listing(listingSpec{Model: "m-a", Seller: uid})
	w.fe.add("m-a", own, "ok")
	cases := []struct {
		model  string
		status int
		code   string
	}{
		{"nope", 404, "model_not_found"},
		{"__verify__/" + l.Ext, 404, "model_not_found"},
		{l.Ext, 404, "model_not_found"},
		{"m-a@zzzzzz", 404, "model_not_found"},
		{"m-a@BAD", 404, "model_not_found"},
		{"m-b@" + l.Short, 404, "model_not_found"},      // 短码属于别的模型
		{"m-a@" + paused.Short, 404, "model_not_found"}, // 未上架
		{"m-b", 403, "model_not_allowed"},
		{"m-a@" + own.Short, 403, "self_listing_not_allowed"},
	}
	for _, c := range cases {
		r := w.do("POST", "/v1/chat/completions", chatBody(c.model, nil), bearer(secret))
		if r.Status != c.status || r.code() != c.code {
			t.Fatalf("%s: %d %s", c.model, r.Status, r.Body)
		}
	}
	r := w.do("POST", "/v1/chat/completions", `{"messages":[]}`, bearer(secret))
	if r.Status != 400 || r.code() != "invalid_request" {
		t.Fatalf("missing model %d", r.Status)
	}
	r = w.do("POST", "/v1/chat/completions", `[1,2]`, bearer(secret))
	if r.Status != 400 {
		t.Fatalf("non-object %d", r.Status)
	}
	r = w.do("POST", "/v1/chat/completions", chatBody("m-a", map[string]any{"max_tokens": 5000}), bearer(secret))
	if r.Status != 400 || !strings.Contains(r.Body, "4096") {
		t.Fatalf("max_tokens over model limit %d %s", r.Status, r.Body)
	}
	r = w.do("POST", "/v1/messages", map[string]any{"model": "m-a", "messages": []any{}}, bearer(secret))
	if r.Status != 400 || !strings.Contains(r.Body, "max_tokens") {
		t.Fatalf("messages without max_tokens %d %s", r.Status, r.Body)
	}
	big := `{"model":"m-a","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}]}`
	r = w.do("POST", "/v1/chat/completions", big, bearer(secret))
	if r.Status != 413 || r.code() != "request_too_large" {
		t.Fatalf("too large %d", r.Status)
	}
	if n := len(w.fe.requests()); n != 0 {
		t.Fatalf("engine called %d times", n)
	}
	// 拦截之后也写了用量记录（未计费）
	rid := r.Header.Get("X-ST-Request-Id")
	if ms := w.meters(rid); len(ms) != 1 || ms[0]["error_code"] != "request_too_large" || ms[0]["content_forwarded"] != false {
		t.Fatalf("reject meter: %+v", ms)
	}
}

func TestSelfListingExcludedAndRestrictedPick(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-self"})
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	own := w.listing(listingSpec{Model: "m-self", Seller: uid, Weight: 1000})
	other := w.listing(listingSpec{Model: "m-self", Seller: w.seller, Weight: 1})
	w.fe.add("m-self", own, "ok")
	w.fe.add("m-self", other, "ok")
	for i := 0; i < 5; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-self", nil), bearer(secret))
		if r.Status != 200 || r.Header.Get("X-ST-Listing") != other.Short {
			t.Fatalf("%d %s %v", r.Status, r.Body, r.Header)
		}
		fr := w.fe.last()
		if fr.Model != other.Ext || string(fr.Body["num_retries"]) != "0" {
			t.Fatalf("restricted body: model=%s retries=%s", fr.Model, fr.Body["num_retries"])
		}
	}
	rid := w.do("POST", "/v1/chat/completions", chatBody("m-self", nil), bearer(secret)).Header.Get("X-ST-Request-Id")
	if ms := w.meters(rid); len(ms) != 1 || ms[0]["restricted"] != true {
		t.Fatalf("meter restricted: %+v", ms)
	}
	// 只有本人挂牌：503 no_available_channel
	w.model(modelSpec{Code: "m-only-self"})
	w.fe.add("m-only-self", w.listing(listingSpec{Model: "m-only-self", Seller: uid}), "ok")
	r := w.do("POST", "/v1/chat/completions", chatBody("m-only-self", nil), bearer(secret))
	if r.Status != 503 || r.code() != "no_available_channel" || !strings.Contains(r.Body, "本人") {
		t.Fatalf("only self: %d %s", r.Status, r.Body)
	}
	// 被拦截的挂牌不参与；全部被拦截 503
	w.model(modelSpec{Code: "m-blk"})
	w.listing(listingSpec{Model: "m-blk", Seller: w.seller, Blocked: true})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-blk", nil), bearer(secret)); r.Status != 503 {
		t.Fatalf("all blocked: %d", r.Status)
	}
	// 没有在售挂牌
	w.model(modelSpec{Code: "m-empty"})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-empty", nil), bearer(secret)); r.Status != 503 || r.code() != "no_available_channel" {
		t.Fatalf("empty: %d", r.Status)
	}
}

func TestOfficialOnly(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-off"})
	relay := w.listing(listingSpec{Model: "m-off", Seller: w.seller})
	off := w.listing(listingSpec{Model: "m-off", Seller: w.seller, Official: true})
	w.fe.add("m-off", relay, "ok")
	w.fe.add("m-off", off, "ok")
	w.model(modelSpec{Code: "m-relay"})
	relay2 := w.listing(listingSpec{Model: "m-relay", Seller: w.seller})
	w.fe.add("m-relay", relay2, "ok")

	uid, secret, _ := w.buyerKey(rich, keySpec{})
	_, keyOff, _ := w.buyerKey(rich, keySpec{Official: true})
	// 请求头
	hdr := bearer(secret)
	hdr["X-ST-Route"] = "official-only"
	r := w.do("POST", "/v1/chat/completions", chatBody("m-off", nil), hdr)
	if r.Status != 200 || r.Header.Get("X-ST-Source") != "official" || w.fe.last().Model != off.Ext {
		t.Fatalf("header official: %d %v", r.Status, r.Header)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-relay", nil), hdr); r.Status != 503 || r.code() != "no_official_listing" {
		t.Fatalf("no official: %d %s", r.Status, r.Body)
	}
	// Key 级
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-off@"+relay.Short, nil), bearer(keyOff)); r.Status != 403 || r.code() != "route_preference_conflict" {
		t.Fatalf("key pref conflict: %d %s", r.Status, r.Body)
	}
	// Key 级设置的报错指向编辑这把 Key，不指向路由配置
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-relay", nil), bearer(keyOff)); r.Status != 503 || r.code() != "no_official_listing" ||
		!strings.Contains(r.Body, `"help":"/buy/keys?edit=key_`) {
		t.Fatalf("key no official: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-off@"+off.Short, nil), bearer(keyOff)); r.Status != 200 {
		t.Fatalf("pinned official ok: %d", r.Status)
	}
	// 账号级
	w.exec(`INSERT INTO routing_prefs (user_id, route_source) VALUES ($1, $2)`, uid, enum.RouteOfficialOnly)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-relay", nil), bearer(secret)); r.Status != 503 || r.code() != "no_official_listing" {
		t.Fatalf("account pref: %d", r.Status)
	}
}

func TestBalanceChecks(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-bal", "ok")
	_, zero, _ := w.buyerKey(0, keySpec{})
	r := w.do("POST", "/v1/chat/completions", chatBody("m-bal", nil), bearer(zero))
	if r.Status != 402 || r.code() != "insufficient_balance" {
		t.Fatalf("zero: %d %s", r.Status, r.Body)
	}
	r = w.do("POST", "/v1/messages", msgBody("m-bal", nil), bearer(zero))
	if r.Status != 402 || !strings.Contains(r.Body, `"billing_error"`) {
		t.Fatalf("zero messages: %d %s", r.Status, r.Body)
	}
	_, debt, _ := w.buyerKey(-5, keySpec{})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-bal", nil), bearer(debt)); r.Status != 402 {
		t.Fatalf("debt: %d", r.Status)
	}
	// 输入预估成本 > 可用余额
	_, tiny, _ := w.buyerKey(10_000, keySpec{}) // 0.01 元 = min_balance
	long := strings.Repeat("hello world ", 3000)
	r = w.do("POST", "/v1/chat/completions", map[string]any{"model": "m-bal", "messages": []map[string]any{{"role": "user", "content": long}}}, bearer(tiny))
	if r.Status != 402 || !strings.Contains(r.Body, "预估输入成本") {
		t.Fatalf("input estimate: %d %s", r.Status, r.Body)
	}
	if n := len(w.fe.requests()); n != 0 {
		t.Fatalf("engine called %d", n)
	}
}

func TestGiftOnlyRestrictsToSelfOperated(t *testing.T) {
	w := newWorld(t)
	platform := w.user()
	w.model(modelSpec{Code: "m-gift"})
	third := w.listing(listingSpec{Model: "m-gift", Seller: w.seller})
	self := w.listing(listingSpec{Model: "m-gift", Seller: platform, SelfOp: true})
	w.fe.add("m-gift", third, "ok")
	w.fe.add("m-gift", self, "ok")
	w.simpleModel("m-nogift", "ok")

	uid, secret, _ := w.buyerKey(0, keySpec{})
	w.wallet(uid, 0, 5_000_000)
	r := w.do("POST", "/v1/chat/completions", chatBody("m-gift", nil), bearer(secret))
	if r.Status != 200 || w.fe.last().Model != self.Ext {
		t.Fatalf("gift → self op: %d %s model=%s", r.Status, r.Body, w.fe.last().Model)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-gift@"+third.Short, nil), bearer(secret)); r.Status != 402 || r.code() != "gift_not_applicable" {
		t.Fatalf("gift pinned third: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-nogift", nil), bearer(secret)); r.Status != 402 || r.code() != "gift_not_applicable" {
		t.Fatalf("gift no self op: %d %s", r.Status, r.Body)
	}
}

func TestKeyQuotaAndConcurrency(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-q", "ok")
	lim := int64(1000)
	_, used, _ := w.buyerKey(rich, keySpec{QuotaLimit: &lim, QuotaUsed: 1000})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-q", nil), bearer(used)); r.Status != 403 || r.code() != "key_quota_exceeded" {
		t.Fatalf("quota: %d %s", r.Status, r.Body)
	}
	zero := int64(0)
	_, z, _ := w.buyerKey(rich, keySpec{QuotaLimit: &zero})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-q", nil), bearer(z)); r.Status != 403 {
		t.Fatalf("zero quota: %d", r.Status)
	}
	// 在途预占计入
	big := int64(1_000_000)
	_, inflight, kid := w.buyerKey(rich, keySpec{QuotaLimit: &big, QuotaUsed: 500_000})
	w.rdb.Set(w.ctx, redisx.Key("gw", "keyres:"+ids.Encode(kid)), 600_000, time.Minute)
	t.Cleanup(func() { w.rdb.Del(context.Background(), redisx.Key("gw", "keyres:"+ids.Encode(kid))) })
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-q", nil), bearer(inflight)); r.Status != 403 {
		t.Fatalf("inflight quota: %d", r.Status)
	}
	// 余额并发：可用余额只够 1 个并发，已有 1 个在途 → 429
	w.exec(`UPDATE models_catalog SET low_balance_threshold = 1000000 WHERE model_code = 'm-q'`)
	w.g.snaps.Invalidate()
	uid, conc, _ := w.buyerKey(1_500_000, keySpec{})
	ik := redisx.Key("gw", "inflight:"+ids.Encode(uid))
	seedSlots(w, ik, 1)
	t.Cleanup(func() { w.rdb.Del(context.Background(), ik) })
	r := w.do("POST", "/v1/chat/completions", chatBody("m-q", map[string]any{"max_tokens": 10}), bearer(conc))
	if r.Status != 429 || r.code() != "rate_limit_exceeded" || !strings.Contains(r.Body, "并发") || r.Header.Get("Retry-After") == "" {
		t.Fatalf("concurrency: %d %s", r.Status, r.Body)
	}
	w.rdb.Del(w.ctx, ik)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-q", map[string]any{"max_tokens": 10}), bearer(conc)); r.Status != 200 {
		t.Fatalf("after release: %d %s", r.Status, r.Body)
	}
	if v, _ := w.rdb.ZCard(w.ctx, ik).Result(); v != 0 {
		t.Fatalf("inflight not released: %d", v)
	}
}

func TestLowBalanceCapsMaxTokens(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-cap", MaxOutput: 8192, LowBalance: 50_000_000})
	l := w.listing(listingSpec{Model: "m-cap", Seller: w.seller, PriceOut: 10_000_000}) // 10 元 / 百万
	w.fe.add("m-cap", l, "ok")
	_, secret, _ := w.buyerKey(20_000, keySpec{}) // 0.02 元 → 2000 token
	r := w.do("POST", "/v1/chat/completions", chatBody("m-cap", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Max-Tokens-Capped") != "2000" || string(w.fe.last().Body["max_tokens"]) != "2000" {
		t.Fatalf("cap: %d %v %s", r.Status, r.Header, w.fe.last().Body["max_tokens"])
	}
	// 买家自己传了上限的不改
	r = w.do("POST", "/v1/chat/completions", chatBody("m-cap", map[string]any{"max_tokens": 100}), bearer(secret))
	if r.Header.Get("X-ST-Max-Tokens-Capped") != "" || string(w.fe.last().Body["max_tokens"]) != "100" {
		t.Fatalf("buyer cap kept: %v", r.Header)
	}
}

func TestStreamChat(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-s", "ok")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	r := w.do("POST", "/v1/chat/completions", chatBody("m-s", map[string]any{"stream": true}), bearer(secret))
	if r.Status != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") || r.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("stream: %d %v", r.Status, r.Header)
	}
	if strings.Contains(r.Body, `"usage"`) || !strings.Contains(r.Body, "data: [DONE]") || !strings.Contains(r.Body, "brown fox") {
		t.Fatalf("usage chunk should be swallowed: %s", r.Body)
	}
	if so := string(w.fe.last().Body["stream_options"]); !strings.Contains(so, `"include_usage":true`) {
		t.Fatalf("include_usage not injected: %s", so)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 || ms[0]["usage_seen"] != true || ms[0]["is_stream"] != true || num(ms[0]["upstream_out"]) != 20 ||
		ms[0]["content_forwarded"] != true || num(ms[0]["ttft_ms"]) < 0 || num(ms[0]["out_count"]) <= 0 {
		t.Fatalf("stream meter: %+v", ms)
	}
	// 买家自己要 usage 时透传
	r = w.do("POST", "/v1/chat/completions", chatBody("m-s", map[string]any{"stream": true, "stream_options": map[string]any{"include_usage": true}}), bearer(secret))
	if !strings.Contains(r.Body, `"usage"`) {
		t.Fatalf("usage should pass through: %s", r.Body)
	}
}

func TestErrorRewriteNonStreamAndStream(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-500", "e500")
	w.simpleModel("m-429", "e429")
	w.simpleModel("m-budget", "budget")
	w.simpleModel("m-401", "e401")
	w.simpleModel("m-mid", "midfail")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	for model, want := range map[string]struct {
		status int
		code   string
	}{"m-500": {502, "upstream_error"}, "m-429": {429, "rate_limit_exceeded"}, "m-budget": {402, "insufficient_balance"}, "m-401": {401, "invalid_api_key"}} {
		r := w.do("POST", "/v1/chat/completions", chatBody(model, nil), bearer(secret))
		if r.Status != want.status || r.code() != want.code || strings.Contains(r.Body, "SECRET") || strings.Contains(r.Body, "usr_") {
			t.Fatalf("%s: %d %s", model, r.Status, r.Body)
		}
		r = w.do("POST", "/v1/messages", msgBody(model, nil), bearer(secret))
		if r.Status != want.status || strings.Contains(r.Body, "SECRET") || !strings.Contains(r.Body, `"type":"error"`) {
			t.Fatalf("%s messages: %d %s", model, r.Status, r.Body)
		}
	}
	// 流式中途错误：替换为平台错误分片
	r := w.do("POST", "/v1/chat/completions", chatBody("m-mid", map[string]any{"stream": true}), bearer(secret))
	if r.Status != 200 || strings.Contains(r.Body, "SECRET") || !strings.Contains(r.Body, `"code":"upstream_error"`) || !strings.Contains(r.Body, "这是假引擎") {
		t.Fatalf("midfail chat: %s", r.Body)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 || ms[0]["error_code"] != "upstream_error" || ms[0]["content_forwarded"] != true || ms[0]["usage_seen"] != false {
		t.Fatalf("midfail meter: %+v", ms)
	}
	r = w.do("POST", "/v1/messages", msgBody("m-mid", map[string]any{"stream": true}), bearer(secret))
	if strings.Contains(r.Body, "SECRET") || !strings.Contains(r.Body, "event: error") || !strings.Contains(r.Body, `"code":"upstream_error"`) {
		t.Fatalf("midfail messages: %s", r.Body)
	}
}

func TestRestrictedRetryAndPinnedFallback(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-rt"})
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	own := w.listing(listingSpec{Model: "m-rt", Seller: uid}) // 让候选集受限
	bad := w.listing(listingSpec{Model: "m-rt", Seller: w.seller, Weight: 1000})
	good := w.listing(listingSpec{Model: "m-rt", Seller: w.seller, Weight: 1, Tier: enum.TierFallback})
	w.fe.add("m-rt", own, "ok")
	w.fe.add("m-rt", bad, "e500")
	w.fe.add("m-rt", good, "ok")
	r := w.do("POST", "/v1/chat/completions", chatBody("m-rt", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != good.Short {
		t.Fatalf("retry: %d %s", r.Status, r.Body)
	}
	rid := r.Header.Get("X-ST-Request-Id")
	reqs := w.fe.requests()
	if len(reqs) != 2 || reqs[0].Model != bad.Ext || reqs[0].Header.Get("x-litellm-call-id") != rid ||
		reqs[1].Model != good.Ext || reqs[1].Header.Get("x-litellm-call-id") != rid+".1" {
		t.Fatalf("attempts: %+v", reqs)
	}
	ms := w.meters(rid)
	if len(ms) != 2 || num(ms[0]["status_code"]) != 502 || ms[0]["content_forwarded"] != false || num(ms[1]["attempt"]) != 1 || num(ms[1]["status_code"]) != 200 {
		t.Fatalf("retry meters: %+v", ms)
	}
	// 流式首个事件就是错误：仍可重试
	w.model(modelSpec{Code: "m-rt2"})
	own2 := w.listing(listingSpec{Model: "m-rt2", Seller: uid})
	first := w.listing(listingSpec{Model: "m-rt2", Seller: w.seller, Weight: 1000})
	second := w.listing(listingSpec{Model: "m-rt2", Seller: w.seller, Tier: enum.TierFallback})
	w.fe.add("m-rt2", own2, "ok")
	w.fe.add("m-rt2", first, "firsterr")
	w.fe.add("m-rt2", second, "ok")
	r = w.do("POST", "/v1/chat/completions", chatBody("m-rt2", map[string]any{"stream": true}), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != second.Short || strings.Contains(r.Body, "error") {
		t.Fatalf("stream first-event retry: %d %v %s", r.Status, r.Header, r.Body)
	}

	// 指定挂牌失败默认不切换
	n0 := len(w.fe.requests())
	r = w.do("POST", "/v1/chat/completions", chatBody("m-rt@"+bad.Short, nil), bearer(secret))
	if r.Status != 502 || len(w.fe.requests()) != n0+1 {
		t.Fatalf("pinned no fallback: %d", r.Status)
	}
	if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != 1 || ms[0]["pinned"] != true {
		t.Fatalf("pinned meter %+v", ms)
	}
	// X-ST-Fallback: smart → 改走智能路由一次
	hdr := bearer(secret)
	hdr["X-ST-Fallback"] = "smart"
	r = w.do("POST", "/v1/chat/completions", chatBody("m-rt@"+bad.Short, nil), hdr)
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != good.Short {
		t.Fatalf("pinned smart fallback: %d %s", r.Status, r.Body)
	}
	// 组名路径（候选集等于全组）不在网关重放
	w.model(modelSpec{Code: "m-grp"})
	g1 := w.listing(listingSpec{Model: "m-grp", Seller: w.seller})
	w.fe.add("m-grp", g1, "e500")
	n0 = len(w.fe.requests())
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-grp", nil), bearer(secret)); r.Status != 502 || len(w.fe.requests()) != n0+1 {
		t.Fatalf("group no replay: %d", r.Status)
	}
}

func TestMessagesProtocolRouting(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-claude"})
	oa := w.listing(listingSpec{Model: "m-claude", Seller: w.seller, Weight: 1000})
	an := w.listing(listingSpec{Model: "m-claude", Seller: w.seller, Protocol: enum.ProtocolAnthropic, Weight: 1})
	w.fe.add("m-claude", oa, "ok")
	w.fe.add("m-claude", an, "ok")
	w.model(modelSpec{Code: "m-conv"})
	conv := w.listing(listingSpec{Model: "m-conv", Seller: w.seller})
	w.fe.add("m-conv", conv, "ok")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	hdr := bearer(secret)
	hdr["anthropic-version"] = "2023-06-01"
	hdr["anthropic-beta"] = "x"
	hdr["x-stainless-os"] = "mac"
	r := w.do("POST", "/v1/messages", msgBody("m-claude", map[string]any{"metadata": map[string]any{"user_id": "u"}}), hdr)
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != an.Short || r.Header.Get("X-ST-Protocol-Converted") != "" {
		t.Fatalf("native: %d %v", r.Status, r.Header)
	}
	fr := w.fe.last()
	if fr.Path != "/v1/messages" || fr.Model != an.Ext || fr.Header.Get("anthropic-version") != "2023-06-01" || fr.Header.Get("anthropic-beta") != "x" ||
		fr.Header.Get("x-stainless-os") != "" || fr.Body["metadata"] != nil {
		t.Fatalf("native forward: %+v", fr)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 || num(ms[0]["upstream_in"]) != 5 || num(ms[0]["upstream_cache_read"]) != 3 || num(ms[0]["upstream_cache_write"]) != 4 ||
		num(ms[0]["call_type"]) != int64(enum.CallMessages) {
		t.Fatalf("messages meter: %+v", ms)
	}
	// 只有 openai 协议挂牌：回落并带 X-ST-Protocol-Converted
	r = w.do("POST", "/v1/messages", msgBody("m-conv", map[string]any{"stream": true}), hdr)
	if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "1" || !strings.Contains(r.Body, "message_stop") {
		t.Fatalf("converted: %d %v %s", r.Status, r.Header, r.Body)
	}
	if w.fe.last().Model != "m-conv" {
		t.Fatalf("converted should use group name: %s", w.fe.last().Model)
	}
	ms = w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 || ms[0]["protocol_converted"] != true || ms[0]["usage_seen"] != true || num(ms[0]["upstream_out"]) != 20 {
		t.Fatalf("converted meter: %+v", ms)
	}
	// 关闭回落：503 no_native_listing
	w.g.ProtocolFallback = false
	r = w.do("POST", "/v1/messages", msgBody("m-conv", nil), hdr)
	if r.Status != 503 || !strings.Contains(r.Body, "no_native_listing") {
		t.Fatalf("no native: %d %s", r.Status, r.Body)
	}
	w.g.ProtocolFallback = true
	// chat 两种协议都能走（组名）
	r = w.do("POST", "/v1/chat/completions", chatBody("m-claude", nil), bearer(secret))
	if r.Status != 200 || w.fe.last().Model != "m-claude" {
		t.Fatalf("chat both protocols: %d %s", r.Status, w.fe.last().Model)
	}
}

func TestModelsCountTokensAndWhitelist(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-list-a", "ok")
	w.simpleModel("m-list-b", "ok")
	uid, secret, _ := w.buyerKey(rich, keySpec{Scope: []string{"m-list-a", "m-list-self"}})
	w.model(modelSpec{Code: "m-list-self"})
	w.listing(listingSpec{Model: "m-list-self", Seller: uid})
	w.model(modelSpec{Code: "m-list-none"})
	r := w.do("GET", "/v1/models", nil, bearer(secret))
	var out struct {
		Object string `json:"object"`
		Data   []struct{ ID string }
	}
	_ = json.Unmarshal([]byte(r.Body), &out)
	if r.Status != 200 || out.Object != "list" || len(out.Data) != 1 || out.Data[0].ID != "m-list-a" {
		t.Fatalf("models: %d %s", r.Status, r.Body)
	}
	hdr := map[string]string{"x-api-key": secret, "anthropic-version": "2023-06-01"}
	r = w.do("GET", "/v1/models", nil, hdr)
	if !strings.Contains(r.Body, `"type":"model"`) || !strings.Contains(r.Body, `"has_more":false`) {
		t.Fatalf("anthropic models: %s", r.Body)
	}
	if r := w.do("GET", "/v1/models", nil, nil); r.Status != 401 {
		t.Fatalf("models unauth: %d", r.Status)
	}
	// count_tokens：本地应答，不转发
	r = w.do("POST", "/v1/messages/count_tokens", map[string]any{"model": "m-list-a", "messages": []map[string]any{{"role": "user", "content": "hello world"}}}, hdr)
	var ct struct {
		InputTokens int64 `json:"input_tokens"`
	}
	_ = json.Unmarshal([]byte(r.Body), &ct)
	if r.Status != 200 || ct.InputTokens <= 0 {
		t.Fatalf("count_tokens: %d %s", r.Status, r.Body)
	}
	if r := w.do("POST", "/v1/messages/count_tokens", map[string]any{"model": "m-list-b", "messages": []any{}}, hdr); r.Status != 403 {
		t.Fatalf("count_tokens scope: %d", r.Status)
	}
	// 白名单之外一律 404 不转发（/v1/responses、/v1/embeddings、/v1/rerank 自 进白名单，见 responses_test.go、embed_test.go）
	for _, p := range []string{"/v1/audio/speech", "/v1/key/generate", "/v1/files"} {
		if r := w.do("POST", p, `{}`, bearer(secret)); r.Status != 404 {
			t.Fatalf("%s: %d", p, r.Status)
		}
	}
	if n := len(w.fe.requests()); n != 0 {
		t.Fatalf("engine called %d", n)
	}
}

func TestEngineKeyNotReady(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-nr", "ok")
	uid := w.user()
	w.wallet(uid, rich, 0)
	secret, _ := w.key(uid, keySpec{})
	r := w.do("POST", "/v1/chat/completions", chatBody("m-nr", nil), bearer(secret))
	if r.Status != 503 || r.code() != "no_available_channel" {
		t.Fatalf("not ready: %d %s", r.Status, r.Body)
	}
}

func TestRoutingPrefsConsole(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-r1"})
	w.listing(listingSpec{Model: "m-r1", Seller: w.seller, Official: true})
	w.model(modelSpec{Code: "m-r2"})
	w.listing(listingSpec{Model: "m-r2", Seller: w.seller})
	uid := w.user()
	w.wallet(uid, 0, 1_000_000)
	ck, csrf := w.session(uid)
	r := w.console("GET", "/api/console/buy/routing", nil, ck, "")
	var v RoutingDTO
	_ = json.Unmarshal([]byte(r.Body), &v)
	if r.Status != 200 || v.RouteSource != enum.RouteSource(enum.RouteAny) || v.ModelsTotal != 2 || v.ModelsWithOfficial != 1 ||
		len(v.ModelsWithoutOfficial) != 1 || v.ModelsWithoutOfficial[0].ModelCode != "m-r2" || !v.GiftOnly {
		t.Fatalf("get: %d %s", r.Status, r.Body)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"route_source": "official_only"}, ck, ""); r.Status != 403 {
		t.Fatalf("csrf: %d", r.Status)
	}
	if r := w.console("PUT", "/api/console/buy/routing", map[string]any{"route_source": "nope"}, ck, csrf); r.Status != 400 {
		t.Fatalf("bad value: %d %s", r.Status, r.Body)
	}
	r = w.console("PUT", "/api/console/buy/routing", map[string]any{"route_source": "official_only"}, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, `"route_source":"official_only"`) {
		t.Fatalf("put: %d %s", r.Status, r.Body)
	}
	if rs, _ := AccountRouteSource(w.ctx, w.pool, uid); rs != enum.RouteOfficialOnly {
		t.Fatalf("stored %d", rs)
	}
	if r := w.console("GET", "/api/console/buy/routing", nil, nil, ""); r.Status != 401 {
		t.Fatalf("unauth: %d", r.Status)
	}
}

// 附加量快照：网关按命中挂牌写 overhead_in / overhead_bearer；未实测（NULL）记 0；之后挂牌改值不影响已写的快照。
func TestMeterOverheadSnapshot(t *testing.T) {
	w := newWorld(t)
	buyerL := w.simpleModel("m-oh-b", "ok")
	cleanL := w.simpleModel("m-oh-s", "ok")
	w.exec(`UPDATE listings SET overhead_bearer = 2, overhead_in_tokens = 22000 WHERE id = $1`, buyerL.ID)
	w.g.snaps.Invalidate()
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	w.allowOverhead(uid, true) // 智能路由默认不选 buyer 挂牌
	for _, c := range []struct {
		model  string
		l      testListing
		in     int64
		bearer int64
	}{{"m-oh-b", buyerL, 22_000, int64(enum.OverheadBuyer)}, {"m-oh-s", cleanL, 0, int64(enum.OverheadSeller)}} {
		r := w.do("POST", "/v1/chat/completions", chatBody(c.model, nil), bearer(secret))
		if r.Status != 200 {
			t.Fatalf("%s: status %d %s", c.model, r.Status, r.Body)
		}
		ms := w.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || num(ms[0]["listing_id"]) != c.l.ID || num(ms[0]["overhead_in"]) != c.in || num(ms[0]["overhead_bearer"]) != c.bearer {
			t.Fatalf("%s: meter %+v", c.model, ms)
		}
	}
	// 被拦截 / 未命中挂牌的记录没有快照
	m := &Meter{RequestID: "req_noh", BaseRequestID: "req_noh", ModelCode: "x", StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(), StatusCode: 402}
	w.g.meters.Publish(w.ctx, m)
	ms := w.meters("req_noh")
	if len(ms) != 1 || ms[0]["overhead_in"] != nil || ms[0]["overhead_bearer"] != nil {
		t.Fatalf("blocked meter %+v", ms)
	}
}

func TestMeterFlushIdempotentAndFallback(t *testing.T) {
	w := newWorld(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	m := &Meter{RequestID: "req_dup", BaseRequestID: "req_dup", ModelCode: "x", StartedAt: now, EndedAt: now, StatusCode: 200, InCount: i64(3)}
	w.g.meters.Publish(w.ctx, m)
	w.g.meters.Publish(w.ctx, m) // 重复投递
	if n, err := FlushMeters(w.ctx, w.pool, w.rdb, "t"); err != nil || n != 2 {
		t.Fatalf("flush: %d %v", n, err)
	}
	var cnt int
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM request_meters WHERE request_id = 'req_dup'`).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("dedup: %d", cnt)
	}
	if n, _ := FlushMeters(w.ctx, w.pool, w.rdb, "t"); n != 0 {
		t.Fatalf("second flush %d", n)
	}
	if l, _ := w.rdb.XLen(w.ctx, meterStream).Result(); l != 0 {
		t.Fatalf("stream not trimmed: %d", l)
	}
	// Redis 不可用：直接落表
	sink := &meterSink{db: w.pool, log: w.g.log}
	sink.Publish(w.ctx, &Meter{RequestID: "req_direct", ModelCode: "x", StartedAt: now, EndedAt: now})
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM request_meters WHERE request_id = 'req_direct'`).Scan(&cnt)
	if cnt != 1 {
		t.Fatal("direct insert")
	}
	// 并发 flush 不重复落表
	for i := 0; i < 50; i++ {
		w.g.meters.Publish(w.ctx, &Meter{RequestID: fmt.Sprintf("req_c%d", i), ModelCode: "x", StartedAt: now, EndedAt: now})
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); _, _ = FlushMeters(w.ctx, w.pool, w.rdb, fmt.Sprintf("c%d", i)) }(i)
	}
	wg.Wait()
	_ = w.pool.QueryRow(w.ctx, `SELECT count(*) FROM request_meters WHERE request_id LIKE 'req_c%'`).Scan(&cnt)
	if cnt != 50 {
		t.Fatalf("concurrent flush: %d", cnt)
	}
}

func TestMeterCleanup(t *testing.T) {
	w := newWorld(t)
	old := time.Now().UTC().AddDate(0, 0, -80)
	part := "request_meters_" + old.Format("20060102")
	day := old.Truncate(24 * time.Hour)
	w.exec(fmt.Sprintf(`CREATE TABLE %s PARTITION OF request_meters FOR VALUES FROM ('%s') TO ('%s')`, part,
		day.Format(time.RFC3339), day.AddDate(0, 0, 1).Format(time.RFC3339)))
	recent := time.Now().UTC().AddDate(0, 0, -60)
	part2 := "request_meters_" + recent.Format("20060102")
	d2 := recent.Truncate(24 * time.Hour)
	w.exec(fmt.Sprintf(`CREATE TABLE %s PARTITION OF request_meters FOR VALUES FROM ('%s') TO ('%s')`, part2,
		d2.Format(time.RFC3339), d2.AddDate(0, 0, 1).Format(time.RFC3339)))
	if days := MeterRetentionDays(w.ctx, w.d.Settings); days < MinMeterRetentionDays {
		t.Fatalf("retention %d", days)
	}
	dropped, err := CleanupMeters(w.ctx, w.pool, 10, time.Now()) // 低于下限按 67 天
	if err != nil {
		t.Fatal(err)
	}
	if len(dropped) != 1 || dropped[0] != part {
		t.Fatalf("dropped %v", dropped)
	}
	var exists bool
	_ = w.pool.QueryRow(w.ctx, `SELECT to_regclass($1) IS NOT NULL`, part2).Scan(&exists)
	if !exists {
		t.Fatal("recent partition dropped")
	}
}

func TestRateLimitPerKey(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-rl", "ok")
	_, secret, kid := w.buyerKey(rich, keySpec{})
	slot := fmt.Sprint(time.Now().Unix() / 60)
	k := redisx.Key("gw", "rpm", "key:"+ids.Encode(kid), slot)
	w.rdb.Set(w.ctx, k, defaultKeyRPM, time.Minute)
	t.Cleanup(func() { w.rdb.Del(context.Background(), k) })
	r := w.do("POST", "/v1/chat/completions", chatBody("m-rl", nil), bearer(secret))
	if r.Status != 429 || !strings.Contains(r.Body, "限速") {
		t.Fatalf("rpm: %d %s", r.Status, r.Body)
	}
}

func TestStreamClientDisconnectCancelsUpstream(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-slow", "slow")
	_, secret, _ := w.buyerKey(rich, keySpec{})
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	b, _ := json.Marshal(chatBody("m-slow", map[string]any{"stream": true}))
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rid := resp.Header.Get("X-ST-Request-Id")
	buf := make([]byte, 64)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	var ms []map[string]any
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		if ms = w.meters(rid); len(ms) == 1 {
			break
		}
	}
	if len(ms) != 1 || ms[0]["client_disconnected"] != true || ms[0]["content_forwarded"] != true || num(ms[0]["status_code"]) != 499 {
		t.Fatalf("disconnect meter: %+v", ms)
	}
	w.fe.mu.Lock()
	c := w.fe.cancelled
	w.fe.mu.Unlock()
	if c != 1 {
		t.Fatalf("upstream not cancelled: %d", c)
	}
}
