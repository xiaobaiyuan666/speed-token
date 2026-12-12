package gateway

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 不需要数据库的单元测试：计数器、SSE 切分、请求体清洗、计量比对、错误体。

func TestCounterCategoriesAndStreamingSplit(t *testing.T) {
	c := NewCounter(Coef{CJK: 1, Word: 1, Digit: 1, Symbol: 1, PerMessage: 0.0001, Base: 0.0001})
	c.Add("你好 hello world 12345 !")
	// 2 CJK + 2 词 + 2 数字组 + 1 符号 = 7
	if got := c.Tokens(); got != 7 {
		t.Fatalf("tokens = %d, want 7", got)
	}
	// 分片喂入不重复计词和数字
	whole := NewCounter(DefaultCoef)
	whole.Add("The quick brown fox 1234567 中文测试")
	split := NewCounter(DefaultCoef)
	for _, p := range []string{"The qu", "ick bro", "wn fox 123", "4567 中", "文测试"} {
		split.Add(p)
	}
	if whole.Tokens() != split.Tokens() {
		t.Fatalf("split %d != whole %d", split.Tokens(), whole.Tokens())
	}
}

func TestCountInputsSkipNonText(t *testing.T) {
	var body map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"x"}}]}],
		"tools":[{"type":"function","function":{"name":"f"}}]}`), &body)
	c := NewCounter(DefaultCoef)
	countChatInput(c, body)
	if !c.Skipped() || c.Tokens() == 0 {
		t.Fatalf("chat: skipped=%v tokens=%d", c.Skipped(), c.Tokens())
	}
	body = nil // 复用 map 会留下上一段的 tools 键
	_ = json.Unmarshal([]byte(`{"system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":[{"type":"text","text":"hi"},
		{"type":"tool_result","content":"result text"}]}]}`), &body)
	c = NewCounter(DefaultCoef)
	countMessagesInput(c, body)
	if c.Skipped() || c.Tokens() < 4 {
		t.Fatalf("messages: skipped=%v tokens=%d", c.Skipped(), c.Tokens())
	}
}

func TestCountOutputs(t *testing.T) {
	c := newOutCounter(DefaultCoef)
	countChatOutput(c, []byte(`{"choices":[{"message":{"content":"hello there","tool_calls":[{"function":{"name":"get","arguments":"{\"a\":1}"}}]}}]}`))
	if c.Tokens() < 3 {
		t.Fatalf("chat out %d", c.Tokens())
	}
	c = newOutCounter(DefaultCoef)
	if !countMessagesEvent(c, []byte(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`)) {
		t.Fatal("delta not counted")
	}
	if countMessagesEvent(c, []byte(`{"type":"message_delta","usage":{"output_tokens":3}}`)) {
		t.Fatal("message_delta is not content")
	}
	if !countChatChunk(c, []byte(`{"choices":[{"delta":{"content":"x"}}]}`)) || countChatChunk(c, []byte(`{"choices":[],"usage":{"prompt_tokens":1}}`)) {
		t.Fatal("chat chunk content detection")
	}
}

func TestSSEReader(t *testing.T) {
	in := ": keepalive\n\nevent: message_start\ndata: {\"a\":1}\n\ndata: line1\ndata: line2\n\n\n\ndata: [DONE]"
	rd := &sseReader{br: bufio.NewReader(strings.NewReader(in)), maxEvent: 1 << 10}
	ev, err := rd.next()
	if err != nil || string(ev.raw) != ": keepalive\n\n" || len(ev.data) != 0 {
		t.Fatalf("comment: %q %v", ev, err)
	}
	ev, _ = rd.next()
	if ev.event != "message_start" || string(ev.data) != `{"a":1}` {
		t.Fatalf("event: %+v", ev)
	}
	ev, _ = rd.next()
	if string(ev.data) != "line1\nline2" {
		t.Fatalf("multiline: %q", ev.data)
	}
	ev, err = rd.next()
	if err != nil || string(ev.data) != "[DONE]" || !strings.HasSuffix(string(ev.raw), "\n\n") {
		t.Fatalf("eof event: %q %v", ev.raw, err)
	}
	if _, err := rd.next(); err == nil {
		t.Fatal("want EOF")
	}
	big := "data: " + strings.Repeat("x", 2000) + "\n\n"
	rd = &sseReader{br: bufio.NewReaderSize(strings.NewReader(big), 1<<10+16), maxEvent: 1 << 10}
	if _, err := rd.next(); err != errChunkTooLarge {
		t.Fatalf("want too large, got %v", err)
	}
}

func TestBuildBodyStripsAndPreservesNumbers(t *testing.T) {
	x := &exchange{ct: enum.CallChat, stream: true, model: &Model{Code: "m1", MaxTokensKey: "max_tokens"}}
	raw := `{"model":"m1@abcdef","seed":12345678901234567890,"messages":[],"api_base":"http://evil","metadata":{"user_id":"u"},
		"user":"u1","litellm_logging_obj":1,"num_retries":5,"extra_headers":{"x":"y"},"input_cost_per_token":0,"stream":true,
		"stream_options":{"foo":1},"tools":[{"n":1.0}]}`
	_ = json.Unmarshal([]byte(raw), &x.body)
	capped := int64(77)
	x.capped = &capped
	b, err := x.buildBody(target{listing: &Listing{Ext: "lst_abc"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, bad := range []string{"api_base", "metadata", `"user"`, "litellm_logging_obj", "extra_headers", "input_cost_per_token", "evil"} {
		if strings.Contains(s, bad) {
			t.Fatalf("not stripped %s: %s", bad, s)
		}
	}
	for _, want := range []string{`"seed":12345678901234567890`, `"model":"lst_abc"`, `"num_retries":0`, `"include_usage":true`, `"foo":1`,
		`"max_tokens":77`, `"n":1.0`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s: %s", want, s)
		}
	}
	// 组名请求不注入 num_retries
	x.capped = nil
	b, _ = x.buildBody(target{}, nil)
	if strings.Contains(string(b), "num_retries") || !strings.Contains(string(b), `"model":"m1"`) {
		t.Fatalf("group body: %s", b)
	}
}

// 买家在请求体里塞 no-log 会让引擎跳过用量回调，必须删掉（含大小写、连字符变体）。
func TestBuildBodyStripsNoLog(t *testing.T) {
	x := &exchange{ct: enum.CallChat, model: &Model{Code: "m1", MaxTokensKey: "max_tokens"}}
	raw := `{"model":"m1","messages":[],"no-log":true,"no_log":true,"No-Log":true,"LiteLLM-Foo":1,"cost_per_query":0,
		"turn_off_message_logging":true,"temperature":0.5}`
	_ = json.Unmarshal([]byte(raw), &x.body)
	b, err := x.buildBody(target{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	_ = json.Unmarshal(b, &out)
	for k := range out {
		switch k {
		case "model", "messages", "temperature":
		default:
			t.Fatalf("not stripped %q: %s", k, b)
		}
	}
	if _, ok := out["temperature"]; !ok {
		t.Fatalf("temperature dropped: %s", b)
	}
	for _, k := range []string{"no-log", "no_log", "NO-LOG", "litellm-x", "Cost_Per_Query"} {
		if !stripKey(k) {
			t.Fatalf("stripKey(%q) = false", k)
		}
	}
	for _, k := range []string{"messages", "temperature", "max_tokens", "stream", "tools", "system", "stop_sequences"} {
		if stripKey(k) {
			t.Fatalf("stripKey(%q) = true", k)
		}
	}
}

func TestCompareMeter(t *testing.T) {
	m := &Meter{UsageSeen: true, InCount: i64(100), OutCount: i64(200), UpstreamIn: i64(80), UpstreamCacheRead: i64(20), UpstreamCacheWrt: i64(0),
		UpstreamOut: i64(210), UpstreamReasoning: i64(0)}
	v := CompareMeter(m, false, DefaultMeterTolerance)
	if !v.Comparable || v.Exceeded() {
		t.Fatalf("within tolerance: %+v", v)
	}
	// 输出高报 3 倍
	m.UpstreamOut = i64(600)
	v = CompareMeter(m, false, DefaultMeterTolerance)
	if !v.OutExceeded || v.InExceeded {
		t.Fatalf("inflated out: %+v", v)
	}
	// 推理 token 扣掉后不超
	m.UpstreamReasoning = i64(400)
	if CompareMeter(m, false, DefaultMeterTolerance).OutExceeded {
		t.Fatal("reasoning should be excluded")
	}
	// 差值不超过 abs_floor 不判
	m2 := &Meter{UsageSeen: true, InCount: i64(10), OutCount: i64(10), UpstreamIn: i64(40), UpstreamOut: i64(10)}
	if CompareMeter(m2, false, DefaultMeterTolerance).Exceeded() {
		t.Fatal("abs floor")
	}
	// 少报
	m3 := &Meter{UsageSeen: true, InCount: i64(100), OutCount: i64(100), UpstreamIn: i64(50), UpstreamOut: i64(100)}
	if v := CompareMeter(m3, false, DefaultMeterTolerance); !v.UnderReport || v.Exceeded() {
		t.Fatalf("under: %+v", v)
	}
	// ratio 法放宽 5 个百分点：输入高报 8%（> 5% 但 < 10%）
	m4 := &Meter{UsageSeen: true, InCount: i64(1000), OutCount: i64(1000), UpstreamIn: i64(1080), UpstreamOut: i64(1000)}
	if !CompareMeter(m4, false, DefaultMeterTolerance).InExceeded || CompareMeter(m4, true, DefaultMeterTolerance).InExceeded {
		t.Fatal("ratio extra tolerance")
	}
	// 附加量：上游 22,015 = 平台计数 15 + 附加量 22,000，扣减后一致；没有快照时高报
	m5 := &Meter{UsageSeen: true, InCount: i64(15), OutCount: i64(10), UpstreamIn: i64(15), UpstreamCacheRead: i64(22_000), UpstreamOut: i64(10)}
	if !CompareMeter(m5, false, DefaultMeterTolerance).InExceeded {
		t.Fatal("no snapshot: overhead should look inflated")
	}
	m5.OverheadIn, m5.OverheadBearer = i64(22_000), enum.OverheadBuyer
	if v := CompareMeter(m5, false, DefaultMeterTolerance); v.Exceeded() || v.UnderReport {
		t.Fatalf("overhead deducted: %+v", v)
	}
	// 附加量之外另有虚报仍能发现
	m5.UpstreamIn = i64(1_015)
	if !CompareMeter(m5, false, DefaultMeterTolerance).InExceeded {
		t.Fatal("inflation beyond overhead")
	}
	// 计数缺失：不可比
	if CompareMeter(&Meter{UsageSeen: true, CountSkipped: true, InCount: i64(1), OutCount: i64(1), UpstreamIn: i64(1), UpstreamOut: i64(1)}, false, DefaultMeterTolerance).Comparable {
		t.Fatal("skipped should not be comparable")
	}
}

func TestErrorBodies(t *testing.T) {
	e := newErr(httpx.CodeInsufficientBalance, "余额不足")
	var oa struct {
		Error struct{ Code, Type, Message, RequestID, Help string } `json:"error"`
	}
	_ = json.Unmarshal(errorBody(styleOpenAI, e, "req_1"), &oa)
	if oa.Error.Code != "insufficient_balance" || oa.Error.Type != "insufficient_quota" || oa.Error.Help != "/wallet?action=recharge" {
		t.Fatalf("openai: %+v", oa)
	}
	var an struct {
		Type  string                                     `json:"type"`
		Error struct{ Type, Code, Message, Help string } `json:"error"`
		Req   string                                     `json:"request_id"`
	}
	_ = json.Unmarshal(errorBody(styleAnthropic, e, "req_1"), &an)
	if an.Type != "error" || an.Error.Type != "billing_error" || an.Error.Code != "insufficient_balance" || an.Req != "req_1" || an.Error.Help != "/wallet?action=recharge" {
		t.Fatalf("anthropic: %+v", an)
	}
	// 没有对应页面的错误码不带 help 字段
	if b := string(errorBody(styleOpenAI, newErr(httpx.CodeInvalidRequest, "x"), "r")); strings.Contains(b, `"help"`) {
		t.Fatalf("invalid_request should have no help: %s", b)
	}
	if ev := string(streamErrorEvent(styleAnthropic, e, "r")); !strings.HasPrefix(ev, "event: error\ndata: {") || !strings.HasSuffix(ev, "\n\n") {
		t.Fatalf("stream event: %q", ev)
	}
}

func TestExtractKey(t *testing.T) {
	r, _ := http.NewRequest("POST", "/", nil)
	r.Header.Set("x-api-key", "sk-st-x")
	if extractKey(r, false) != "" || extractKey(r, true) != "sk-st-x" {
		t.Fatal("x-api-key only on messages")
	}
	r.Header.Set("Authorization", "Bearer sk-st-a")
	if extractKey(r, true) != "sk-st-a" {
		t.Fatal("Authorization wins")
	}
	r.Header.Set("Authorization", "Basic abc")
	if extractKey(r, true) != "" {
		t.Fatal("non-bearer rejected")
	}
}

func TestPlanPickRespectsTiersAndWeights(t *testing.T) {
	a := &Listing{ID: 1, Weight: 1, Tier: 1}
	b := &Listing{ID: 2, Weight: 1000, Tier: 2}
	c := &Listing{ID: 3, Weight: 1, Tier: 1}
	p := &plan{cands: []*Listing{a, b, c}, tried: map[int64]bool{}}
	for i := 0; i < 50; i++ {
		if l := p.pick(); l.Tier != 1 {
			t.Fatal("fallback tier picked while tier 1 available")
		}
	}
	p.tried[1], p.tried[3] = true, true
	if p.pick() != b {
		t.Fatal("tier 2 after tier 1 exhausted")
	}
	p.tried[2] = true
	if p.pick() != nil {
		t.Fatal("exhausted")
	}
}

func TestSanitizeChatChunk(t *testing.T) {
	c := newRespCleaner("m")
	sanitizeChatChunk := c.cleanChatChunk
	stripUsageCost := func(b []byte) []byte { return c.cleanBody(b, false) }
	// LiteLLM 1.108.5 的末尾 usage 分片：choices 带一个空 delta，usage 里有 cost
	last := []byte(`{"id":"c","choices":[{"index":0,"delta":{}}],"usage":{"completion_tokens":20,"prompt_tokens":6,"cost":0.00017}}`)
	if _, keep, _ := sanitizeChatChunk(last, false); keep {
		t.Fatal("usage-only chunk should be swallowed")
	}
	b, keep, changed := sanitizeChatChunk(last, true)
	if !keep || !changed || strings.Contains(string(b), "cost") || !strings.Contains(string(b), `"prompt_tokens":6`) {
		t.Fatalf("wanted usage without cost: %s", b)
	}
	withContent := []byte(`{"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}],"usage":{"prompt_tokens":1}}`)
	b, keep, _ = sanitizeChatChunk(withContent, false)
	if !keep || strings.Contains(string(b), "usage") || !strings.Contains(string(b), `"content":"x"`) {
		t.Fatalf("content chunk: %s", b)
	}
	finish := []byte(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1}}`)
	if _, keep, _ := sanitizeChatChunk(finish, false); !keep {
		t.Fatal("finish chunk must be kept")
	}
	plain := []byte(`{"choices":[{"delta":{"content":"usage"}}]}`)
	if b, keep, changed := sanitizeChatChunk(plain, false); !keep || changed || string(b) != string(plain) {
		t.Fatal("plain chunk untouched")
	}
	body := []byte(`{"id":"x","system_fingerprint":12345678901234567890,"usage":{"prompt_tokens":1,"cost":0.1}}`)
	if s := string(stripUsageCost(body)); strings.Contains(s, "cost") || !strings.Contains(s, "12345678901234567890") {
		t.Fatalf("strip cost: %s", s)
	}
}
