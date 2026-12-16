package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// /v1/responses 的测试：转换的纯函数单测 + 数据库与假引擎上的直通 / 转换 / 流式 / 工具 / 错误映射。

// ---- 纯函数：请求转换 ----

func rawBody(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func chatMsgs(t *testing.T, chat map[string]json.RawMessage) []map[string]any {
	t.Helper()
	var msgs []map[string]any
	if err := json.Unmarshal(chat["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	return msgs
}

func TestResponsesToChatText(t *testing.T) {
	chat, bad, conv := responsesToChat(rawBody(t, `{"model":"m","instructions":"你是助手","input":"你好","temperature":0.2,
		"max_output_tokens":100,"stream":true,"top_p":0.9,"store":true,"reasoning":{"effort":"low"},
		"text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object"},"strict":true}}}`))
	if bad != nil || conv != nil {
		t.Fatalf("bad=%v conv=%v", bad, conv)
	}
	msgs := chatMsgs(t, chat)
	if len(msgs) != 2 || msgs[0]["role"] != "system" || msgs[0]["content"] != "你是助手" || msgs[1]["role"] != "user" || msgs[1]["content"] != "你好" {
		t.Fatalf("msgs = %v", msgs)
	}
	if string(chat["max_tokens"]) != "100" || string(chat["temperature"]) != "0.2" || string(chat["stream"]) != "true" || string(chat["top_p"]) != "0.9" {
		t.Fatalf("params = %v", chat)
	}
	if string(chat["reasoning_effort"]) != `"low"` {
		t.Fatalf("reasoning_effort = %s", chat["reasoning_effort"])
	}
	var rf map[string]any
	_ = json.Unmarshal(chat["response_format"], &rf)
	if rf["type"] != "json_schema" || rf["json_schema"].(map[string]any)["name"] != "x" {
		t.Fatalf("response_format = %s", chat["response_format"])
	}
	if _, ok := chat["store"]; ok {
		t.Fatal("store 不该转给 chat")
	}
}

func TestResponsesToChatItemsAndTools(t *testing.T) {
	chat, bad, conv := responsesToChat(rawBody(t, `{"model":"m","input":[
		{"role":"developer","content":"规则"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"看图"},{"type":"input_image","image_url":"https://x/y.png","detail":"low"}]},
		{"type":"reasoning","id":"rs_1","summary":[]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"我查一下"}]},
		{"type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"北京\"}"},
		{"type":"function_call","call_id":"call_2","name":"get_time","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"晴"},
		{"type":"function_call_output","call_id":"call_2","output":[{"type":"input_text","text":"12:00"}]}
	],"tools":[{"type":"function","name":"get_weather","description":"d","parameters":{"type":"object"},"strict":true}],
	"tool_choice":{"type":"function","name":"get_weather"},"parallel_tool_calls":false}`))
	if bad != nil || conv != nil {
		t.Fatalf("bad=%v conv=%v", bad, conv)
	}
	msgs := chatMsgs(t, chat)
	if len(msgs) != 5 {
		t.Fatalf("msgs = %v", msgs)
	}
	if msgs[0]["role"] != "system" || msgs[0]["content"] != "规则" {
		t.Fatalf("developer → system: %v", msgs[0])
	}
	parts, _ := msgs[1]["content"].([]any)
	if len(parts) != 2 || parts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("user parts = %v", msgs[1])
	}
	calls, _ := msgs[2]["tool_calls"].([]any)
	if msgs[2]["role"] != "assistant" || msgs[2]["content"] != "我查一下" || len(calls) != 2 {
		t.Fatalf("assistant + tool_calls 合并: %v", msgs[2])
	}
	if fn := calls[0].(map[string]any)["function"].(map[string]any); fn["name"] != "get_weather" || fn["arguments"] != `{"city":"北京"}` {
		t.Fatalf("tool call = %v", calls[0])
	}
	if msgs[3]["role"] != "tool" || msgs[3]["tool_call_id"] != "call_1" || msgs[3]["content"] != "晴" || msgs[4]["content"] != "12:00" {
		t.Fatalf("tool outputs = %v %v", msgs[3], msgs[4])
	}
	var tools []map[string]any
	_ = json.Unmarshal(chat["tools"], &tools)
	if len(tools) != 1 || tools[0]["type"] != "function" || tools[0]["function"].(map[string]any)["name"] != "get_weather" ||
		tools[0]["function"].(map[string]any)["strict"] != true {
		t.Fatalf("tools = %s", chat["tools"])
	}
	if string(chat["tool_choice"]) != `{"function":{"name":"get_weather"},"type":"function"}` || string(chat["parallel_tool_calls"]) != "false" {
		t.Fatalf("tool_choice = %s ptc = %s", chat["tool_choice"], chat["parallel_tool_calls"])
	}
}

func TestResponsesToChatUnconvertible(t *testing.T) {
	for name, body := range map[string]string{
		"hosted-tool":   `{"model":"m","input":"hi","tools":[{"type":"web_search"}]}`,
		"previous":      `{"model":"m","input":"hi","previous_response_id":"resp_1"}`,
		"background":    `{"model":"m","input":"hi","background":true}`,
		"file-id":       `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","file_id":"file_1"}]}]}`,
		"item-ref":      `{"model":"m","input":[{"type":"item_reference","id":"x"}]}`,
		"hosted-choice": `{"model":"m","input":"hi","tool_choice":{"type":"web_search"}}`,
	} {
		chat, bad, conv := responsesToChat(rawBody(t, body))
		if bad != nil || conv == nil || conv.Code != "no_native_listing" || conv.Status != 503 {
			t.Fatalf("%s: bad=%v conv=%v", name, bad, conv)
		}
		if _, ok := chat["messages"]; !ok {
			t.Fatalf("%s: 转不了也要给出可计数的 chat 体", name)
		}
	}
	for name, body := range map[string]string{
		"no-input":   `{"model":"m"}`,
		"input-num":  `{"model":"m","input":3}`,
		"bad-role":   `{"model":"m","input":[{"role":"robot","content":"x"}]}`,
		"fc-no-id":   `{"model":"m","input":[{"type":"function_call","name":"f"}]}`,
		"instr-type": `{"model":"m","input":"x","instructions":1}`,
	} {
		_, bad, _ := responsesToChat(rawBody(t, body))
		if bad == nil || bad.Status != 400 {
			t.Fatalf("%s: bad = %v", name, bad)
		}
	}
}

// ---- 纯函数：响应转换 ----

func parseRspEvents(t *testing.T, s string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, blk := range strings.Split(s, "\n\n") {
		var ev, data string
		for _, ln := range strings.Split(blk, "\n") {
			if v, ok := strings.CutPrefix(ln, "event: "); ok {
				ev = v
			}
			if v, ok := strings.CutPrefix(ln, "data: "); ok {
				data = v
			}
		}
		if data == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			t.Fatalf("bad event %q: %v", data, err)
		}
		if ev != "" && m["type"] != ev {
			t.Fatalf("event 行 %s 与 type %v 不一致", ev, m["type"])
		}
		out = append(out, m)
	}
	return out
}

func eventTypes(evs []map[string]any) []string {
	var ts []string
	for _, e := range evs {
		ts = append(ts, e["type"].(string))
	}
	return ts
}

func TestRspBuilderStreamText(t *testing.T) {
	b := newRspBuilder("resp_x", "m", 1, map[string]json.RawMessage{"temperature": json.RawMessage("0.5")})
	var out []byte
	out = append(out, b.feedChunk([]byte(`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"想一想"}}]}`))...)
	out = append(out, b.feedChunk([]byte(`{"choices":[{"index":0,"delta":{"content":"你好"}}]}`))...)
	out = append(out, b.feedChunk([]byte(`{"choices":[{"index":0,"delta":{"content":"世界"},"finish_reason":"stop"}]}`))...)
	out = append(out, b.feedChunk([]byte(`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":2}}}`))...)
	b.end(&out)
	evs := parseRspEvents(t, string(out))
	want := []string{"response.created", "response.in_progress",
		"response.output_item.added", "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.output_item.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done", "response.completed"}
	if got := eventTypes(evs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
	for i, e := range evs {
		if int(e["sequence_number"].(float64)) != i {
			t.Fatalf("sequence_number 不连续: %v", e)
		}
	}
	done := evs[len(evs)-1]["response"].(map[string]any)
	if done["status"] != "completed" || done["temperature"] != 0.5 || done["id"] != "resp_x" {
		t.Fatalf("completed = %v", done)
	}
	u := done["usage"].(map[string]any)
	if u["input_tokens"] != 12.0 || u["output_tokens"] != 5.0 || u["input_tokens_details"].(map[string]any)["cached_tokens"] != 2.0 ||
		u["output_tokens_details"].(map[string]any)["reasoning_tokens"] != 2.0 || u["total_tokens"] != 17.0 {
		t.Fatalf("usage = %v", u)
	}
	output := done["output"].([]any)
	if len(output) != 2 || output[1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "你好世界" {
		t.Fatalf("output = %v", output)
	}
	// end 只产出一次
	var again []byte
	b.end(&again)
	if len(again) != 0 {
		t.Fatal("end 重复产出")
	}
}

func TestRspBuilderStreamTools(t *testing.T) {
	b := newRspBuilder("resp_t", "m", 1, nil)
	var out []byte
	for _, c := range []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"北京\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"name":"get_time","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	} {
		out = append(out, b.feedChunk([]byte(c))...)
	}
	b.end(&out)
	evs := parseRspEvents(t, string(out))
	var deltas []string
	var added, doneItems []map[string]any
	for _, e := range evs {
		switch e["type"] {
		case "response.function_call_arguments.delta":
			deltas = append(deltas, e["delta"].(string))
		case "response.output_item.added":
			added = append(added, e["item"].(map[string]any))
		case "response.output_item.done":
			doneItems = append(doneItems, e["item"].(map[string]any))
		}
	}
	if strings.Join(deltas, "") != `{"city":"北京"}{}` || len(added) != 2 || len(doneItems) != 2 {
		t.Fatalf("deltas=%v added=%v done=%v", deltas, added, doneItems)
	}
	if added[0]["call_id"] != "call_a" || added[0]["name"] != "get_weather" || added[0]["type"] != "function_call" {
		t.Fatalf("added = %v", added[0])
	}
	if doneItems[0]["arguments"] != `{"city":"北京"}` || doneItems[0]["status"] != "completed" || doneItems[1]["call_id"] != "call_b" {
		t.Fatalf("done = %v", doneItems)
	}
	last := evs[len(evs)-1]
	if last["type"] != "response.completed" || len(last["response"].(map[string]any)["output"].([]any)) != 2 {
		t.Fatalf("last = %v", last)
	}
}

func TestRspBuilderNonStreamAndIncomplete(t *testing.T) {
	b := newRspBuilder("resp_n", "统一名", 7, map[string]json.RawMessage{"max_output_tokens": json.RawMessage("5")})
	out, ok := b.chatBodyToResponse([]byte(`{"id":"c","choices":[{"index":0,"message":{"role":"assistant","content":"半句",
		"tool_calls":[{"id":"call_z","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},"finish_reason":"length"}],
		"usage":{"prompt_tokens":3,"completion_tokens":5}}`))
	if !ok {
		t.Fatal("convert failed")
	}
	var r map[string]any
	_ = json.Unmarshal(out, &r)
	if r["object"] != "response" || r["status"] != "incomplete" || r["model"] != "统一名" || r["max_output_tokens"] != 5.0 ||
		r["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("response = %s", out)
	}
	items := r["output"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["type"] != "message" || items[1].(map[string]any)["arguments"] != `{"a":1}` {
		t.Fatalf("output = %v", items)
	}
	if r["usage"].(map[string]any)["total_tokens"] != 8.0 {
		t.Fatalf("usage = %v", r["usage"])
	}
	if _, ok := newRspBuilder("x", "m", 1, nil).chatBodyToResponse([]byte("not json")); ok {
		t.Fatal("坏 JSON 应失败")
	}
}

func TestRspUsageToChat(t *testing.T) {
	got := responseUsage(json.RawMessage(`{"usage":{"input_tokens":30,"input_tokens_details":{"cached_tokens":10},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":4}}}`))
	if got == nil || got.InputTokens != 20 || got.CacheReadTokens != 10 || got.OutputTokens != 20 || got.ReasoningTokens != 4 {
		t.Fatalf("usage = %+v", got)
	}
	if rspUsageToChat(json.RawMessage(`null`)) != nil || responseUsage(json.RawMessage(`{"usage":null}`)) != nil {
		t.Fatal("null usage 应为空")
	}
}

// ---- 数据库 + 假引擎 ----

// rspWorld 在 fakeEngine 前面再挡一层：/v1/responses（原生上游）与带 tools 的 chat 由这里应答，其余交给 fakeEngine。
type rspWorld struct {
	*world
}

func newRspWorld(t *testing.T) *rspWorld {
	fe := newFakeEngine(t)
	rw := &rspWorld{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		_, hasTools := body["tools"]
		switch {
		case r.URL.Path == "/v1/responses":
			rw.serveNative(w, r, body)
		case r.URL.Path == "/v1/chat/completions" && hasTools:
			rw.serveTools(w, r, body)
		default:
			r.Body = io.NopCloser(bytes.NewReader(raw))
			fe.serve(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	f := newFx(t, srv.URL)
	rw.world = &world{fx: f, fe: fe, seller: f.user()}
	return rw
}

// route 记下请求并按 fakeEngine 的规则认 Key、找挂牌；返回挂牌 ID 与行为，认不出时已写出错误。
func (rw *rspWorld) route(w http.ResponseWriter, r *http.Request, body map[string]json.RawMessage) (string, string, bool) {
	fe := rw.fe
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
	if !okKey {
		writeJSONErr(w, 401, "auth_error", "Authentication Error")
		return "", "", false
	}
	if !known {
		writeJSONErr(w, 400, "invalid_request_error", "Invalid model name")
		return "", "", false
	}
	w.Header().Set("x-litellm-model-id", listing)
	switch beh {
	case "e429":
		writeJSONErr(w, 429, "rate_limit_error", "rate limited SECRET-INTERNAL-DETAIL")
		return "", "", false
	case "e500":
		writeJSONErr(w, 500, "internal_server_error", "upstream SECRET-INTERNAL-DETAIL")
		return "", "", false
	}
	return listing, beh, true
}

func (rw *rspWorld) serveNative(w http.ResponseWriter, r *http.Request, body map[string]json.RawMessage) {
	listing, beh, ok := rw.route(w, r, body)
	if !ok {
		return
	}
	var stream bool
	_ = json.Unmarshal(body["stream"], &stream)
	usage := `{"input_tokens":30,"input_tokens_details":{"cached_tokens":10},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":4},"total_tokens":50,"cost":0.01}`
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"resp_up_1","object":"response","created_at":1,"status":"completed","model":%q,"provider_specific_fields":{"x":1},
			"output":[{"type":"message","id":"msg_up","status":"completed","role":"assistant","_private":1,
			"content":[{"type":"output_text","text":%q,"annotations":[]}]}],"usage":%s}`, listing, strings.Join(rw.fe.parts(fakeAnswer), ""), usage)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	seq := 0
	ev := func(typ, data string) {
		fmt.Fprintf(w, "event: %s\ndata: {\"type\":%q,\"sequence_number\":%d,%s}\n\n", typ, typ, seq, data)
		seq++
		fl.Flush()
	}
	ev("response.created", fmt.Sprintf(`"response":{"id":"resp_up_2","object":"response","status":"in_progress","model":%q,"output":[]}`, listing))
	ev("response.output_item.added", `"output_index":0,"item":{"id":"msg_up","type":"message","status":"in_progress","role":"assistant","content":[]}`)
	parts := rw.fe.parts("这是假引擎", "的回答。", "The quick brown fox")
	for i, p := range parts {
		if beh == "midfail" && i == 1 {
			ev("response.failed", `"response":{"id":"resp_up_2","status":"failed","error":{"code":"server_error","message":"SECRET-INTERNAL-DETAIL"},"usage":{"input_tokens":30,"output_tokens":3}}`)
			return
		}
		b, _ := json.Marshal(p)
		ev("response.output_text.delta", fmt.Sprintf(`"item_id":"msg_up","output_index":0,"content_index":0,"delta":%s`, b))
	}
	if beh == "early-eof" {
		return
	}
	full, _ := json.Marshal(strings.Join(parts, ""))
	ev("response.output_text.done", fmt.Sprintf(`"item_id":"msg_up","output_index":0,"content_index":0,"text":%s`, full))
	ev("response.completed", fmt.Sprintf(`"response":{"id":"resp_up_2","object":"response","status":"completed","model":%q,"output":[],"usage":%s}`, listing, usage))
}

func (rw *rspWorld) serveTools(w http.ResponseWriter, r *http.Request, body map[string]json.RawMessage) {
	listing, _, ok := rw.route(w, r, body)
	if !ok {
		return
	}
	var stream bool
	_ = json.Unmarshal(body["stream"], &stream)
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":null,
			"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":40,"completion_tokens":9}}`, listing)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	send := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s); fl.Flush() }
	send(`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`)
	send(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`)
	send(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"北京\"}"}}]}}]}`)
	send(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
	send(`{"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":9}}`)
	send("[DONE]")
}

func (rw *rspWorld) nativeListing(model, behavior string) testListing {
	l := rw.listing(listingSpec{Model: model, Seller: rw.seller})
	rw.exec(`UPDATE assets SET responses_native = true WHERE id = (SELECT asset_id FROM listings WHERE id = $1)`, l.ID)
	rw.g.snaps.Invalidate()
	rw.fe.add(model, l, behavior)
	return l
}

func rspBody(model string, extra map[string]any) map[string]any {
	b := map[string]any{"model": model, "instructions": "简短回答", "input": "你好，hello world 123"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func TestResponsesConvertedNonStream(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-rsp-c", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-c", map[string]any{"max_output_tokens": 50, "metadata": map[string]any{"a": "b"}}), bearer(key))
	if r.Status != 200 {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	if r.Header.Get("X-ST-Protocol-Converted") != "1" || r.Header.Get("X-ST-Listing") == "" {
		t.Fatalf("headers = %v", r.Header)
	}
	req := w.fe.last()
	if req.Path != "/v1/chat/completions" || string(req.Body["max_tokens"]) != "50" {
		t.Fatalf("engine req = %s %v", req.Path, req.Body)
	}
	if _, ok := req.Body["input"]; ok {
		t.Fatal("转换后不该带 input")
	}
	if _, ok := req.Body["metadata"]; ok {
		t.Fatal("metadata 应被剥离")
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(r.Body), &out)
	if out["object"] != "response" || out["status"] != "completed" || out["model"] != "m-rsp-c" || !strings.HasPrefix(out["id"].(string), "resp_") {
		t.Fatalf("body = %s", r.Body)
	}
	if strings.Contains(r.Body, "SECRET") || strings.Contains(r.Body, "lst_") {
		t.Fatalf("泄露内部信息: %s", r.Body)
	}
	text := out["output"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
	if text != fakeAnswer {
		t.Fatalf("text = %v", text)
	}
	if u := out["usage"].(map[string]any); u["input_tokens"] != 12.0 || u["output_tokens"] != 20.0 {
		t.Fatalf("usage = %v", u)
	}
	ms := w.meters(r.Header.Get("X-ST-Request-Id"))
	if len(ms) != 1 {
		t.Fatalf("meters = %v", ms)
	}
	m := ms[0]
	if num(m["call_type"]) != int64(enum.CallResponses) || m["protocol_converted"] != true || m["usage_seen"] != true ||
		num(m["upstream_in"]) != 10 || num(m["upstream_cache_read"]) != 2 || num(m["upstream_out"]) != 20 || num(m["status_code"]) != 200 {
		t.Fatalf("meter = %v", m)
	}
	if num(m["in_count"]) <= 0 || num(m["out_count"]) <= 0 {
		t.Fatalf("平台计数缺失: %v", m)
	}
}

func TestResponsesConvertedStream(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-rsp-s", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-s", map[string]any{"stream": true}), bearer(key))
	if r.Status != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") || r.Header.Get("X-ST-Protocol-Converted") != "1" {
		t.Fatalf("status %d %v %s", r.Status, r.Header, r.Body)
	}
	req := w.fe.last()
	if req.Path != "/v1/chat/completions" || !strings.Contains(string(req.Body["stream_options"]), `"include_usage":true`) {
		t.Fatalf("engine req = %s %v", req.Path, req.Body)
	}
	evs := parseRspEvents(t, r.Body)
	ts := eventTypes(evs)
	if ts[0] != "response.created" || ts[len(ts)-1] != "response.completed" {
		t.Fatalf("events = %v", ts)
	}
	var text strings.Builder
	for _, e := range evs {
		if e["type"] == "response.output_text.delta" {
			text.WriteString(e["delta"].(string))
		}
	}
	if text.String() != fakeAnswer {
		t.Fatalf("text = %q", text.String())
	}
	u := evs[len(evs)-1]["response"].(map[string]any)["usage"].(map[string]any)
	if u["input_tokens"] != 12.0 || u["output_tokens"] != 20.0 {
		t.Fatalf("usage = %v", u)
	}
	if strings.Contains(r.Body, "[DONE]") || strings.Contains(r.Body, "chat.completion") {
		t.Fatalf("chat 分片漏给买家: %s", r.Body)
	}
	m := w.meters(r.Header.Get("X-ST-Request-Id"))[0]
	if num(m["call_type"]) != int64(enum.CallResponses) || m["is_stream"] != true || m["usage_seen"] != true || num(m["upstream_out"]) != 20 ||
		m["content_forwarded"] != true || m["protocol_converted"] != true {
		t.Fatalf("meter = %v", m)
	}
}

func TestResponsesConvertedTools(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-rsp-t", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	tools := []map[string]any{{"type": "function", "name": "get_weather", "parameters": map[string]any{"type": "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}}}}}
	// 非流式
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-t", map[string]any{"tools": tools}), bearer(key))
	if r.Status != 200 {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	var tl []map[string]any
	_ = json.Unmarshal(w.fe.last().Body["tools"], &tl)
	if len(tl) != 1 || tl[0]["function"].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("engine tools = %v", tl)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(r.Body), &out)
	item := out["output"].([]any)[0].(map[string]any)
	if item["type"] != "function_call" || item["call_id"] != "call_1" || item["name"] != "get_weather" || item["arguments"] != `{"city":"北京"}` {
		t.Fatalf("output = %v", out["output"])
	}
	// 第二轮：带回工具结果（流式）
	in := []map[string]any{
		{"role": "user", "content": "北京天气"},
		{"type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": `{"city":"北京"}`},
		{"type": "function_call_output", "call_id": "call_1", "output": "晴"},
	}
	r = w.do("POST", "/v1/responses", map[string]any{"model": "m-rsp-t", "input": in, "tools": tools, "stream": true}, bearer(key))
	if r.Status != 200 {
		t.Fatalf("status %d %s", r.Status, r.Body)
	}
	msgs := chatMsgs(t, w.fe.last().Body)
	if len(msgs) != 3 || msgs[2]["role"] != "tool" || msgs[2]["tool_call_id"] != "call_1" {
		t.Fatalf("engine messages = %v", msgs)
	}
	evs := parseRspEvents(t, r.Body)
	var args strings.Builder
	for _, e := range evs {
		if e["type"] == "response.function_call_arguments.delta" {
			args.WriteString(e["delta"].(string))
		}
	}
	if args.String() != `{"city":"北京"}` || evs[len(evs)-1]["type"] != "response.completed" {
		t.Fatalf("args = %q events = %v", args.String(), eventTypes(evs))
	}
	m := w.meters(r.Header.Get("X-ST-Request-Id"))[0]
	if num(m["upstream_in"]) != 40 || num(m["upstream_out"]) != 9 {
		t.Fatalf("meter = %v", m)
	}
}

func TestResponsesNativePassthrough(t *testing.T) {
	w := newRspWorld(t)
	w.model(modelSpec{Code: "m-rsp-n", MaxOutput: 4096})
	w.nativeListing("m-rsp-n", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	// 非流式：原样直通，model 改写、私有键删掉、usage.cost 删掉
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-n", map[string]any{"tools": []map[string]any{{"type": "local_shell"}}, "store": false}), bearer(key))
	if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "" {
		t.Fatalf("status %d %v %s", r.Status, r.Header, r.Body)
	}
	req := w.fe.last()
	if req.Path != "/v1/responses" || string(req.Body["input"]) == "" || !strings.Contains(string(req.Body["tools"]), "local_shell") {
		t.Fatalf("engine req = %s %v", req.Path, req.Body)
	}
	if strings.Contains(r.Body, "lst_") || strings.Contains(r.Body, "provider_specific_fields") || strings.Contains(r.Body, "_private") ||
		strings.Contains(r.Body, `"cost"`) || !strings.Contains(r.Body, `"model":"m-rsp-n"`) {
		t.Fatalf("body 未清理: %s", r.Body)
	}
	m := w.meters(r.Header.Get("X-ST-Request-Id"))[0]
	if num(m["call_type"]) != int64(enum.CallResponses) || m["protocol_converted"] != false || num(m["upstream_in"]) != 20 ||
		num(m["upstream_cache_read"]) != 10 || num(m["upstream_out"]) != 20 || num(m["out_count"]) <= 0 {
		t.Fatalf("meter = %v", m)
	}
	// 流式
	r = w.do("POST", "/v1/responses", rspBody("m-rsp-n", map[string]any{"stream": true}), bearer(key))
	if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "" {
		t.Fatalf("stream status %d %s", r.Status, r.Body)
	}
	evs := parseRspEvents(t, r.Body)
	if evs[0]["type"] != "response.created" || evs[len(evs)-1]["type"] != "response.completed" ||
		evs[0]["response"].(map[string]any)["model"] != "m-rsp-n" || strings.Contains(r.Body, "lst_") || strings.Contains(r.Body, `"cost"`) {
		t.Fatalf("stream = %s", r.Body)
	}
	m = w.meters(r.Header.Get("X-ST-Request-Id"))[0]
	if m["is_stream"] != true || num(m["upstream_in"]) != 20 || num(m["upstream_cache_read"]) != 10 || num(m["upstream_out"]) != 20 ||
		m["content_forwarded"] != true || num(m["out_count"]) <= 0 {
		t.Fatalf("stream meter = %v", m)
	}
}

func TestResponsesPrefersNative(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-rsp-p", "ok") // 不支持 Responses 的挂牌
	nl := w.nativeListing("m-rsp-p", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	for i := 0; i < 4; i++ {
		r := w.do("POST", "/v1/responses", rspBody("m-rsp-p", nil), bearer(key))
		if r.Status != 200 || r.Header.Get("X-ST-Listing") != nl.Short || r.Header.Get("X-ST-Protocol-Converted") != "" {
			t.Fatalf("应只走原生挂牌: %d %v %s", r.Status, r.Header, r.Body)
		}
		if req := w.fe.last(); req.Path != "/v1/responses" || req.Model != nl.Ext {
			t.Fatalf("engine req = %s %s", req.Path, req.Model)
		}
	}
}

func TestResponsesErrors(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-rsp-e", "ok")
	w.simpleModel("m-rsp-429", "e429")
	_, key, _ := w.buyerKey(rich, keySpec{})

	// 转不了（内置工具）且没有原生挂牌：503 no_native_listing，不发引擎
	before := len(w.fe.requests())
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-e", map[string]any{"tools": []map[string]any{{"type": "local_shell"}}}), bearer(key))
	if r.Status != 503 || r.code() != "no_native_listing" || !strings.Contains(r.Body, "local_shell") || len(w.fe.requests()) != before {
		t.Fatalf("hosted tool: %d %s", r.Status, r.Body)
	}
	// 上游按次收费的内置工具（web_search 等）一律 400，不发引擎
	for _, b := range []map[string]any{
		rspBody("m-rsp-e", map[string]any{"tools": []map[string]any{{"type": "web_search"}}}),
		rspBody("m-rsp-e", map[string]any{"tools": []map[string]any{{"type": "web_search_preview"}}}),
		rspBody("m-rsp-e", map[string]any{"tool_choice": map[string]any{"type": "file_search"}}),
	} {
		r := w.do("POST", "/v1/responses", b, bearer(key))
		if r.Status != 400 || r.code() != "invalid_request" || !strings.Contains(r.Body, "_search") || len(w.fe.requests()) != before {
			t.Fatalf("priced tool: %d %s", r.Status, r.Body)
		}
	}
	// 请求不合法：400
	for name, b := range map[string]map[string]any{
		"no-input":   {"model": "m-rsp-e"},
		"max-output": rspBody("m-rsp-e", map[string]any{"max_output_tokens": 99999}),
		"max-zero":   rspBody("m-rsp-e", map[string]any{"max_output_tokens": 0}),
	} {
		r := w.do("POST", "/v1/responses", b, bearer(key))
		if r.Status != 400 || r.code() != "invalid_request" {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
	}
	// 鉴权：OpenAI 风格错误体
	r = w.do("POST", "/v1/responses", rspBody("m-rsp-e", nil), bearer("sk-st-nope"))
	if r.Status != 401 || r.code() != "invalid_api_key" {
		t.Fatalf("auth: %d %s", r.Status, r.Body)
	}
	// 上游 429：翻成平台错误，不泄露上游原文
	r = w.do("POST", "/v1/responses", rspBody("m-rsp-429", nil), bearer(key))
	if r.Status != 429 || r.code() != "rate_limit_exceeded" || strings.Contains(r.Body, "SECRET") {
		t.Fatalf("429: %d %s", r.Status, r.Body)
	}
	// 指定不原生的挂牌 + 转不了的请求：503
	l := w.listing(listingSpec{Model: "m-rsp-e", Seller: w.seller})
	w.fe.add("m-rsp-e", l, "ok")
	r = w.do("POST", "/v1/responses", rspBody("m-rsp-e@"+l.Short, map[string]any{"previous_response_id": "resp_1"}), bearer(key))
	if r.Status != 503 || r.code() != "no_native_listing" {
		t.Fatalf("pinned: %d %s", r.Status, r.Body)
	}
}

func TestResponsesMidStreamFailure(t *testing.T) {
	w := newRspWorld(t)
	w.simpleModel("m-rsp-mf", "midfail")
	w.model(modelSpec{Code: "m-rsp-nmf", MaxOutput: 4096})
	w.nativeListing("m-rsp-nmf", "midfail")
	_, key, _ := w.buyerKey(rich, keySpec{})
	for _, model := range []string{"m-rsp-mf", "m-rsp-nmf"} {
		r := w.do("POST", "/v1/responses", rspBody(model, map[string]any{"stream": true}), bearer(key))
		if r.Status != 200 {
			t.Fatalf("%s: %d %s", model, r.Status, r.Body)
		}
		evs := parseRspEvents(t, r.Body)
		last := evs[len(evs)-1]
		if last["type"] != "response.failed" || strings.Contains(r.Body, "SECRET") {
			t.Fatalf("%s: last = %v body = %s", model, last, r.Body)
		}
		er := last["response"].(map[string]any)["error"].(map[string]any)
		if er["code"] != "upstream_error" || er["request_id"] != r.Header.Get("X-ST-Request-Id") {
			t.Fatalf("%s: error = %v", model, er)
		}
		m := w.meters(r.Header.Get("X-ST-Request-Id"))[0]
		if m["error_code"] != "upstream_error" || m["content_forwarded"] != true {
			t.Fatalf("%s: meter = %v", model, m)
		}
	}
}

func TestResponsesOfficialOpenAIAutoNative(t *testing.T) {
	w := newRspWorld(t)
	w.model(modelSpec{Code: "m-rsp-o", MaxOutput: 4096})
	l := w.listing(listingSpec{Model: "m-rsp-o", Seller: w.seller, Official: true})
	w.fe.add("m-rsp-o", l, "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	// 接入点厂商不是 OpenAI：转换
	if r := w.do("POST", "/v1/responses", rspBody("m-rsp-o", nil), bearer(key)); r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "1" {
		t.Fatalf("vendor v: %d %v", r.Status, r.Header)
	}
	// 官方直连 OpenAI 接入点：不用声明，按原生直通
	w.exec(`UPDATE official_endpoints SET vendor = 'OpenAI' WHERE id = (SELECT a.endpoint_id FROM assets a JOIN listings l ON l.asset_id = a.id WHERE l.id = $1)`, l.ID)
	w.g.snaps.Invalidate()
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-o", nil), bearer(key))
	if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "" || w.fe.last().Path != "/v1/responses" {
		t.Fatalf("vendor openai: %d %v %s", r.Status, r.Header, w.fe.last().Path)
	}
}

// 转不了只能直通的请求（previous_response_id 等），输入侧记为没校准（上游含历史，平台计数只是下限）；
// 余额预检至少按 rspStatefulMinIn 估输入（能转换的请求照常按平台计数）。
func TestResponsesStatefulUncalibrated(t *testing.T) {
	w := newRspWorld(t)
	w.model(modelSpec{Code: "m-rsp-s", MaxOutput: 4096})
	w.nativeListing("m-rsp-s", "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-s", map[string]any{"previous_response_id": "resp_1"}), bearer(key))
	if r.Status != 200 {
		t.Fatalf("stateful %d %s", r.Status, r.Body)
	}
	if m := w.meters(r.Header.Get("X-ST-Request-Id"))[0]; m["in_uncalibrated"] != true {
		t.Fatalf("stateful meter = %v", m)
	}
	x := &exchange{ct: enum.CallResponses, model: &Model{}, inCount: 10, rsp: &rspState{convErr: needNative("previous_response_id")}}
	if !x.rspStateful() {
		t.Fatal("stateful")
	}
	if x.rspHoldInCount() != rspStatefulMinIn {
		t.Fatalf("hold %d", x.rspHoldInCount())
	}
	x.model.ContextLength = 8000
	if x.rspHoldInCount() != 8000 {
		t.Fatalf("hold ctx %d", x.rspHoldInCount())
	}
	x.rsp.convErr = nil
	if x.rspHoldInCount() != 10 {
		t.Fatalf("hold plain %d", x.rspHoldInCount())
	}
}

// 只能用赠送余额的买家，原生挂牌只有第三方的、自营挂牌不原生——能转换的请求走自营挂牌转换，不因先筛原生而 403。
func TestResponsesGiftPrefersAfterFilters(t *testing.T) {
	w := newRspWorld(t)
	w.model(modelSpec{Code: "m-rsp-g", MaxOutput: 4096})
	w.nativeListing("m-rsp-g", "ok") // 第三方、原生
	platform := w.user()
	self := w.listing(listingSpec{Model: "m-rsp-g", Seller: platform, SelfOp: true})
	w.fe.add("m-rsp-g", self, "ok")
	uid, key, _ := w.buyerKey(0, keySpec{})
	w.wallet(uid, 0, rich)
	r := w.do("POST", "/v1/responses", rspBody("m-rsp-g", nil), bearer(key))
	if r.Status != 200 || r.Header.Get("X-ST-Listing") != self.Short || r.Header.Get("X-ST-Protocol-Converted") != "1" {
		t.Fatalf("gift: %d %v %s", r.Status, r.Header, r.Body)
	}
}

// 验真实测支持 Responses（listings.cap_responses = 2）的挂牌与卖家声明一样直通；
// Codex 的自定义工具（tools[].type = custom）转不了，没有原生挂牌时 503 no_native_listing，有了实测支持的就能用。
func TestResponsesProbedNativePassthrough(t *testing.T) {
	w := newRspWorld(t)
	w.model(modelSpec{Code: "m-rsp-probe", MaxOutput: 4096})
	l := w.listing(listingSpec{Model: "m-rsp-probe", Seller: w.seller})
	w.fe.add("m-rsp-probe", l, "ok")
	_, key, _ := w.buyerKey(rich, keySpec{})
	codex := rspBody("m-rsp-probe", map[string]any{"tools": []map[string]any{{"type": "custom", "name": "apply_patch", "format": map[string]any{"type": "text"}}}})

	w.exec(`UPDATE listings SET cap_responses = 3 WHERE id = $1`, l.ID) // 实测不支持：照旧转换，转不了就 503
	w.g.snaps.Invalidate()
	if r := w.do("POST", "/v1/responses", codex, bearer(key)); r.Status != 503 || !strings.Contains(r.Body, "no_native_listing") {
		t.Fatalf("unsupported: status %d %s", r.Status, r.Body)
	}

	w.exec(`UPDATE listings SET cap_responses = 2 WHERE id = $1`, l.ID)
	w.g.snaps.Invalidate()
	r := w.do("POST", "/v1/responses", codex, bearer(key))
	if r.Status != 200 || r.Header.Get("X-ST-Protocol-Converted") != "" {
		t.Fatalf("probed native: status %d %v %s", r.Status, r.Header, r.Body)
	}
	if req := w.fe.last(); req.Path != "/v1/responses" || !strings.Contains(string(req.Body["tools"]), "apply_patch") {
		t.Fatalf("engine req = %s %v", req.Path, req.Body)
	}
}
