package playground

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 请求体校验与生成（纯函数）。
func TestBuildBody(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	n := func(v int64) *int64 { return &v }
	in := chatReq{Model: " m1@abc123 ", System: "你是助手", Messages: []chatMsg{{"user", "你好"}, {"assistant", "嗨"}, {"user", "再说一句"}},
		Temperature: f(0.7), TopP: f(1), MaxTokens: n(256)}
	b, err := buildBody(&in)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Model    string    `json:"model"`
		Messages []chatMsg `json:"messages"`
		Stream   bool      `json:"stream"`
		Opts     struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		Temperature float64 `json:"temperature"`
		TopP        float64 `json:"top_p"`
		MaxTokens   int64   `json:"max_tokens"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "m1@abc123" || !got.Stream || !got.Opts.IncludeUsage || len(got.Messages) != 4 || got.Messages[0].Role != "system" ||
		got.Messages[3].Content != "再说一句" || got.Temperature != 0.7 || got.TopP != 1 || got.MaxTokens != 256 {
		t.Fatalf("body %s", b)
	}
	// 没给的参数不带（交给模型默认值）；空白系统提示不带
	b, _ = buildBody(&chatReq{Model: "m1", System: "  ", Messages: []chatMsg{{"user", "hi"}}})
	if s := string(b); strings.Contains(s, "temperature") || strings.Contains(s, "max_tokens") || strings.Contains(s, "system") {
		t.Fatalf("defaults %s", s)
	}
	bad := []chatReq{
		{Model: "", Messages: []chatMsg{{"user", "x"}}},
		{Model: "m", Messages: nil},
		{Model: "m", Messages: []chatMsg{{"system", "x"}}},
		{Model: "m", Messages: []chatMsg{{"user", "  "}}},
		{Model: "m", Messages: []chatMsg{{"user", "x"}, {"assistant", "y"}}},
		{Model: "m", Messages: []chatMsg{{"user", "x"}}, Temperature: f(2.5)},
		{Model: "m", Messages: []chatMsg{{"user", "x"}}, TopP: f(0)},
		{Model: "m", Messages: []chatMsg{{"user", "x"}}, MaxTokens: n(0)},
		{Model: "m", Messages: []chatMsg{{"user", "x"}}, MaxTokens: n(maxTokensLimit + 1)},
		{Model: "m", Messages: []chatMsg{{"user", strings.Repeat("字", maxTotalRunes+1)}}},
		{Model: "m", System: strings.Repeat("字", maxSystemRunes+1), Messages: []chatMsg{{"user", "x"}}},
	}
	for i := range bad {
		if _, err := buildBody(&bad[i]); err == nil {
			t.Fatalf("bad[%d] accepted", i)
		}
	}
	many := make([]chatMsg, maxMessages+1)
	for i := range many {
		many[i] = chatMsg{"user", "x"}
	}
	if _, err := buildBody(&chatReq{Model: "m", Messages: many}); err == nil {
		t.Fatal("too many messages accepted")
	}
	if m, s := baseModel("gpt-x@ab12cd"); m != "gpt-x" || s != "ab12cd" {
		t.Fatal(m, s)
	}
	if m, s := baseModel("gpt-x"); m != "gpt-x" || s != "" {
		t.Fatal(m, s)
	}
}

// 网关 SSE 按任意位置切开写入，转写成 start / delta / done 事件；错误分片转成 error 事件。
func TestRelayTranscribe(t *testing.T) {
	rec := httptest.NewRecorder()
	tr := &turn{w: rec, rc: http.NewResponseController(rec), model: "m1"}
	tr.rel = &relay{h: http.Header{}, onData: tr.onData}
	tr.rel.h.Set("Content-Type", "text/event-stream; charset=utf-8")
	tr.rel.h.Set("X-ST-Request-Id", "req_1")
	tr.rel.h.Set("X-ST-Listing", "abc123")
	tr.rel.WriteHeader(200)
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"你\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"想\"}}]}\r\n\r\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"好\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n" +
		"data: [DONE]\n\n"
	for i := 0; i < len(stream); i += 7 {
		_, _ = tr.rel.Write([]byte(stream[i:min(i+7, len(stream))]))
	}
	out := rec.Body.String()
	if strings.Count(out, "event: start") != 1 || strings.Count(out, "event: delta") != 3 || !strings.Contains(out, `"r":"想"`) || !strings.Contains(out, `"c":"好"`) {
		t.Fatalf("events %s", out)
	}
	if !strings.Contains(out, `"request_id":"req_1"`) || !strings.Contains(out, `"listing":"abc123"`) {
		t.Fatalf("start %s", out)
	}
	if tr.usage == nil || tr.usage.PromptTokens != 10 || tr.usage.CachedTokens != 4 || tr.finish != "stop" || tr.ttft == nil {
		t.Fatalf("state %+v %+v", tr.usage, tr)
	}
	_, _ = tr.rel.Write([]byte("data: {\"error\":{\"code\":\"upstream_error\",\"message\":\"上游出错\"}}\n\n"))
	if !tr.failed || !strings.Contains(rec.Body.String(), "event: error") || !strings.Contains(rec.Body.String(), `"partial":true`) {
		t.Fatalf("error %s", rec.Body.String())
	}

	// 非流式（错误体）缓存下来，不当 SSE 解析
	r2 := &relay{h: http.Header{}}
	r2.h.Set("Content-Type", "application/json")
	r2.WriteHeader(402)
	_, _ = r2.Write([]byte(`{"error":{"code":"insufficient_balance"}}`))
	if r2.sse || !strings.Contains(r2.raw.String(), "insufficient_balance") {
		t.Fatal("non-sse")
	}
}

func TestParseIDs(t *testing.T) {
	r := httptest.NewRequest("GET", "/x?ids=req_a,req_b&ids=req_a&ids=,req_c", nil)
	got := parseIDs(r)
	if strings.Join(got, "|") != "req_a|req_b|req_c" {
		t.Fatal(got)
	}
}

// 中途错误按错误码的 HTTP 状态（content_blocked 400），表里没有的码仍按 502。
func TestMidStreamErrorStatus(t *testing.T) {
	for code, want := range map[string]string{"content_blocked": `"status":400`, "upstream_error": `"status":502`, "weird_code": `"status":502`} {
		rec := httptest.NewRecorder()
		tr := &turn{w: rec, rc: http.NewResponseController(rec), model: "m1"}
		tr.rel = &relay{h: http.Header{}, onData: tr.onData}
		tr.rel.h.Set("Content-Type", "text/event-stream; charset=utf-8")
		tr.rel.WriteHeader(200)
		_, _ = tr.rel.Write([]byte("data: {\"error\":{\"code\":\"" + code + "\",\"message\":\"x\"}}\n\n"))
		if out := rec.Body.String(); !strings.Contains(out, "event: error") || !strings.Contains(out, want) {
			t.Fatalf("%s: %s", code, out)
		}
	}
}
