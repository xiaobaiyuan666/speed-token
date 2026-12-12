//go:build integration

package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 实跑：本机 LiteLLM 1.108.5（14000）+ mockupstream（容器内 http://mockupstream:9100）。
// 网关 → 买家的引擎 Key → LiteLLM → 假上游，覆盖：正常、流式、/v1/messages 两种上游、@短码、本人挂牌排除（挂牌 ID 定向）、
// 余额不足 402（网关预检与引擎熔断两种）、错误改写（不含 SECRET-INTERNAL-DETAIL）、+inflate 时平台计数记录偏差。

type itEnv struct {
	*fx
	admin    *engine.Client
	upstream string
	suffix   string
	deploys  []string
	seller   int64
}

func newItEnv(t *testing.T) *itEnv {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineMasterKey == "" {
		t.Skip("ST_ENGINE_MASTER_KEY not set")
	}
	admin := engine.New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := admin.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	up := os.Getenv("ST_TEST_MOCK_UPSTREAM")
	if up == "" {
		up = "http://mockupstream:9100"
	}
	f := newFx(t, cfg.EngineBaseURL)
	f.g.tMax = 60 * time.Second
	e := &itEnv{fx: f, admin: admin, upstream: up, suffix: strings.ToLower(ids.RandomToken(4)), seller: f.user()}
	t.Cleanup(func() {
		c := context.Background()
		for _, id := range e.deploys {
			_ = admin.ModelDelete(c, id)
		}
	})
	return e
}

func (e *itEnv) code(base string) string { return "st-gw-it-" + base + "-" + e.suffix }

// deploy 建业务库挂牌并注册到引擎（model_info.id = 挂牌 ID）。
func (e *itEnv) deploy(model string, seller int64, protocol int16, upstreamModel string, weight int) testListing {
	e.t.Helper()
	l := e.listing(listingSpec{Model: model, Seller: seller, Protocol: protocol, Weight: weight, PriceIn: 2_000_000, PriceOut: 8_000_000})
	d, err := engine.Build(engine.DeploymentSpec{ListingID: l.Ext, ModelCode: model, Protocol: protocol, UpstreamModel: upstreamModel,
		BaseURL: e.upstream, APIKey: "sk-mock-upstream", Prices: money.Prices{In: 2_000_000, Out: 8_000_000, CacheRead: 500_000, CacheWrite: 2_500_000},
		Weight: weight, RouteTier: enum.TierNormal, RPM: 600, TPM: 2_000_000})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.admin.UpsertDeployment(e.ctx, d); err != nil {
		e.t.Fatalf("deploy %s: %v", l.Ext, err)
	}
	e.deploys = append(e.deploys, l.Ext)
	return l
}

// itBuyer 建买家：业务库余额 + 引擎 user / 引擎 Key（ProvisionBuyer）+ 引擎预算 + 平台 Key。
func (e *itEnv) itBuyer(cash int64, engineBudget float64) (int64, string) {
	e.t.Helper()
	uid := e.user()
	e.wallet(uid, cash, 0)
	if err := engine.ProvisionBuyer(e.ctx, e.admin, e.pool, crypto.NewEnvelope(e.kms), uid); err != nil {
		e.t.Fatalf("provision: %v", err)
	}
	ext := ids.Format(ids.User, uid)
	e.t.Cleanup(func() {
		c := context.Background()
		if k, err := e.keys.Get(c, uid); err == nil {
			_ = e.admin.KeyDelete(c, k)
		}
		_ = e.admin.UserDelete(c, ext)
	})
	if engineBudget > 0 {
		if err := e.admin.UserSetBudget(e.ctx, ext, engineBudget); err != nil {
			e.t.Fatal(err)
		}
	}
	secret, _ := e.key(uid, keySpec{})
	return uid, secret
}

// until 重试到状态码满足（新 deployment、预算刚写入时引擎可能有短暂延迟）。
func (e *itEnv) until(path string, body any, hdr map[string]string, ok func(resp) bool) resp {
	e.t.Helper()
	var r resp
	for i := 0; i < 30; i++ {
		r = e.do("POST", path, body, hdr)
		if ok(r) {
			return r
		}
		time.Sleep(500 * time.Millisecond)
	}
	return r
}

func is200(r resp) bool { return r.Status == 200 }

func TestIntegrationGatewayEndToEnd(t *testing.T) {
	e := newItEnv(t)
	mChat, mClaude, mConv := e.code("chat"), e.code("claude"), e.code("conv")
	mErr, mMid, mInfl, mSelf := e.code("err"), e.code("mid"), e.code("infl"), e.code("self")
	for _, m := range []string{mChat, mClaude, mConv, mErr, mMid, mInfl, mSelf} {
		e.model(modelSpec{Code: m, MaxOutput: 8192})
	}
	l1 := e.deploy(mChat, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o", 10)
	l2 := e.deploy(mChat, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o", 10)
	la := e.deploy(mClaude, e.seller, enum.ProtocolAnthropic, "mock-claude-sonnet-4", 1)
	_ = e.deploy(mClaude, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o", 100)
	lc := e.deploy(mConv, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o", 10)
	e.deploy(mErr, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o+e500", 10)
	e.deploy(mMid, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o+midfail", 10)
	li := e.deploy(mInfl, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o+inflate", 10)

	uid, secret := e.itBuyer(100_000_000, 100)
	own := e.deploy(mSelf, uid, enum.ProtocolOpenAI, "mock-gpt-4o", 1000)
	other := e.deploy(mSelf, e.seller, enum.ProtocolOpenAI, "mock-gpt-4o", 1)
	auth := bearer(secret)

	t.Run("chat non-stream", func(t *testing.T) {
		r := e.until("/v1/chat/completions", chatBody(mChat, nil), auth, is200)
		if r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
		short := r.Header.Get("X-ST-Listing")
		if short != l1.Short && short != l2.Short || r.Header.Get("X-ST-Source") != "relay" {
			t.Fatalf("listing header: %v", r.Header)
		}
		for k := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-litellm") {
				t.Fatalf("leaked %s", k)
			}
		}
		ms := e.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["usage_seen"] != true || num(ms[0]["upstream_in"]) <= 0 || num(ms[0]["upstream_out"]) <= 0 ||
			ms[0]["engine_cost_raw"] == nil || num(ms[0]["in_count"]) <= 0 || num(ms[0]["out_count"]) <= 0 {
			t.Fatalf("meter %+v", ms)
		}
		lid := num(ms[0]["listing_id"])
		if lid != l1.ID && lid != l2.ID {
			t.Fatalf("meter listing %d", lid)
		}
	})

	t.Run("chat stream", func(t *testing.T) {
		r := e.until("/v1/chat/completions", chatBody(mChat, map[string]any{"stream": true}), auth, is200)
		if r.Status != 200 || !strings.Contains(r.Body, "data: [DONE]") || !strings.Contains(r.Body, "y dog.") || strings.Contains(r.Body, `"usage"`) {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
		ms := e.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["usage_seen"] != true || ms[0]["is_stream"] != true || num(ms[0]["upstream_out"]) <= 0 || ms[0]["content_forwarded"] != true {
			t.Fatalf("stream meter %+v", ms)
		}
	})

	t.Run("pinned short code", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			r := e.until("/v1/chat/completions", chatBody(mChat+"@"+l2.Short, nil), auth, is200)
			if r.Status != 200 || r.Header.Get("X-ST-Listing") != l2.Short {
				t.Fatalf("pinned: %d %v", r.Status, r.Header)
			}
		}
		r := e.do("POST", "/v1/chat/completions", chatBody(mSelf+"@"+own.Short, nil), auth)
		if r.Status != 403 || r.code() != "self_listing_not_allowed" {
			t.Fatalf("own pinned: %d", r.Status)
		}
	})

	t.Run("self listing excluded via listing id", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			r := e.until("/v1/chat/completions", chatBody(mSelf, nil), auth, is200)
			if r.Status != 200 || r.Header.Get("X-ST-Listing") != other.Short {
				t.Fatalf("self excluded: %d %v %s", r.Status, r.Header, r.Body)
			}
		}
	})

	t.Run("messages native anthropic", func(t *testing.T) {
		hdr := map[string]string{"x-api-key": secret, "anthropic-version": "2023-06-01"}
		r := e.until("/v1/messages", msgBody(mClaude, nil), hdr, is200)
		if r.Status != 200 || r.Header.Get("X-ST-Listing") != la.Short || r.Header.Get("X-ST-Protocol-Converted") != "" {
			t.Fatalf("native: %d %v %s", r.Status, r.Header, r.Body)
		}
		ms := e.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["usage_seen"] != true || num(ms[0]["upstream_cache_read"]) <= 0 || num(ms[0]["upstream_cache_write"]) != 10 ||
			ms[0]["restricted"] != true {
			t.Fatalf("native meter %+v", ms)
		}
		r = e.until("/v1/messages", msgBody(mClaude, map[string]any{"stream": true}), hdr, is200)
		if r.Status != 200 || !strings.Contains(r.Body, "message_stop") || r.Header.Get("X-ST-Listing") != la.Short {
			t.Fatalf("native stream: %d %s", r.Status, r.Body)
		}
		ms = e.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["usage_seen"] != true || num(ms[0]["upstream_out"]) <= 0 || num(ms[0]["upstream_cache_read"]) <= 0 {
			t.Fatalf("native stream meter %+v", ms)
		}
	})

	t.Run("messages fallback to openai upstream", func(t *testing.T) {
		hdr := map[string]string{"x-api-key": secret, "anthropic-version": "2023-06-01"}
		r := e.until("/v1/messages", msgBody(mConv, nil), hdr, is200)
		if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "1" || r.Header.Get("X-ST-Listing") != lc.Short || !strings.Contains(r.Body, `"type":"message"`) {
			t.Fatalf("converted: %d %v %s", r.Status, r.Header, r.Body)
		}
		r = e.until("/v1/messages", msgBody(mConv, map[string]any{"stream": true}), hdr, is200)
		if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "1" || !strings.Contains(r.Body, "message_delta") {
			t.Fatalf("converted stream: %d %s", r.Status, r.Body)
		}
		ms := e.meters(r.Header.Get("X-ST-Request-Id"))
		if len(ms) != 1 || ms[0]["protocol_converted"] != true || ms[0]["usage_seen"] != true {
			t.Fatalf("converted meter %+v", ms)
		}
	})

	t.Run("insufficient balance 402", func(t *testing.T) {
		_, poor := e.itBuyer(0, 100)
		r := e.do("POST", "/v1/chat/completions", chatBody(mChat, nil), bearer(poor))
		if r.Status != 402 || r.code() != "insufficient_balance" {
			t.Fatalf("gateway 402: %d %s", r.Status, r.Body)
		}
		r = e.do("POST", "/v1/messages", msgBody(mClaude, nil), map[string]string{"x-api-key": poor})
		if r.Status != 402 || !strings.Contains(r.Body, `"type":"error"`) {
			t.Fatalf("gateway 402 messages: %d %s", r.Status, r.Body)
		}
		// 业务库有余额、引擎预算为 0（user.budget 未同步）：引擎 422 budget_exceeded → 402，文案不含引擎原文
		euid, broke := e.itBuyer(100_000_000, 0)
		r = e.do("POST", "/v1/chat/completions", chatBody(mChat, nil), bearer(broke))
		if r.Status != 402 || r.code() != "insufficient_balance" || strings.Contains(r.Body, ids.Format(ids.User, euid)) || strings.Contains(r.Body, "Budget") {
			t.Fatalf("engine budget 402: %d %s", r.Status, r.Body)
		}
	})

	t.Run("error rewrite", func(t *testing.T) {
		r := e.until("/v1/chat/completions", chatBody(mErr, nil), auth, func(r resp) bool { return r.Status >= 500 })
		if r.Status != 502 || r.code() != "upstream_error" || strings.Contains(r.Body, "SECRET-INTERNAL-DETAIL") || strings.Contains(r.Body, "litellm") {
			t.Fatalf("non-stream: %d %s", r.Status, r.Body)
		}
		r = e.do("POST", "/v1/messages", msgBody(mErr, nil), auth)
		if r.Status < 500 || strings.Contains(r.Body, "SECRET-INTERNAL-DETAIL") || !strings.Contains(r.Body, `"type":"error"`) {
			t.Fatalf("messages: %d %s", r.Status, r.Body)
		}
		r = e.until("/v1/chat/completions", chatBody(mMid, map[string]any{"stream": true}), auth, func(r resp) bool { return r.Status != 404 })
		if strings.Contains(r.Body, "SECRET-INTERNAL-DETAIL") || strings.Contains(r.Body, "litellm.") {
			t.Fatalf("midfail leaked: %s", r.Body)
		}
		if r.Status == 200 && !strings.Contains(r.Body, `"code":"upstream_error"`) {
			t.Fatalf("midfail not rewritten: %s", r.Body)
		}
		t.Logf("midfail stream: status=%d body=%q", r.Status, r.Body)
	})

	t.Run("inflate recorded as deviation", func(t *testing.T) {
		long := strings.Repeat("abcd ", 2000)
		body := func(m string) map[string]any {
			return map[string]any{"model": m, "messages": []map[string]any{{"role": "user", "content": long}}}
		}
		rn := e.until("/v1/chat/completions", body(mChat), auth, is200)
		ri := e.until("/v1/chat/completions", body(mInfl), auth, is200)
		if rn.Status != 200 || ri.Status != 200 || ri.Header.Get("X-ST-Listing") != li.Short {
			t.Fatalf("%d %d", rn.Status, ri.Status)
		}
		mn := e.meters(rn.Header.Get("X-ST-Request-Id"))[0]
		mi := e.meters(ri.Header.Get("X-ST-Request-Id"))[0]
		if num(mn["in_count"]) != num(mi["in_count"]) {
			t.Fatalf("platform count should not depend on upstream: %d vs %d", num(mn["in_count"]), num(mi["in_count"]))
		}
		if num(mi["upstream_in"]) < 2*num(mn["upstream_in"]) || num(mi["upstream_out"]) < 2*num(mn["upstream_out"]) {
			t.Fatalf("inflate not visible: normal in=%d out=%d, inflate in=%d out=%d", num(mn["upstream_in"]), num(mn["upstream_out"]),
				num(mi["upstream_in"]), num(mi["upstream_out"]))
		}
		toMeter := func(m map[string]any) *Meter {
			return &Meter{UsageSeen: m["usage_seen"] == true, InCount: i64(num(m["in_count"])), OutCount: i64(num(m["out_count"])),
				UpstreamIn: i64(num(m["upstream_in"])), UpstreamOut: i64(num(m["upstream_out"])), UpstreamCacheRead: i64(max(0, num(m["upstream_cache_read"]))),
				UpstreamCacheWrt: i64(max(0, num(m["upstream_cache_write"])))}
		}
		vn := CompareMeter(toMeter(mn), false, DefaultMeterTolerance)
		vi := CompareMeter(toMeter(mi), false, DefaultMeterTolerance)
		if !vi.InExceeded || vn.InExceeded {
			t.Fatalf("deviation: normal %+v (in_count=%d up=%d) inflate %+v (in_count=%d up=%d)", vn, num(mn["in_count"]), num(mn["upstream_in"]),
				vi, num(mi["in_count"]), num(mi["upstream_in"]))
		}
		t.Logf("normal: in_count=%d upstream_in=%d; inflate: in_count=%d upstream_in=%d", num(mn["in_count"]), num(mn["upstream_in"]),
			num(mi["in_count"]), num(mi["upstream_in"]))
	})

	t.Run("models and count_tokens", func(t *testing.T) {
		r := e.do("GET", "/v1/models", nil, auth)
		var out struct {
			Data []struct{ ID string }
		}
		_ = json.Unmarshal([]byte(r.Body), &out)
		seen := map[string]bool{}
		for _, d := range out.Data {
			seen[d.ID] = true
		}
		if !seen[mChat] || !seen[mClaude] || !seen[mSelf] {
			t.Fatalf("models: %s", r.Body)
		}
		r = e.do("POST", "/v1/messages/count_tokens", msgBody(mClaude, nil), map[string]string{"x-api-key": secret})
		if r.Status != 200 || !strings.Contains(r.Body, "input_tokens") {
			t.Fatalf("count_tokens: %d %s", r.Status, r.Body)
		}
	})
}
