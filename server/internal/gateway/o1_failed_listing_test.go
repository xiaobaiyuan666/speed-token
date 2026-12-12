package gateway

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// O1：引擎回非 2xx 时，失败的尝试也要记到挂牌上（request_meters.listing_id），
// billing 才会把它计入 listing_stats_5m 的分母，成功率降权与 low_success 暂停对「上游挂了」「卖家出站代理挂了」才生效。
// 归因顺序：引擎响应头 x-litellm-model-id → 本次尝试定向的挂牌；引擎侧的预算熔断、引擎 Key 不同步不记到挂牌。
func TestFailedAttemptAttributedToListing(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-o1"})
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	own := w.listing(listingSpec{Model: "m-o1", Seller: uid}) // 让候选集受限（网关逐个定向重试）
	bad := w.listing(listingSpec{Model: "m-o1", Seller: w.seller, Weight: 1000})
	good := w.listing(listingSpec{Model: "m-o1", Seller: w.seller, Weight: 1, Tier: enum.TierFallback})
	w.fe.add("m-o1", own, "ok")
	w.fe.add("m-o1", bad, "e500")
	w.fe.add("m-o1", good, "ok")

	listingOf := func(m map[string]any) int64 {
		if m["listing_id"] == nil {
			return 0
		}
		return num(m["listing_id"])
	}

	// 受限选路：第一次尝试失败（502）记到 bad，重试成功记到 good
	r := w.do("POST", "/v1/chat/completions", chatBody("m-o1", nil), bearer(secret))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != good.Short {
		t.Fatalf("retry: %d %s", r.Status, r.Body)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 2 || num(ms[0]["status_code"]) != 502 || listingOf(ms[0]) != bad.ID || listingOf(ms[1]) != good.ID {
		t.Fatalf("restricted retry meters: %+v", ms)
	}
	if ms[0]["overhead_bearer"] == nil {
		t.Fatalf("失败尝试也应带附加量快照：%+v", ms[0])
	}

	// 指定挂牌失败：记到指定的挂牌
	r = w.do("POST", "/v1/chat/completions", chatBody("m-o1@"+bad.Short, nil), bearer(secret))
	if r.Status != 502 {
		t.Fatalf("pinned: %d", r.Status)
	}
	if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != 1 || listingOf(ms[0]) != bad.ID {
		t.Fatalf("pinned failure meter: %+v", ms)
	}

	// 组内选路（网关不定向）：引擎回了 x-litellm-model-id，按它归因
	g := w.simpleModel("m-o1-grp", "e429")
	r = w.do("POST", "/v1/chat/completions", chatBody("m-o1-grp", nil), bearer(secret))
	if r.Status != 429 {
		t.Fatalf("group 429: %d", r.Status)
	}
	if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != 1 || listingOf(ms[0]) != g.ID {
		t.Fatalf("group failure meter: %+v", ms)
	}

	// 引擎预算熔断、引擎 Key 被拒：平台 / 买家侧的问题，不记到挂牌
	w.simpleModel("m-o1-budget", "budget")
	w.simpleModel("m-o1-401", "e401")
	for _, m := range []string{"m-o1-budget", "m-o1-401"} {
		r = w.do("POST", "/v1/chat/completions", chatBody(m, nil), bearer(secret))
		if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != 1 || listingOf(ms[0]) != 0 {
			t.Fatalf("%s 不应归因到挂牌：%+v", m, ms)
		}
	}
}

// （D-E）：智能路由整组失败、引擎没带 x-litellm-model-id 时，网关标 group_failed 并给出首选挂牌
// （route_tier 最小一层里 weight 最大的），归因由入账按引擎失败回调做；买家侧 4xx 不标。
func TestGroupFailureMarkedWithPreferredListing(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-de", MaxOutput: 4096})
	_, secret, _ := w.buyerKey(rich, keySpec{})
	low := w.listing(listingSpec{Model: "m-de", Seller: w.seller, Weight: 5})
	high := w.listing(listingSpec{Model: "m-de", Seller: w.seller, Weight: 50})
	fb := w.listing(listingSpec{Model: "m-de", Seller: w.seller, Weight: 999, Tier: enum.TierFallback})
	w.fe.add("m-de", low, "e500nohdr") // 组名请求由第一个挂牌应答
	w.fe.add("m-de", high, "ok")
	w.fe.add("m-de", fb, "ok")

	r := w.do("POST", "/v1/chat/completions", chatBody("m-de", nil), bearer(secret))
	if r.Status != 502 && r.Status != 500 && r.Status != 503 {
		t.Fatalf("group failure: %d %s", r.Status, r.Body)
	}
	if last := w.fe.last(); last.Model != "m-de" {
		t.Fatalf("should be group routing, engine got %s", last.Model)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 || ms[0]["listing_id"] != nil || ms[0]["group_failed"] != true || num(ms[0]["fallback_listing_id"]) != high.ID {
		t.Fatalf("group failure meter: %+v", ms)
	}

	// 指定挂牌失败照旧直接归因，不标 group_failed
	r = w.do("POST", "/v1/chat/completions", chatBody("m-de@"+low.Short, nil), bearer(secret))
	if ms := w.meters(r.Header.Get("X-ST-Request-Id")); len(ms) != 1 || num(ms[0]["listing_id"]) != low.ID || ms[0]["group_failed"] != false {
		t.Fatalf("pinned failure meter: %+v", ms)
	}
}
