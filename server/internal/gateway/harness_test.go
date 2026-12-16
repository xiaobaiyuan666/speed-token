package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
)

// ---- 测试夹具：隔离 schema + Redis db 15 + 网关 ----

type fx struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	rdb  *redis.Client
	d    *app.Deps
	g    *Gateway
	h    http.Handler
	kms  *crypto.LocalKMS
	keys *engine.UserKeys
	mod  *moderation.Fake // 内容安全假实现，测试看调用次数
}

func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Skipf("redis url: %v", err)
	}
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func newFx(t *testing.T, engineURL string) *fx {
	t.Helper()
	pool := dbtest.New(t)
	rdb := testRedis(t)
	kms, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	scoped := crypto.NewScoped(kms, crypto.PurposeEngineUserKey, crypto.PurposeContentHit)
	keys := engine.NewUserKeys(pool, scoped, time.Minute)
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	hasher, _ := crypto.NewHasher("gateway-test-pepper-0123456789")
	mod := moderation.NewFake()
	d := &app.Deps{
		Hasher:  hasher,
		Process: app.ProcAPI, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Config: &config.Config{EngineBaseURL: engineURL, GatewayTMax: 30 * time.Second, GatewayMaxBodyMB: 1},
		DB:     pool, Redis: rdb, Settings: settings.New(pool), Engine: engine.New(engineURL, ""),
		Encrypter: scoped, Opener: scoped, EngineKeys: keys,
		Sessions: auth.NewManager(rdb, ur, sr, false),
		// 内容安全（第 16 条两层）：词库只有 ST-MODERATION-HIT；护栏是假实现（ST-MODERATION-HIT 与 ST-GUARD-HIT 都命中），
		// f.mod 给测试计数。护栏模式默认 off，要测护栏的用例自己改 content_safety_guard_mode。
		Keyword: keyword.NewStatic(keyword.Word{Text: moderation.MarkerHit, Category: keyword.CatContraband}),
		Guard:   mod, GuardConfigured: true,
	}
	g := New(d)
	mux := http.NewServeMux()
	register(mux, d, g)
	mux.HandleFunc("/", httpx.NotFoundHandler)
	f := &fx{t: t, ctx: context.Background(), pool: pool, rdb: rdb, d: d, kms: kms, keys: keys, g: g, mod: mod,
		h: httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)}
	// 每个测试独立的计量流，避免与其他测试串数据
	meterStream = redisx.Key("gw", "meters", "test", strings.ToLower(ids.RandomToken(6)))
	t.Cleanup(func() { rdb.Del(context.Background(), meterStream) })
	return f
}

func (f *fx) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %s: %v", sql, err)
	}
}

var phoneSeq = time.Now().UnixNano() % 1_000_000

func (f *fx) user() int64 {
	f.t.Helper()
	id := ids.New()
	phoneSeq++
	f.exec(`INSERT INTO users (id, phone) VALUES ($1, $2)`, id, fmt.Sprintf("139%08d", phoneSeq))
	f.exec(`INSERT INTO wallets (user_id) VALUES ($1)`, id)
	return id
}

func (f *fx) wallet(uid, cash, gift int64) {
	f.t.Helper()
	f.exec(`UPDATE wallets SET cash_refundable = $2, gift = $3 WHERE user_id = $1`, uid, cash, gift)
}

type modelSpec struct {
	Code       string
	Aliases    []string
	MaxOutput  int64
	LowBalance int64
	Method     int16
}

func (f *fx) model(s modelSpec) {
	f.t.Helper()
	if s.Aliases == nil {
		s.Aliases = []string{}
	}
	if s.Method == 0 {
		s.Method = enum.CountTokenizer
	}
	var mo any
	if s.MaxOutput > 0 {
		mo = s.MaxOutput
	}
	f.exec(`INSERT INTO models_catalog (model_code, aliases, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read,
		ref_price_cache_write, count_method, max_output_tokens, low_balance_threshold) VALUES ($1,$2,$3,'test',1,1000000,2000000,500000,1000000,$4,$5,$6)`,
		s.Code, s.Aliases, "M "+s.Code, s.Method, mo, s.LowBalance)
	f.g.snaps.Invalidate()
}

type listingSpec struct {
	Model    string
	Seller   int64
	Protocol int16
	Official bool
	SelfOp   bool
	Weight   int
	Tier     int16
	PriceIn  int64
	PriceOut int64
	Blocked  bool
	Status   int16
	// AssetOwner 不为 0 时资产属于他、挂牌主体是 Seller（平台采购挂牌：主体是平台内部卖家，资产是供应商的）
	AssetOwner int64
}

type testListing struct {
	ID    int64
	Ext   string
	Short string
}

func (f *fx) listing(s listingSpec) testListing {
	f.t.Helper()
	if s.Protocol == 0 {
		s.Protocol = enum.ProtocolOpenAI
	}
	if s.Weight == 0 {
		s.Weight = 10
	}
	if s.Tier == 0 {
		s.Tier = enum.TierNormal
	}
	if s.PriceIn == 0 {
		s.PriceIn = 2_000_000
	}
	if s.PriceOut == 0 {
		s.PriceOut = 8_000_000
	}
	if s.Status == 0 {
		s.Status = enum.ListingListed
	}
	if s.SelfOp {
		f.exec(`INSERT INTO seller_profiles (user_id, status, is_self_operated) VALUES ($1, 2, true) ON CONFLICT (user_id) DO UPDATE SET is_self_operated = true`, s.Seller)
	}
	src := enum.SourceRelay
	var endpoint any
	host := "relay-" + strings.ToLower(ids.RandomToken(4)) + ".example.com"
	if s.Official {
		src = enum.SourceOfficial
		eid := ids.New()
		host = "api-" + strings.ToLower(ids.RandomToken(4)) + ".official.example.com"
		f.exec(`INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, status) VALUES ($1,'v',$2,$3,$4,'openai',2)`,
			eid, host, s.Protocol, "https://"+host)
		endpoint = eid
	}
	aid := ids.New()
	owner := s.Seller
	if s.AssetOwner != 0 {
		owner = s.AssetOwner
	}
	f.exec(`INSERT INTO assets (id, seller_id, name, base_url, base_host, protocol, source_tag, endpoint_id, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
		VALUES ($1,$2,'a',$3,$4,$5,$6,$7,'\x00','\x00','v1',$8)`, aid, owner, "https://"+host+"/v1", host, s.Protocol, src, endpoint, ids.RandomToken(8))
	lid := ids.New()
	short := strings.ToLower(ids.ShortCode())
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, weight, route_tier, engine_state,
		pause_reason) VALUES ($1,$2,$3,$4,'up',$5,$6,$7,$8,$9,$10,$11,$12)`,
		lid, aid, s.Seller, s.Model, s.Protocol, src, short, s.Status, s.Weight, s.Tier, enum.EngineActive, pauseReason(s.Status))
	pid := ids.New()
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1,$2,$3,$4,$3,$3, now() - interval '1 day')`, pid, lid, s.PriceIn, s.PriceOut)
	f.exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, lid, pid)
	if s.Blocked {
		f.exec(`INSERT INTO gateway_blocklist (id, scope, scope_id, reason) VALUES ($1, $2, $3, 'test')`, ids.New(), enum.BlockListing, lid)
	}
	f.g.snaps.Invalidate()
	return testListing{ID: lid, Ext: ids.Format(ids.Listing, lid), Short: short}
}

func pauseReason(st int16) any {
	if st == enum.ListingPaused {
		return "seller"
	}
	return nil
}

type keySpec struct {
	Status     int16
	QuotaLimit *int64
	QuotaUsed  int64
	Scope      []string
	Official   bool
	ExpiresAt  *time.Time
}

func (f *fx) key(uid int64, s keySpec) (string, int64) {
	f.t.Helper()
	secret := apikey.NewSecret()
	id := ids.New()
	if s.Status == 0 {
		s.Status = enum.KeyEnabled
	}
	rs := enum.RouteAny
	if s.Official {
		rs = enum.RouteOfficialOnly
	}
	f.exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail, quota_limit, quota_used, model_scope, route_source, expires_at, status)
		VALUES ($1,$2,'k',$3,'sk-st-',$4,$5,$6,$7,$8,$9,$10)`,
		id, uid, apikey.Hash(secret), crypto.Tail(secret, 4), s.QuotaLimit, s.QuotaUsed, s.Scope, rs, s.ExpiresAt, s.Status)
	return secret, id
}

// engineKey 模拟 user.create 已完成：写一把已注册的引擎 Key。
func (f *fx) engineKey(uid int64) string {
	f.t.Helper()
	k := engine.KeyPrefix + "eng" + ids.RandomToken(20)
	env := crypto.NewEnvelope(f.kms)
	sealed, err := env.SealFor(f.ctx, crypto.PurposeEngineUserKey, []byte(k), engine.UserKeyAAD(uid))
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO engine_user_keys (user_id, key_cipher, dek_wrapped, kek_version, key_tail, engine_key_hash, state, registered_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7, now())`, uid, sealed.Ciphertext, sealed.WrappedDEK, sealed.KEKVersion, crypto.Tail(k, 4),
		engine.EngineKeyHash(k), enum.EngineKeyRegistered)
	return k
}

// buyer 建一个有余额、有引擎 Key、有平台 Key 的买家。
func (f *fx) buyer(cash int64, ks keySpec) (uid int64, secret string, keyID int64, engKey string) {
	uid = f.user()
	f.wallet(uid, cash, 0)
	engKey = f.engineKey(uid)
	secret, keyID = f.key(uid, ks)
	return
}

type resp struct {
	Status int
	Header http.Header
	Body   string
}

func (r resp) code() string {
	var v struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(r.Body), &v)
	return v.Error.Code
}

func (f *fx) do(method, path string, body any, hdr map[string]string) resp {
	f.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		bb, _ := json.Marshal(b)
		rd = bytes.NewReader(bb)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return resp{Status: rec.Code, Header: rec.Header(), Body: rec.Body.String()}
}

func bearer(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

func chatBody(model string, extra map[string]any) map[string]any {
	b := map[string]any{"model": model, "messages": []map[string]any{{"role": "user", "content": "你好，hello world 123"}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func msgBody(model string, extra map[string]any) map[string]any {
	b := map[string]any{"model": model, "max_tokens": 64, "messages": []map[string]any{{"role": "user", "content": "hello"}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// flush 把计量流落表并返回 base_request_id 对应的记录（按 attempt 排序）。
func (f *fx) meters(base string) []map[string]any {
	f.t.Helper()
	if _, err := FlushMeters(f.ctx, f.pool, f.rdb, "test"); err != nil {
		f.t.Fatalf("flush: %v", err)
	}
	rows, err := f.pool.Query(f.ctx, `SELECT request_id, attempt, listing_id, model_code, call_type, is_stream, in_count, out_count, count_method,
		count_skipped, usage_seen, upstream_in, upstream_out, upstream_cache_read, upstream_cache_write, engine_cost_raw, content_forwarded,
		client_disconnected, status_code, error_code, user_id, api_key_id, pinned, restricted, protocol_converted, max_tokens_capped, ttft_ms,
		overhead_in, overhead_bearer, in_uncalibrated, out_uncalibrated, group_failed, fallback_listing_id
		FROM request_meters WHERE base_request_id = $1 ORDER BY attempt`, base)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			f.t.Fatal(err)
		}
		m := map[string]any{}
		for i, fd := range rows.FieldDescriptions() {
			m[fd.Name] = vals[i]
		}
		out = append(out, m)
	}
	return out
}

func num(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int:
		return int64(x)
	}
	return -1
}

// ---- 假引擎：按 LiteLLM 1.108.5 的外形应答 ----

const fakeAnswer = "这是假引擎的回答。The quick brown fox jumps over the lazy dog."

type fakeReq struct {
	Path   string
	Header http.Header
	Body   map[string]json.RawMessage
	Model  string
}

type fakeEngine struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	groups    map[string][]string // 统一模型名 → 挂牌 ID（组名请求取第一个）
	behavior  map[string]string   // 挂牌 ID → ok / e500 / e429 / budget / e401 / midfail / firsterr / inflate / nousage
	keys      map[string]bool     // 合法的引擎 Key
	reqs      []fakeReq
	cancelled int
	answer    []string // 非空时用它代替固定回答（流式逐片发；内容安全测输出命中）
}

// setAnswer 让之后的回答换成 parts（流式每片一个分片，非流式拼起来）。
func (fe *fakeEngine) setAnswer(parts ...string) { fe.mu.Lock(); fe.answer = parts; fe.mu.Unlock() }

// parts 返回当前回答分片（没设时为 def）。
func (fe *fakeEngine) parts(def ...string) []string {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if len(fe.answer) > 0 {
		return append([]string(nil), fe.answer...)
	}
	return def
}

func newFakeEngine(t *testing.T) *fakeEngine {
	fe := &fakeEngine{t: t, groups: map[string][]string{}, behavior: map[string]string{}, keys: map[string]bool{}}
	fe.srv = httptest.NewServer(http.HandlerFunc(fe.serve))
	t.Cleanup(fe.srv.Close)
	return fe
}

func (fe *fakeEngine) add(model string, l testListing, behavior string) {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	fe.groups[model] = append(fe.groups[model], l.Ext)
	fe.behavior[l.Ext] = behavior
}

func (fe *fakeEngine) allowKey(k string) { fe.mu.Lock(); fe.keys[k] = true; fe.mu.Unlock() }

func (fe *fakeEngine) requests() []fakeReq {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	return append([]fakeReq(nil), fe.reqs...)
}

func (fe *fakeEngine) last() fakeReq {
	r := fe.requests()
	if len(r) == 0 {
		fe.t.Fatal("fake engine got no request")
	}
	return r[len(r)-1]
}

func writeJSONErr(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"message":%q,"type":%q,"param":null,"code":"%d"}}`, msg, typ, status)
}

func (fe *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]json.RawMessage
	_ = json.Unmarshal(raw, &body)
	var model string
	_ = json.Unmarshal(body["model"], &model)
	fe.mu.Lock()
	fe.reqs = append(fe.reqs, fakeReq{Path: r.URL.Path, Header: r.Header.Clone(), Body: body, Model: model})
	okKey := fe.keys[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	listing := model
	if ls, ok := fe.groups[model]; ok {
		listing = ls[0]
	}
	beh, known := fe.behavior[listing]
	fe.mu.Unlock()

	// 引擎和上游会带一堆不该透传的头
	w.Header().Set("x-litellm-call-id", r.Header.Get("x-litellm-call-id"))
	w.Header().Set("x-litellm-key-spend", "0.5")
	w.Header().Set("Server", "uvicorn")
	w.Header().Set("X-Upstream-Host", "secret.internal")
	if !okKey {
		writeJSONErr(w, 401, "auth_error", "Authentication Error SECRET-INTERNAL-DETAIL")
		return
	}
	if !known {
		writeJSONErr(w, 400, "invalid_request_error", "Invalid model name SECRET-INTERNAL-DETAIL")
		return
	}
	if beh != "e500nohdr" {
		w.Header().Set("x-litellm-model-id", listing)
	}
	w.Header().Set("x-litellm-response-cost", "0.000123")
	// 引擎 v1.108.5 的计时头（网关算 st_gateway_engine_overhead_seconds 用）：总 5 毫秒，其中引擎自身 1 毫秒
	w.Header().Set("x-litellm-response-duration-ms", "5.0")
	w.Header().Set("x-litellm-overhead-duration-ms", "1.0")
	switch beh {
	case "e500nohdr": // 整组失败：引擎错误响应不带 x-litellm-model-id（2026-11-12 真实上游联调所见）
		writeJSONErr(w, 500, "internal_server_error", "LiteLLM: model group failed SECRET-INTERNAL-DETAIL")
		return
	case "e500":
		writeJSONErr(w, 500, "internal_server_error", "litellm.InternalServerError: upstream SECRET-INTERNAL-DETAIL")
		return
	case "e429":
		writeJSONErr(w, 429, "rate_limit_error", "rate limited SECRET-INTERNAL-DETAIL")
		return
	case "budget":
		writeJSONErr(w, 422, "budget_exceeded", "ExceededBudget: User=usr_x over budget SECRET-INTERNAL-DETAIL")
		return
	case "e401":
		writeJSONErr(w, 401, "auth_error", "invalid key SECRET-INTERNAL-DETAIL")
		return
	}
	var stream bool
	_ = json.Unmarshal(body["stream"], &stream)
	mult := 1
	if beh == "inflate" {
		mult = 3
	}
	if r.URL.Path == "/v1/messages" {
		fe.serveMessages(w, model, stream, beh, mult)
		return
	}
	if beh == "slow" {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 100; i++ {
			select {
			case <-r.Context().Done():
				fe.mu.Lock()
				fe.cancelled++
				fe.mu.Unlock()
				return
			case <-time.After(30 * time.Millisecond):
			}
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tick %d \"}}]}\n\n", i)
			w.(http.Flusher).Flush()
		}
		return
	}
	fe.serveChat(w, model, body, stream, beh, mult)
}

// serveChat 按 LiteLLM 外形回 chat：model 回请求里的 model（定向调用时是挂牌 ID），另带 LiteLLM / 上游加的非标准字段
// （provider_specific_fields、metadata，见 real-ds-result.json），网关应改写 / 删掉。
func (fe *fakeEngine) serveChat(w http.ResponseWriter, model string, body map[string]json.RawMessage, stream bool, beh string, mult int) {
	usage := map[string]any{"prompt_tokens": 12 * mult, "completion_tokens": 20 * mult, "total_tokens": 32 * mult,
		"prompt_tokens_details": map[string]any{"cached_tokens": 2}}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-1", "object": "chat.completion", "model": model,
			"created":   json.RawMessage(orNull(body["seed"])), // 标准字段回显大整数：改写响应体时数字不能失真
			"seed_echo": json.RawMessage(orNull(body["seed"])), "metadata": map[string]any{"weight_version": "default"},
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": strings.Join(fe.parts(fakeAnswer), "")},
				"finish_reason": "stop", "provider_specific_fields": map[string]any{"matched_stop": nil}}},
			"usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	send := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s); fl.Flush() }
	if beh == "empty-stream" {
		fmt.Fprint(w, ": keepalive\n\n")
		return
	}
	if beh == "firsterr" {
		send(`{"error":{"message":"litellm.APIError: SECRET-INTERNAL-DETAIL","type":"api_error","code":"500"}}`)
		return
	}
	parts := fe.parts("这是假引擎", "的回答。", "The quick ", "brown fox ", "jumps over the lazy dog.")
	for i, p := range parts {
		if beh == "midfail" && i == 2 {
			send(`{"error":{"message":"litellm.APIError: mid-stream SECRET-INTERNAL-DETAIL","type":"api_error","code":"500"}}`)
			return
		}
		b, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": p, "provider_specific_fields": nil}}}})
		send(string(b))
	}
	if beh == "early-eof" {
		return
	}
	if beh == "choice-eof" {
		send(`{"choices":[{"index":1,"delta":{"content":"unfinished"}}]}`)
	}
	send(`{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)
	if beh == "usage-eof" {
		send(`{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":6,"completion_tokens":11,"total_tokens":17}}`)
		return
	}
	if beh == "choice-eof" || beh == "reason-only" {
		return
	}
	var so struct {
		IncludeUsage bool `json:"include_usage"`
	}
	_ = json.Unmarshal(body["stream_options"], &so)
	if so.IncludeUsage && beh != "nousage" {
		b, _ := json.Marshal(map[string]any{"id": "c", "object": "chat.completion.chunk", "model": model, "choices": []any{}, "usage": usage})
		send(string(b))
	}
	send("[DONE]")
}

func orNull(b json.RawMessage) []byte {
	if len(b) == 0 {
		return []byte("null")
	}
	return b
}

func (fe *fakeEngine) serveMessages(w http.ResponseWriter, model string, stream bool, beh string, mult int) {
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": model,
			"provider_specific_fields": map[string]any{"x": 1},
			"content":                  []any{map[string]any{"type": "text", "text": strings.Join(fe.parts(fakeAnswer), "")}}, "stop_reason": "end_turn",
			"usage": map[string]any{"input_tokens": 5 * mult, "output_tokens": 20 * mult, "cache_read_input_tokens": 3, "cache_creation_input_tokens": 4}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	ev := func(name, data string) { fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data); fl.Flush() }
	ev("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","model":%q,"usage":{"input_tokens":%d,"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":4}}}`, model, 5*mult))
	ev("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	for i, p := range fe.parts("这是假引擎", "的回答。", "The quick brown fox") {
		if beh == "midfail" && i == 1 {
			ev("error", `{"type":"error","error":{"type":"api_error","message":"SECRET-INTERNAL-DETAIL"}}`)
			return
		}
		b, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": p}})
		ev("content_block_delta", string(b))
	}
	if beh == "early-eof" {
		return
	}
	ev("content_block_stop", `{"type":"content_block_stop","index":0}`)
	ev("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":%d}}`, 20*mult))
	ev("message_stop", `{"type":"message_stop"}`)
}

// session 建用户会话，返回 cookie 与 CSRF。
func (f *fx) session(uid int64) ([]*http.Cookie, string) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	s, err := f.d.Sessions.Create(f.ctx, rec, f.d.Sessions.User, uid, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = f.d.Sessions.DestroyAll(context.Background(), f.d.Sessions.User, uid) })
	return rec.Result().Cookies(), s.CSRF
}

func (f *fx) console(method, path string, body any, ck []*http.Cookie, csrf string) resp {
	f.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range ck {
		req.AddCookie(c)
	}
	if csrf != "" {
		req.Header.Set(auth.CSRFHeader, csrf)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return resp{Status: rec.Code, Header: rec.Header(), Body: rec.Body.String()}
}
