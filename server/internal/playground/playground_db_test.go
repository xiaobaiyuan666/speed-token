package playground

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// fakeGateway 扮演进程内的 /v1/chat/completions：按 key_hash 鉴权（同网关），记下收到的请求，按模型名给不同响应。
type fakeGateway struct {
	mu      sync.Mutex
	k       *testkit.Kit
	listing string
	priceID string
	last    struct {
		uid                int64
		body               map[string]any
		tag, ref, expected string
		ip                 string
	}
}

func (f *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var uid int64
	if err := f.k.D.DB.QueryRow(r.Context(), `SELECT user_id FROM api_keys WHERE key_hash = $1 AND status = 1`, apikey.Hash(secret)).Scan(&uid); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_api_key","message":"Key 无效"}}`))
		return
	}
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.last.uid = uid
	f.last.expected = r.Header.Get("X-ST-Expected-Price")
	f.last.body = nil
	_ = json.Unmarshal(raw, &f.last.body)
	f.last.tag, f.last.ref, f.last.ip = r.Header.Get("X-ST-Tag"), r.Header.Get("X-Request-Id"), httpx.MetaFrom(r.Context()).ClientIP
	model, _ := f.last.body["model"].(string)
	f.mu.Unlock()
	w.Header().Set("X-ST-Request-Id", "req_"+ids.Encode(ids.New()))
	switch model {
	case "m-poor":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(402)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_balance","message":"余额不足","help":"/wallet"}}`))
		return
	}
	if model == "m-fb" {
		w.Header().Set("X-ST-Model-Fallback", "m-mini") // 网关按 Key 的备用模型换了模型
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-ST-Listing", f.listing)
	w.Header().Set("X-ST-Price-Id", f.priceID)
	w.Header().Set("X-ST-Source", "relay")
	w.WriteHeader(200)
	rc := http.NewResponseController(w)
	_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"连接\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"con"))
	_ = rc.Flush()
	_, _ = w.Write([]byte("tent\":\"成功\"},\"finish_reason\":\"stop\"}]}\n\n"))
	_, _ = w.Write([]byte("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500,\"prompt_tokens_details\":{\"cached_tokens\":200}}}\n\ndata: [DONE]\n\n"))
}

type sseEvent struct {
	Name string
	Data map[string]any
}

func parseSSE(t *testing.T, body []byte) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, blk := range strings.Split(string(body), "\n\n") {
		var ev sseEvent
		for _, ln := range strings.Split(blk, "\n") {
			if v, ok := strings.CutPrefix(ln, "event: "); ok {
				ev.Name = v
			}
			if v, ok := strings.CutPrefix(ln, "data: "); ok {
				if err := json.Unmarshal([]byte(v), &ev.Data); err != nil {
					t.Fatalf("bad data %q", v)
				}
			}
		}
		if ev.Name != "" {
			out = append(out, ev)
		}
	}
	return out
}

func newKit(t *testing.T) (*testkit.Kit, *fakeGateway, *Service) {
	t.Helper()
	f := &fakeGateway{}
	var svc *Service
	k := testkit.New(t, func(mux *http.ServeMux, d *app.Deps) {
		h, err := crypto.NewHasher("test-pepper-0123456789")
		if err != nil {
			t.Fatal(err)
		}
		d.Hasher = h
		svc = &Service{Deps: d, DB: d.DB, Redis: d.Redis, Settings: d.Settings, Hasher: h, Inner: f, Now: d.Clock.Now}
		register(mux, d, svc)
	})
	f.k = k
	return k, f, svc
}

// 开通（隐私披露、幂等、专用 Key 不下发明文、不能重置）→ 发一轮（真实 Key 鉴权、用量标签、去掉浏览器 IP、SSE 转写、预估费用）
// → 网关拒绝转 error 事件 → 停用 / 删除后的处理 → 向量模型拒绝 → 查实际入账费用。
func TestPlaygroundFlow(t *testing.T) {
	k, f, _ := newKit(t)
	ctx := context.Background()
	seller := k.Seller(enum.KYCIndividual)
	k.Model("m1", "OpenAI", 1_000_000, 2_000_000)
	fx := k.Listing(seller.ID, "relay.example.com", "m1", enum.ListingListed, 2_000_000, 8_000_000, k.Clock.Now().Add(-time.Hour))
	var short string
	if err := k.D.DB.QueryRow(ctx, `SELECT short_code FROM listings WHERE id = $1`, fx.ListingID).Scan(&short); err != nil {
		t.Fatal(err)
	}
	f.listing = short
	var pid int64
	if err := k.D.DB.QueryRow(ctx, `SELECT current_price_id FROM listings WHERE id=$1`, fx.ListingID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	f.priceID = ids.Format(ids.ListingPrice, pid)
	u := k.User()

	// 未开通：发不了，状态里提示需要隐私披露确认
	var st KeyState
	if r := u.Do("GET", "/api/console/playground/key", nil); r.Status != 200 {
		t.Fatalf("key %d %s", r.Status, r.Body)
	} else {
		r.Decode(t, &st)
	}
	if st.Ready || st.Key != nil || !st.NeedsDisclosure || st.MaxParallel != 3 || st.HourlyLimit != 200 {
		t.Fatalf("state %+v", st)
	}
	chat := map[string]any{"model": "m1", "system": "你是助手", "messages": []map[string]string{{"role": "user", "content": "你好"}},
		"temperature": 0.5, "max_tokens": 64, "ref": "pg-test-1"}
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 409 {
		t.Fatalf("chat before enable %d %s", r.Status, r.Body)
	}
	if r := u.Do("POST", "/api/console/playground/key", map[string]any{}); r.Status != 400 || !strings.Contains(string(r.Body), "disclosure_ack") {
		t.Fatalf("enable without ack %d %s", r.Status, r.Body)
	}
	r := u.Do("POST", "/api/console/playground/key", map[string]any{"disclosure_ack": true})
	if r.Status != 200 {
		t.Fatalf("enable %d %s", r.Status, r.Body)
	}
	r.Decode(t, &st)
	if !st.Ready || st.Key == nil || !strings.HasPrefix(st.Key.KeyMasked, "sk-st-****") || strings.Contains(string(r.Body), "secret") {
		t.Fatalf("enabled %+v %s", st, r.Body)
	}
	first := st.Key.ID
	if r := u.Do("POST", "/api/console/playground/key", nil); r.Status != 200 {
		t.Fatalf("enable again %d", r.Status)
	} else if r.Decode(t, &st); st.Key.ID != first {
		t.Fatal("enable not idempotent")
	}
	if n := k.Count(`SELECT count(*) FROM api_keys WHERE user_id = $1 AND created_via = $2 AND name = 'Playground'`, u.ID, enum.KeyViaPlayground); n != 1 {
		t.Fatalf("playground keys %d", n)
	}
	kid, _ := ids.Parse(ids.APIKey, first)

	// 发一轮
	r = u.Do("POST", "/api/console/playground/chat", chat)
	if r.Status != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("chat %d %s", r.Status, r.Body)
	}
	evs := parseSSE(t, r.Body)
	names := []string{}
	text := ""
	for _, e := range evs {
		names = append(names, e.Name)
		if e.Name == "delta" {
			text += e.Data["c"].(string)
		}
	}
	if strings.Join(names, ",") != "start,delta,delta,done" || text != "连接成功" {
		t.Fatalf("events %v %q %s", names, text, r.Body)
	}
	done := evs[len(evs)-1].Data
	// 预估：(800 × 2 元 + 200 × 2 元 + 500 × 8 元) / 百万 = 0.006 元 = 6000 微元
	if done["listing"] != short || done["est_cost_micros"] != float64(6000) || done["finish_reason"] != "stop" ||
		done["usage"].(map[string]any)["cached_tokens"] != float64(200) || !strings.HasPrefix(done["request_id"].(string), "req_") {
		t.Fatalf("done %+v", done)
	}
	if f.last.uid != u.ID || f.last.tag != "playground" || f.last.ref != "pg-test-1" || f.last.ip != "" || f.last.body["stream"] != true {
		t.Fatalf("inner request %+v", f.last)
	}
	if msgs := f.last.body["messages"].([]any); len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("messages %+v", f.last.body)
	}

	// 同一挂牌在流式返回前已调价，预估仍用网关命中的版本。
	if _, err := k.D.DB.Exec(ctx, `UPDATE listing_prices SET effective_to=now()+interval '1 hour' WHERE id=$1`, pid); err != nil {
		t.Fatal(err)
	}
	future := ids.New()
	if _, err := k.D.DB.Exec(ctx, `INSERT INTO listing_prices(id,listing_id,price_in,price_out,price_cache_read,price_cache_write,effective_from)
        SELECT $1,listing_id,5000000,5000000,5000000,5000000,effective_to FROM listing_prices WHERE id=$2`, future, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := k.D.DB.Exec(ctx, `UPDATE listings SET current_price_id=$2 WHERE id=$1`, fx.ListingID, future); err != nil {
		t.Fatal(err)
	}
	chat["expected_price_id"] = f.priceID
	if r = u.Do("POST", "/api/console/playground/chat", chat); r.Status != 400 {
		t.Fatalf("guard requires pin: %d", r.Status)
	}
	chat["model"] = "m1@" + short
	r = u.Do("POST", "/api/console/playground/chat", chat)
	evs = parseSSE(t, r.Body)
	if f.last.expected != f.priceID || f.last.body["expected_price_id"] != nil || evs[len(evs)-1].Data["est_cost_micros"] != float64(6000) {
		t.Fatal(f.last, evs)
	}
	chat["model"] = "m1"
	delete(chat, "expected_price_id")

	// 网关拒绝（余额不足）→ error 事件，带改法与去处理
	poor := map[string]any{"model": "m-poor", "messages": []map[string]string{{"role": "user", "content": "hi"}}}
	r = u.Do("POST", "/api/console/playground/chat", poor)
	evs = parseSSE(t, r.Body)
	if r.Status != 200 || len(evs) != 1 || evs[0].Name != "error" || evs[0].Data["code"] != "insufficient_balance" || evs[0].Data["status"] != float64(402) ||
		evs[0].Data["help"] != "/wallet" {
		t.Fatalf("poor %d %s", r.Status, r.Body)
	}

	// 向量模型不进 Playground
	k.Model("emb-1", "OpenAI", 100_000, 0)
	k.Exec(`UPDATE models_catalog SET kind = 2 WHERE model_code = 'emb-1'`)
	if r := u.Do("POST", "/api/console/playground/chat", map[string]any{"model": "emb-1@abcdef", "messages": []map[string]string{{"role": "user", "content": "x"}}}); r.Status != 400 {
		t.Fatalf("embedding %d %s", r.Status, r.Body)
	}

	// 停用 → 409，提示去 API Key 页
	k.Exec(`UPDATE api_keys SET status = $2 WHERE id = $1`, kid, enum.KeyDisabled)
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 409 || !strings.Contains(string(r.Body), "api_keys") {
		t.Fatalf("disabled %d %s", r.Status, r.Body)
	}
	u.Do("GET", "/api/console/playground/key", nil).Decode(t, &st)
	if st.Ready || st.Blocked != "disabled" {
		t.Fatalf("disabled state %+v", st)
	}
	// 设了 IP 白名单 → 不发请求
	k.Exec(`UPDATE api_keys SET status = 1, ip_allowlist = '{10.0.0.0/8}' WHERE id = $1`, kid)
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 409 || !strings.Contains(string(r.Body), "IP") {
		t.Fatalf("ip limited %d %s", r.Status, r.Body)
	}
	// 删除后再开通：换一把新 Key（新盐），旧 Key 不复活；已确认过隐私披露，不用再确认
	k.Exec(`UPDATE api_keys SET status = $2, ip_allowlist = NULL WHERE id = $1`, kid, enum.KeyDeleted)
	st = KeyState{}
	u.Do("GET", "/api/console/playground/key", nil).Decode(t, &st)
	if st.Key != nil || st.NeedsDisclosure {
		t.Fatalf("deleted state %+v", st)
	}
	if r := u.Do("POST", "/api/console/playground/key", nil); r.Status != 200 {
		t.Fatalf("re-enable %d %s", r.Status, r.Body)
	} else if r.Decode(t, &st); st.Key == nil || st.Key.ID == first || !st.Ready {
		t.Fatalf("re-enabled %+v", st)
	}
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 200 || !strings.Contains(string(r.Body), "event: done") {
		t.Fatalf("after re-enable %d %s", r.Status, r.Body)
	}

	// 实际入账费用：按买家可见的请求 ID 合计重试；别人的、超过 2 天的不出现
	now := k.Clock.Now()
	ins := func(uid int64, call string, base any, cost, gift int64, state int16, at time.Time) {
		k.Exec(`INSERT INTO usage_records (id, litellm_call_id, base_request_id, user_id, model_code, usage_source, call_type, billing_state, request_time, source,
			buyer_cost, paid_by_gift, paid_by_cash_refundable) VALUES ($1, $2, $3, $4, 'm1', 1, 1, $5, $6, 1, $7::bigint, $8::bigint, $7::bigint - $8::bigint)`, ids.New(), call, base, uid, state, at, cost, gift)
	}
	ins(u.ID, "req_a.1", "req_a", 0, 0, enum.BillingFailed, now)
	ins(u.ID, "req_a.2", "req_a", 6000, 1000, enum.BillingCharged, now)
	ins(u.ID, "req_b", nil, 0, 0, enum.BillingBlocked, now)
	ins(seller.ID, "req_c", "req_c", 9, 0, enum.BillingCharged, now)
	var ch struct {
		Items []Charge `json:"items"`
	}
	r = u.Do("GET", "/api/console/playground/charges?ids=req_a,req_b,req_c,req_x", nil)
	r.Decode(t, &ch)
	got := map[string]Charge{}
	for _, c := range ch.Items {
		got[c.RequestID] = c
	}
	if len(got) != 2 || got["req_a"].BuyerCostMicros != 6000 || got["req_a"].PaidByGiftMicros != 1000 || !got["req_a"].Billed || got["req_b"].Billed {
		t.Fatalf("charges %+v", ch.Items)
	}
	// 已计费即结果已定；未计费的刚入账（后续尝试可能还在路上）不算定
	if !got["req_a"].Settled || got["req_b"].Settled {
		t.Fatalf("settled %+v", ch.Items)
	}
	// 失败的那次早已入账、但还有没入账的网关计量（后续尝试）：不算定；计量入账后才算定
	old := now.Add(-time.Minute)
	ins(u.ID, "req_d.1", "req_d", 0, 0, enum.BillingFailed, old)
	ins(u.ID, "req_e", nil, 0, 0, enum.BillingFailed, old)
	k.Exec(`INSERT INTO request_meters (request_id, model_code, created_at, user_id, base_request_id, attempt) VALUES ('req_d.2', 'm1', $1, $2, 'req_d', 2)`, now, u.ID)
	chargesOf := func() map[string]Charge {
		t.Helper()
		ch.Items = nil
		u.Do("GET", "/api/console/playground/charges?ids=req_d,req_e", nil).Decode(t, &ch)
		m := map[string]Charge{}
		for _, c := range ch.Items {
			m[c.RequestID] = c
		}
		return m
	}
	if g := chargesOf(); g["req_d"].Settled || g["req_d"].Billed || !g["req_e"].Settled || g["req_e"].Billed {
		t.Fatalf("pending meter %+v", ch.Items)
	}
	k.Exec(`UPDATE request_meters SET billed_at = now() WHERE request_id = 'req_d.2'`)
	if g := chargesOf(); !g["req_d"].Settled {
		t.Fatalf("meter billed %+v", ch.Items)
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = fmt.Sprintf("req_%d", i)
	}
	if r := u.Do("GET", "/api/console/playground/charges?ids="+strings.Join(many, ","), nil); r.Status != 400 {
		t.Fatalf("too many ids %d", r.Status)
	}
}

// 每小时次数上限。
func TestPlaygroundHourlyLimit(t *testing.T) {
	k, _, _ := newKit(t)
	k.Setting("playground_hourly_limit", "1")
	u := k.User()
	if r := u.Do("POST", "/api/console/playground/key", map[string]any{"disclosure_ack": true}); r.Status != 200 {
		t.Fatalf("enable %d %s", r.Status, r.Body)
	}
	chat := map[string]any{"model": "m1", "messages": []map[string]string{{"role": "user", "content": "hi"}}}
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 200 {
		t.Fatalf("first %d %s", r.Status, r.Body)
	}
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 429 {
		t.Fatalf("second %d %s", r.Status, r.Body)
	}
}

// 并发计数按调用开始时间失效（进程崩溃漏掉的释放不会让用户一直被挡），因并发被拒的尝试不占每小时次数；
// 网关换用备用模型时 start / done 事件带实际模型与原模型。
func TestPlaygroundConcurrencyLeakAndFallback(t *testing.T) {
	k, _, svc := newKit(t)
	ctx := context.Background()
	k.Setting("playground_hourly_limit", "2")
	u := k.User()
	if r := u.Do("POST", "/api/console/playground/key", map[string]any{"disclosure_ack": true}); r.Status != 200 {
		t.Fatalf("enable %d %s", r.Status, r.Body)
	}
	key := redisKey("pg", "concz", ids.Encode(u.ID))
	t.Cleanup(func() { svc.Redis.Del(context.Background(), key) })
	now := svc.now()
	// 3 个「漏掉」的并发格，开始时间在 innerTimeout 之前：视为已失效
	old := float64(now.Add(-innerTimeout - 2*time.Minute).UnixMilli())
	for i := 0; i < maxParallel; i++ {
		svc.Redis.ZAdd(ctx, key, redisZ(old, fmt.Sprintf("leak%d", i)))
	}
	chat := map[string]any{"model": "m-fb", "messages": []map[string]string{{"role": "user", "content": "hi"}}}
	r := u.Do("POST", "/api/console/playground/chat", chat)
	if r.Status != 200 {
		t.Fatalf("stale slots should expire: %d %s", r.Status, r.Body)
	}
	evs := parseSSE(t, r.Body)
	if evs[0].Name != "start" || evs[0].Data["model"] != "m-mini" || evs[0].Data["fallback_from"] != "m-fb" {
		t.Fatalf("start %+v", evs[0])
	}
	if d := evs[len(evs)-1]; d.Name != "done" || d.Data["model"] != "m-mini" || d.Data["fallback_from"] != "m-fb" {
		t.Fatalf("done %+v", d)
	}
	if n := svc.Redis.ZCard(ctx, key).Val(); n != 0 {
		t.Fatalf("slots after turn %d", n)
	}
	// 3 个进行中的（刚开始）：第 4 个被拒，且不占每小时次数
	for i := 0; i < maxParallel; i++ {
		svc.Redis.ZAdd(ctx, key, redisZ(float64(now.UnixMilli()), fmt.Sprintf("busy%d", i)))
	}
	for i := 0; i < 3; i++ {
		if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 429 || !strings.Contains(string(r.Body), "同时进行中") {
			t.Fatalf("parallel %d %s", r.Status, r.Body)
		}
	}
	svc.Redis.Del(ctx, key)
	// 每小时 2 次：上面成功 1 次，被拒的不算，所以还能再发 1 次
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 200 {
		t.Fatalf("hourly after rejected %d %s", r.Status, r.Body)
	}
	if r := u.Do("POST", "/api/console/playground/chat", chat); r.Status != 429 || !strings.Contains(string(r.Body), "每小时") {
		t.Fatalf("hourly limit %d %s", r.Status, r.Body)
	}
}

func redisKey(parts ...string) string { return redisx.Key(parts...) }

func redisZ(score float64, member string) redis.Z { return redis.Z{Score: score, Member: member} }
