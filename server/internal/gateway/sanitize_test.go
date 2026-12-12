package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func mustObj(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not json: %s", b)
	}
	return m
}

// （D-D）：真实中转站实测（server/var/log/real-ds-result.json）里透传给买家的响应外形。
func TestCleanBodyChatRealRelayShape(t *testing.T) {
	c := newRespCleaner("deepseek-chat")
	raw := []byte(`{"id":"f5be2e16","created":1794490168,"model":"lst_035j5me4sww00","object":"chat.completion",` +
		`"choices":[{"finish_reason":"length","index":0,"message":{"content":"a<b & c","role":"assistant","reasoning_content":"think",` +
		`"provider_specific_fields":{"x":1}},"provider_specific_fields":{"matched_stop":null},"matched_stop":null,"stop_reason":null,"logprobs":null}],` +
		`"usage":{"completion_tokens":10,"prompt_tokens":10,"total_tokens":20,"prompt_tokens_details":{"cached_tokens":0},"cost":0.01},` +
		`"metadata":{"weight_version":"default"},"system_fingerprint":"fp_1","_hidden_params":{"api_base":"https://relay"}}`)
	out := c.cleanBody(raw, false)
	s := string(out)
	for _, bad := range []string{"lst_", "provider_specific_fields", "matched_stop", "stop_reason", "metadata", "weight_version", "_hidden_params", "relay", `"cost"`} {
		if strings.Contains(s, bad) {
			t.Fatalf("leaked %q: %s", bad, s)
		}
	}
	m := mustObj(t, out)
	if m["model"] != "deepseek-chat" || m["system_fingerprint"] != "fp_1" || m["id"] != "f5be2e16" {
		t.Fatalf("standard fields: %s", s)
	}
	ch := m["choices"].([]any)[0].(map[string]any)
	msg := ch["message"].(map[string]any)
	if msg["reasoning_content"] != "think" || msg["content"] != "a<b & c" || ch["finish_reason"] != "length" {
		t.Fatalf("content fields: %s", s)
	}
	if !strings.Contains(s, "a<b & c") {
		t.Fatalf("HTML chars must not be escaped: %s", s)
	}
	u := m["usage"].(map[string]any)
	if u["prompt_tokens"].(float64) != 10 || u["prompt_tokens_details"] == nil {
		t.Fatalf("usage counts kept: %s", s)
	}

	// 已经干净、model 已是统一名的响应体：原样返回（不重新编码）
	clean := []byte(`{"id":"x","model":"deepseek-chat","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	if got := c.cleanBody(clean, false); string(got) != string(clean) {
		t.Fatalf("clean body changed: %s", got)
	}
	// 不是 JSON：原样返回
	if got := c.cleanBody([]byte("oops"), false); string(got) != "oops" {
		t.Fatal("non-json")
	}
}

func TestCleanBodyMessages(t *testing.T) {
	c := newRespCleaner("claude-sonnet-4")
	raw := []byte(`{"id":"126e","type":"message","role":"assistant","model":"lst_035j5me4sww00","stop_sequence":null,` +
		`"usage":{"input_tokens":12,"output_tokens":10},"content":[{"type":"text","text":"hi","provider_specific_fields":{"a":1}},` +
		`{"type":"thinking","thinking":"t","signature":"s"}],"stop_reason":"max_tokens","stop_details":null,"provider_specific_fields":{"b":2},"metadata":{"x":1}}`)
	out := c.cleanBody(raw, true)
	s := string(out)
	if strings.Contains(s, "lst_") || strings.Contains(s, "provider_specific_fields") || strings.Contains(s, "metadata") {
		t.Fatalf("leak: %s", s)
	}
	m := mustObj(t, out)
	if m["model"] != "claude-sonnet-4" || m["stop_reason"] != "max_tokens" || len(m["content"].([]any)) != 2 {
		t.Fatalf("fields: %s", s)
	}
	if _, ok := m["stop_details"]; !ok {
		t.Fatalf("stop_details 是 Anthropic 标准字段，应保留: %s", s)
	}
	if th := m["content"].([]any)[1].(map[string]any); th["signature"] != "s" {
		t.Fatalf("thinking block: %s", s)
	}
}

func TestCleanChatChunkRewritesModel(t *testing.T) {
	c := newRespCleaner("gpt-6-luna")
	chunk := []byte(`{"id":"c","object":"chat.completion.chunk","created":1,"model":"lst_035abc","choices":[{"index":0,` +
		`"delta":{"content":"x","provider_specific_fields":{"k":1}},"provider_specific_fields":{"matched_stop":null}}]}`)
	out, keep, changed := c.cleanChatChunk(chunk, false)
	if !keep || !changed {
		t.Fatalf("keep=%v changed=%v", keep, changed)
	}
	s := string(out)
	if strings.Contains(s, "lst_") || strings.Contains(s, "provider_specific_fields") || !strings.Contains(s, `"model":"gpt-6-luna"`) || !strings.Contains(s, `"content":"x"`) {
		t.Fatalf("chunk: %s", s)
	}
	// 末尾只有 usage 的分片：买家没要 usage 时，即使带着要改写的 model 也整片吞掉
	last := []byte(`{"id":"c","model":"lst_035abc","choices":[{"index":0,"delta":{"provider_specific_fields":{}}}],"usage":{"prompt_tokens":3,"cost":1}}`)
	if _, keep, _ := c.cleanChatChunk(last, false); keep {
		t.Fatal("usage-only chunk should be swallowed")
	}
	out, keep, _ = c.cleanChatChunk(last, true)
	if !keep || strings.Contains(string(out), "lst_") || strings.Contains(string(out), "cost") {
		t.Fatalf("usage chunk: %s", out)
	}
	// 组内选路：model 已是统一名、没有非标准字段，原样转发
	same := []byte(`{"id":"c","model":"gpt-6-luna","choices":[{"index":0,"delta":{"content":"y"}}]}`)
	if out, keep, changed := c.cleanChatChunk(same, false); !keep || changed || string(out) != string(same) {
		t.Fatalf("same: %s", out)
	}
}

func TestCleanMessagesEvent(t *testing.T) {
	c := newRespCleaner("claude-sonnet-4")
	start := []byte(`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"lst_035abc","content":[],` +
		`"usage":{"input_tokens":5},"provider_specific_fields":{}}}`)
	out, ch := c.cleanMessagesEvent(start)
	if !ch || strings.Contains(string(out), "lst_") || strings.Contains(string(out), "provider_specific") || !strings.Contains(string(out), `"model":"claude-sonnet-4"`) {
		t.Fatalf("message_start: %s", out)
	}
	delta := []byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x","provider_specific_fields":{"a":1}}}`)
	out, ch = c.cleanMessagesEvent(delta)
	if !ch || strings.Contains(string(out), "provider_specific") || !strings.Contains(string(out), `"text":"x"`) {
		t.Fatalf("delta: %s", out)
	}
	md := []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}`)
	if out, ch := c.cleanMessagesEvent(md); ch || string(out) != string(md) {
		t.Fatalf("message_delta untouched: %s", out)
	}
	if got := string(sseFrame("message_start", []byte(`{}`))); got != "event: message_start\ndata: {}\n\n" {
		t.Fatalf("frame: %q", got)
	}
}

// 工具调用（审查补测）：chat 流式 tool_calls 分片、非流式 message.tool_calls、Claude tool_use / input_json_delta。
// arguments / partial_json 原样保留，model 改写，私有字段（含 tool_calls 元素里的）删掉。
func TestCleanToolCalls(t *testing.T) {
	c := newRespCleaner("gpt-x")
	chunk := []byte(`{"id":"c1","object":"chat.completion.chunk","model":"lst_1","choices":[{"index":0,"delta":{"role":"assistant",` +
		`"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"<北京>\"}"},` +
		`"provider_specific_fields":{"x":1}}],"provider_specific_fields":{"y":2}},"finish_reason":null}]}`)
	out, fwd, ch := c.cleanChatChunk(chunk, false)
	s := string(out)
	if !fwd || !ch || strings.Contains(s, "lst_") || strings.Contains(s, "provider_specific_fields") {
		t.Fatalf("chunk: fwd=%v ch=%v %s", fwd, ch, s)
	}
	m := mustObj(t, out)
	tc := m["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	fn := tc["function"].(map[string]any)
	if m["model"] != "gpt-x" || tc["id"] != "call_1" || fn["name"] != "get_weather" || fn["arguments"] != `{"city":"<北京>"}` {
		t.Fatalf("tool call fields: %s", s)
	}
	// 只有 arguments 增量的后续分片（没有 model 以外的私有字段）
	more := []byte(`{"id":"c1","model":"gpt-x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"}"}}]},"finish_reason":null}]}`)
	if got, fwd, ch := c.cleanChatChunk(more, false); !fwd || ch || string(got) != string(more) {
		t.Fatalf("clean arg chunk changed: %s", got)
	}

	body := []byte(`{"id":"r","object":"chat.completion","model":"lst_1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant",` +
		`"content":null,"tool_calls":[{"id":"call_2","type":"function","function":{"name":"f","arguments":"{\"a\":[1,2]}"},"provider_specific_fields":{}}]}}]}`)
	bs := string(c.cleanBody(body, false))
	if strings.Contains(bs, "provider_specific_fields") || strings.Contains(bs, "lst_") || !strings.Contains(bs, `"arguments":"{\"a\":[1,2]}"`) ||
		!strings.Contains(bs, `"finish_reason":"tool_calls"`) {
		t.Fatalf("body: %s", bs)
	}

	cc := newRespCleaner("claude-x")
	start := []byte(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"f","input":{},"provider_specific_fields":{}}}`)
	got, _ := cc.cleanMessagesEvent(start)
	gm := mustObj(t, got)
	cb := gm["content_block"].(map[string]any)
	if cb["type"] != "tool_use" || cb["id"] != "toolu_1" || cb["name"] != "f" || strings.Contains(string(got), "provider_specific_fields") {
		t.Fatalf("tool_use start: %s", got)
	}
	delta := []byte(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"a<b\""}}`)
	if got, ch := cc.cleanMessagesEvent(delta); ch || string(got) != string(delta) {
		t.Fatalf("input_json_delta changed: %s", got)
	}
	msg := []byte(`{"id":"m","type":"message","role":"assistant","model":"lst_9","content":[{"type":"tool_use","id":"toolu_2","name":"g","input":{"x":"<y>"}}],` +
		`"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":2}}`)
	ms := string(cc.cleanBody(msg, true))
	if strings.Contains(ms, "lst_") || !strings.Contains(ms, `"input":{"x":"<y>"}`) || !strings.Contains(ms, `"model":"claude-x"`) {
		t.Fatalf("messages body: %s", ms)
	}
}

// 每个流式分片都要整片解析：盯住开销。
func BenchmarkCleanChatChunk(b *testing.B) {
	c := newRespCleaner("gpt-x")
	d := []byte(`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1794490168,"model":"lst_035j5me4sww00",` +
		`"choices":[{"index":0,"delta":{"content":"Hello, this is a typical streamed token chunk."},"finish_reason":null}]}`)
	b.ReportAllocs()
	for b.Loop() {
		c.cleanChatChunk(d, false)
	}
}
