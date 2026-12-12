package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestReadBodyUsage(t *testing.T) {
	cases := []struct {
		name string
		body string
		want Usage
	}{
		{"openai 普通", `{"id":"x","usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`,
			Usage{InputTokens: 10, OutputTokens: 20}},
		{"openai 缓存读 + 推理", `{"usage":{"prompt_tokens":100,"completion_tokens":50,"prompt_tokens_details":{"cached_tokens":60},"completion_tokens_details":{"reasoning_tokens":30}}}`,
			Usage{InputTokens: 40, OutputTokens: 50, CacheReadTokens: 60, ReasoningTokens: 30}},
		{"LiteLLM 转换的 Anthropic 上游（prompt 含缓存读写）", `{"usage":{"prompt_tokens":1150,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":1000,"cache_creation_tokens":100},"cache_read_input_tokens":1000,"cache_creation_input_tokens":100}}`,
			Usage{InputTokens: 50, OutputTokens: 7, CacheReadTokens: 1000, CacheWriteTokens: 100}},
		{"anthropic messages", `{"type":"message","usage":{"input_tokens":12,"output_tokens":34,"cache_read_input_tokens":500,"cache_creation_input_tokens":40}}`,
			Usage{InputTokens: 12, OutputTokens: 34, CacheReadTokens: 500, CacheWriteTokens: 40}},
		{"null 数字", `{"usage":{"prompt_tokens":5,"completion_tokens":null,"prompt_tokens_details":null}}`,
			Usage{InputTokens: 5}},
	}
	for _, c := range cases {
		got, ok := ReadBodyUsage([]byte(c.body))
		if !ok || got != c.want {
			t.Errorf("%s: got %+v ok=%v, want %+v", c.name, got, ok, c.want)
		}
	}
	for _, b := range []string{`{"id":"x"}`, `{"usage":null}`, `not json`, `{"usage":{}}`} {
		if _, ok := ReadBodyUsage([]byte(b)); ok {
			t.Errorf("%s 不应读到 usage", b)
		}
	}
}

func TestStreamUsageChat(t *testing.T) {
	s := NewStreamUsage(enum.CallChat)
	for _, d := range []string{
		`{"choices":[{"delta":{"content":"hi"}}],"usage":null}`,
		`{"choices":[{"delta":{}, "finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}}`,
		`[DONE]`,
	} {
		s.Feed(SSEEvent{Data: []byte(d)})
	}
	u, ok := s.Result()
	if !ok || u != (Usage{InputTokens: 5, OutputTokens: 3, CacheReadTokens: 4}) {
		t.Fatalf("%+v %v", u, ok)
	}
	if _, ok := NewStreamUsage(enum.CallChat).Result(); ok {
		t.Fatal("没有 usage 分片时应返回 false")
	}
}

func TestStreamUsageMessages(t *testing.T) {
	s := NewStreamUsage(enum.CallMessages)
	feed := func(ev, d string) { s.Feed(SSEEvent{Event: ev, Data: []byte(d)}) }
	feed("message_start", `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":25,"cache_creation_input_tokens":10,"cache_read_input_tokens":200,"output_tokens":1}}}`)
	if _, ok := s.Result(); ok {
		t.Fatal("只有 message_start 不算拿到 usage")
	}
	feed("content_block_delta", `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`)
	feed("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`)
	feed("message_stop", `{"type":"message_stop"}`)
	u, ok := s.Result()
	if !ok || u != (Usage{InputTokens: 25, OutputTokens: 42, CacheReadTokens: 200, CacheWriteTokens: 10}) {
		t.Fatalf("%+v %v", u, ok)
	}
}

func TestReadResponseUsageHeaders(t *testing.T) {
	c := New("http://engine", "")
	h := http.Header{}
	h.Set(HeaderCallID, "req_1")
	h.Set(HeaderModelID, "lst_abc")
	h.Set(HeaderResponseCost, "0.00021")
	ev, ok := c.ReadResponseUsage(h, enum.CallChat, []byte(`{"usage":{"prompt_tokens":4,"completion_tokens":20}}`), nil)
	if !ok || ev.CallID != "req_1" || ev.ListingID != "lst_abc" || ev.EngineCost != "0.00021" || ev.Usage.OutputTokens != 20 || ev.Stream {
		t.Fatalf("%+v", ev)
	}
	if c.CallIDHeader() != "x-litellm-call-id" || ResolveListing(h) != "lst_abc" {
		t.Fatal("headers")
	}
}

func TestParseUsagePushSample(t *testing.T) {
	raw, err := os.ReadFile("testdata/sample-callback.json")
	if err != nil {
		t.Fatal(err)
	}
	body := append(append([]byte("["), raw...), ']') // 实测的 json_array 是数组，样例里存的是单条
	evs, err := ParseUsagePush(body)
	if err != nil || len(evs) != 1 {
		t.Fatalf("%v %d", err, len(evs))
	}
	ev := evs[0]
	if ev.CallID != "57560249-df1a-4923-8467-f5dee304bcfa" || ev.ListingID != "lst-a-1bd9f2" || ev.ModelGroup != "st-gpt-4o-1bd9f2" ||
		ev.EngineUserID != "u-1bd9f2" || ev.CallType != enum.CallChat || !ev.Success || !ev.HasUsage ||
		ev.Usage != (Usage{InputTokens: 4, OutputTokens: 20}) || ev.EngineCost != "0.00021" || ev.StartTime == nil || ev.Source != "callback" ||
		len(ev.EngineKeyHash) != 64 || ev.ResponseID != "chatcmpl-mock-000025" {
		t.Fatalf("%+v", ev)
	}
	// 正文不进结果：重新编码后不含样例里的问答内容
	b, _ := json.Marshal(evs)
	if strings.Contains(string(b), "mockupstream 的固定回答") || strings.Contains(string(b), "介绍你自己") || strings.Contains(string(b), "messages") {
		t.Fatalf("正文泄漏: %s", b)
	}
	// 单个对象 / ndjson 也接受；call id 为空的跳过
	evs, err = ParseUsagePush([]byte(`{"litellm_call_id":"a","call_type":"anthropic_messages","status":"failure"}` + "\n" + `{"litellm_call_id":""}`))
	if err != nil || len(evs) != 1 || evs[0].CallType != enum.CallMessages || evs[0].Success || evs[0].HasUsage {
		t.Fatalf("%v %+v", err, evs)
	}
	if _, err := ParseUsagePush([]byte(`garbage`)); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSpendLogEvent(t *testing.T) {
	l := SpendLog{RequestID: "chatcmpl-1", CallID: "req_2", CallType: "acompletion", Status: "success", ModelID: "lst_x",
		User: "usr_y", Spend: 0.5, PromptTokens: 100, CompletionTokens: 10, StartTime: time.Unix(100, 0).UTC(), EndTime: time.Unix(101, 0).UTC(),
		UsageObject: json.RawMessage(`{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":30}}`)}
	ev := l.Event()
	if ev.Usage != (Usage{InputTokens: 70, OutputTokens: 10, CacheReadTokens: 30}) || ev.Source != "spendlogs" || ev.EngineCost != "0.5" {
		t.Fatalf("%+v", ev)
	}
	l.UsageObject = nil
	if ev := l.Event(); ev.Usage.InputTokens != 100 || !ev.HasUsage {
		t.Fatalf("fallback columns: %+v", ev)
	}
}

func TestTranslateError(t *testing.T) {
	cases := []struct {
		status int
		body   string
		code   httpx.Code
		budget bool
		alert  bool
	}{
		{422, `{"error":{"message":"ExceededBudget: User=usr_1 over budget. Spend=1, Budget=0","type":"budget_exceeded","param":null,"code":"422"}}`, httpx.CodeInsufficientBalance, true, false},
		{422, `{"error":{"message":"bad","type":"unprocessable"}}`, httpx.CodeInvalidRequest, false, false},
		{401, `{"error":{"message":"Authentication Error, sk-st-xxx","type":"auth_error"}}`, httpx.CodeInvalidAPIKey, false, true},
		// 卖家上游 401 / 403（LiteLLM 透传 provider 异常）：上游故障，不告警
		{401, `{"error":{"message":"OpenAIException - invalid key","type":"authentication_error","code":"401"}}`, httpx.CodeUpstreamError, false, false},
		{403, `{"error":{"message":"AnthropicException - forbidden","type":"permission_denied_error"}}`, httpx.CodeUpstreamError, false, false},
		// 引擎等上游超时
		{408, `{"error":{"message":"litellm.Timeout: Request timed out","type":"invalid_request_error","code":"408"}}`, httpx.CodeUpstreamError, false, false},
		{429, `{"error":{"message":"upstream says slow down: http://10.0.0.1","type":"rate_limit"}}`, httpx.CodeRateLimitExceeded, false, false},
		{500, `{"error":{"message":"litellm.InternalServerError: <上游原文> secret-host.internal"}}`, httpx.CodeUpstreamError, false, false},
		{503, `{"error":{"message":"No deployments available for selected model"}}`, httpx.CodeNoAvailableChannel, false, false},
		{400, `{"error":{"message":"invalid param x"}}`, httpx.CodeInvalidRequest, false, false},
		{502, `<html>bad gateway</html>`, httpx.CodeUpstreamError, false, false},
	}
	for _, c := range cases {
		g := TranslateError(c.status, []byte(c.body))
		if g.Code != c.code || g.BudgetExceeded != c.budget || g.Alert != c.alert || g.Status != c.code.Status() {
			t.Errorf("%d %s → %+v", c.status, c.body, g)
		}
		// 给买家的文案是固定的，不含任何原文
		if g.Message == "" || strings.Contains(g.Message, "usr_1") || strings.Contains(g.Message, "上游原文") || strings.Contains(g.Message, "10.0.0.1") {
			t.Errorf("message leaks: %q", g.Message)
		}
		if b, _ := json.Marshal(g); strings.Contains(string(b), "secret-host") {
			t.Errorf("Internal 不应被 JSON 编码: %s", b)
		}
	}

	g, ok := TranslateStreamError(SSEEvent{Data: []byte(`{"error":{"message":"upstream boom http://169.254.169.254","type":"None","code":"500"}}`)})
	if !ok || g.Code != httpx.CodeUpstreamError || strings.Contains(g.Message, "169.254") {
		t.Fatalf("stream err: %+v %v", g, ok)
	}
	g, ok = TranslateStreamError(SSEEvent{Event: "error", Data: []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"x"}}`)})
	if !ok || g.Code != httpx.CodeRateLimitExceeded {
		t.Fatalf("anthropic stream err: %+v %v", g, ok)
	}
	if _, ok := TranslateStreamError(SSEEvent{Data: []byte(`{"choices":[{"delta":{"content":"error"}}]}`)}); ok {
		t.Fatal("普通分片被当成错误")
	}
	if _, ok := TranslateStreamError(SSEEvent{Data: []byte(`[DONE]`)}); ok {
		t.Fatal("[DONE] 被当成错误")
	}
}

// fakeEngine 模拟 LiteLLM 的 /user/*、/key/info、/key/generate。
type fakeEngine struct {
	mu        sync.Mutex
	users     map[string]bool
	keys      map[string]string // key → user
	generates int
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer mk" {
		w.WriteHeader(401)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/user/info":
		uid := r.URL.Query().Get("user_id")
		if !f.users[uid] {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"detail":{"error":"User not found"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"user_id":"` + uid + `","user_info":{"user_id":"` + uid + `","max_budget":0,"spend":0}}`))
	case "/user/new":
		f.users[body["user_id"].(string)] = true
		_, _ = w.Write([]byte(`{}`))
	case "/key/info":
		if _, ok := f.keys[r.URL.Query().Get("key")]; !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"message":"Key not found in database","type":"not_found_error","code":"404"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"key":"x","info":{}}`))
	case "/key/generate":
		k := body["key"].(string)
		if body["models"] != nil || body["max_budget"] != nil {
			w.WriteHeader(400)
			return
		}
		f.keys[k] = body["user_id"].(string)
		f.generates++
		_ = json.NewEncoder(w).Encode(map[string]string{"key": k, "token": EngineKeyHash(k)})
	default:
		w.WriteHeader(404)
	}
}

func TestProvisionBuyerAndUserKeys(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	fe := &fakeEngine{users: map[string]bool{}, keys: map[string]string{}}
	srv := httptest.NewServer(fe)
	defer srv.Close()
	c := New(srv.URL, "mk")

	kms, err := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	if err != nil {
		t.Fatal(err)
	}
	worker := crypto.NewEnvelope(kms)
	api := crypto.NewScoped(kms, crypto.PurposeEngineUserKey)

	uid := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, uid, "1380000"+ids.RandomToken(3)); err != nil {
		t.Fatal(err)
	}
	keys := NewUserKeys(pool, api, time.Minute)
	if _, err := keys.Get(ctx, uid); !errors.Is(err, ErrUserKeyNotReady) {
		t.Fatalf("before provision: %v", err)
	}

	if err := ProvisionBuyer(ctx, c, pool, worker, uid); err != nil {
		t.Fatal(err)
	}
	// 重放幂等：不重复注册、不换 Key
	if err := ProvisionBuyer(ctx, c, pool, worker, uid); err != nil {
		t.Fatal(err)
	}
	if fe.generates != 1 || !fe.users[ids.Format(ids.User, uid)] {
		t.Fatalf("generates=%d users=%v", fe.generates, fe.users)
	}
	k, err := keys.Get(ctx, uid)
	if err != nil || !strings.HasPrefix(k, KeyPrefix) || fe.keys[k] != ids.Format(ids.User, uid) {
		t.Fatalf("api get: %q %v", k, err)
	}
	var hash string
	var state int16
	_ = pool.QueryRow(ctx, `SELECT engine_key_hash, state FROM engine_user_keys WHERE user_id = $1`, uid).Scan(&hash, &state)
	if hash != EngineKeyHash(k) || state != enum.EngineKeyRegistered {
		t.Fatalf("row hash/state %s %d", hash, state)
	}
	// 引擎重建后 Key 丢了：重放会重新注册同一把
	delete(fe.keys, k)
	if err := ProvisionBuyer(ctx, c, pool, worker, uid); err != nil || fe.generates != 2 || fe.keys[k] == "" {
		t.Fatalf("re-register: %v %d", err, fe.generates)
	}
	// api 进程不能用这把权限解别的用途；没有完整 Decrypter 不能 Provision
	if err := ProvisionBuyer(ctx, c, pool, nil, uid); !errors.Is(err, crypto.ErrDecryptNotPermitted) {
		t.Fatalf("nil decrypter: %v", err)
	}
}
