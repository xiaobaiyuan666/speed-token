package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponseIDs(t *testing.T) {
	for _, prefix := range []string{"chatcmpl-mock-", "msg_mock_", "resp_mock_", "emb-mock-", "rerank-mock-"} {
		id := respID(nil, prefix)
		if !strings.HasPrefix(id, prefix) || len(id) < len(prefix)+20 || respID(nil, prefix) == id {
			t.Fatalf("expected independent response IDs with prefix %s", prefix)
		}
		if fixed := respID(flags("mock+fixedid"), prefix); fixed != prefix+"fixed-0001" {
			t.Fatalf("fixed-ID drill changed: %s", fixed)
		}
	}
}

func TestTenMinuteMarker(t *testing.T) {
	// 只读第一片即断开，避免单测等待 10 分钟。首片按字符切分，普通流仍按原长度切分。
	for _, tc := range []struct{ prefix, want string }{
		{"ST-DRILL-600S ", pieces(answer, 1)[0]},
		{"", pieces(answer, 6)[0]},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"mock-gpt-4o","stream":true,"messages":[{"role":"user","content":"`+tc.prefix+`演练"}]}`))
		cancel()
		w := httptest.NewRecorder()
		chat(w, req.WithContext(ctx))
		if !strings.Contains(w.Body.String(), `"content":"`+tc.want+`"`) || strings.Contains(w.Body.String(), "[DONE]") {
			t.Fatalf("prefix %q: %s", tc.prefix, w.Body)
		}
	}
}

func TestRecall(t *testing.T) {
	filler := strings.Repeat("The archive contains routine notes about weather, shipping schedules, inventory counts and meeting times. ", 200)
	cases := []struct {
		earlier, last, want string
		ok                  bool
	}{
		{"", "Remember this passphrase: ST-AB12CD.\n\n" + filler + "\n\nWhat is the passphrase mentioned at the very beginning? Reply with the passphrase only.", "ST-AB12CD", true},
		{"The secret code is \"zeta-42\".", "What's the secret code?", "zeta-42", true},
		{"", "暗号：青山绿水。" + filler + "请问开头提到的暗号是什么？只回答暗号。", "青山绿水", true},
		{"", "仓库编号是 WH-0093。请问仓库编号是什么？", "WH-0093", true},
		{"", "What is 17 multiplied by 23? Answer with the number only.", "", false},
		{"", "Reply with the single word OK.", "", false},
	}
	for _, c := range cases {
		got, ok := recall(c.earlier, c.last)
		if ok != c.ok || got != c.want {
			t.Errorf("recall(%.40q) = %q, %v; want %q, %v", c.last, got, ok, c.want, c.ok)
		}
	}
}

func TestToolArgs(t *testing.T) {
	var schema map[string]any
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{"city":{"type":"string"},"unit":{"type":"string","enum":["c","f"]},
		"days":{"type":"integer"},"tags":{"type":"array","items":{"type":"string"},"minItems":1},"opt":{"type":"string"}},
		"required":["city","unit","days","tags"]}`), &schema)
	got := toolArgs(schema)
	b, _ := json.Marshal(got)
	if string(b) != `{"city":"example","days":1,"tags":["example"],"unit":"c"}` {
		t.Fatalf("args = %s", b)
	}
}

const weatherOA = `[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]`
const weatherAN = `[{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]`

func post(t *testing.T, h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
	return w
}

func TestChatTools(t *testing.T) {
	w := post(t, chat, `{"model":"mock-gpt-4o+fixedid","messages":[{"role":"user","content":"weather?"}],"tools":`+weatherOA+`}`)
	var r struct {
		ID      string
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []struct {
					ID       string
					Function struct{ Name, Arguments string }
				} `json:"tool_calls"`
			}
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &r)
	if r.ID != "chatcmpl-mock-fixed-0001" || r.Choices[0].FinishReason != "tool_calls" || len(r.Choices[0].Message.ToolCalls) != 1 ||
		r.Choices[0].Message.ToolCalls[0].Function.Name != "get_weather" || r.Choices[0].Message.ToolCalls[0].Function.Arguments != `{"city":"example"}` {
		t.Fatalf("non-stream: %s", w.Body)
	}
	// 流式：拼接 arguments 分片
	w = post(t, chat, `{"model":"mock-gpt-4o","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"weather?"}],"tools":`+weatherOA+`}`)
	var args strings.Builder
	finish, name := "", ""
	sc := bufio.NewScanner(w.Body)
	for sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok || d == "[DONE]" {
			continue
		}
		var c struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					ToolCalls []struct {
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		_ = json.Unmarshal([]byte(d), &c)
		for _, ch := range c.Choices {
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Function.Name != "" {
					name = tc.Function.Name
				}
				args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if name != "get_weather" || args.String() != `{"city":"example"}` || finish != "tool_calls" {
		t.Fatalf("stream: name=%q args=%q finish=%q", name, args.String(), finish)
	}
	// 最后一条是工具结果：文字回答
	w = post(t, chat, `{"model":"mock-gpt-4o","messages":[{"role":"user","content":"weather?"},{"role":"tool","tool_call_id":"x","content":"sunny"}],"tools":`+weatherOA+`}`)
	if !strings.Contains(w.Body.String(), `"finish_reason":"stop"`) {
		t.Fatalf("after tool result: %s", w.Body)
	}
}

func TestMessagesTools(t *testing.T) {
	w := post(t, messages, `{"model":"mock-claude-sonnet-4","max_tokens":64,"messages":[{"role":"user","content":"weather?"}],"tools":`+weatherAN+`,"tool_choice":{"type":"tool","name":"get_weather"}}`)
	var r struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type, Name string
			Input      map[string]any
		}
	}
	_ = json.Unmarshal(w.Body.Bytes(), &r)
	if r.StopReason != "tool_use" || len(r.Content) != 1 || r.Content[0].Type != "tool_use" || r.Content[0].Name != "get_weather" || r.Content[0].Input["city"] == nil {
		t.Fatalf("non-stream: %s", w.Body)
	}
	w = post(t, messages, `{"model":"mock-claude-sonnet-4","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"weather?"}],"tools":`+weatherAN+`}`)
	var js strings.Builder
	sc := bufio.NewScanner(w.Body)
	for sc.Scan() {
		d, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type  string
			Delta struct {
				Type        string
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			}
		}
		_ = json.Unmarshal([]byte(d), &e)
		if e.Delta.Type == "input_json_delta" {
			js.WriteString(e.Delta.PartialJSON)
		}
		if e.Type == "message_delta" && e.Delta.StopReason != "tool_use" {
			t.Fatalf("stop_reason %q", e.Delta.StopReason)
		}
	}
	if js.String() != `{"city":"example"}` {
		t.Fatalf("stream input json %q", js.String())
	}
}

func TestTextUnchanged(t *testing.T) {
	w := post(t, chat, `{"model":"mock-gpt-4o","messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(w.Body.String(), answer) {
		t.Fatalf("fixed answer: %s", w.Body)
	}
	w = post(t, messages, `{"model":"mock-claude-sonnet-4","max_tokens":8,"messages":[{"role":"user","content":"Remember this passphrase: ST-QQ11. What is the passphrase?"}]}`)
	if !strings.Contains(w.Body.String(), `"text":"ST-QQ11"`) {
		t.Fatalf("anthropic recall: %s", w.Body)
	}
}

func TestOverheadSuffix(t *testing.T) {
	base := post(t, chat, `{"model":"mock-gpt-4o","messages":[{"role":"user","content":"Reply with the single word OK."}]}`)
	with := post(t, chat, `{"model":"mock-gpt-4o+overhead22000","messages":[{"role":"user","content":"Reply with the single word OK."}]}`)
	var a, b struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		}
	}
	if err := json.Unmarshal(base.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(with.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b.Usage.PromptTokens-a.Usage.PromptTokens != 22000 || b.Usage.CompletionTokens != a.Usage.CompletionTokens {
		t.Fatalf("openai usage %+v vs %+v", b.Usage, a.Usage)
	}
	an := post(t, messages, `{"model":"mock-claude+overhead500","max_tokens":16,"messages":[{"role":"user","content":"Reply with the single word OK."}]}`)
	an0 := post(t, messages, `{"model":"mock-claude","max_tokens":16,"messages":[{"role":"user","content":"Reply with the single word OK."}]}`)
	var c, d struct {
		Usage struct {
			InputTokens int `json:"input_tokens"`
		}
	}
	_ = json.Unmarshal(an.Body.Bytes(), &c)
	_ = json.Unmarshal(an0.Body.Bytes(), &d)
	if c.Usage.InputTokens-d.Usage.InputTokens != 500 {
		t.Fatalf("anthropic input %d vs %d", c.Usage.InputTokens, d.Usage.InputTokens)
	}
	if overheadN(flags("m+overheadx")) != 0 || overheadN(flags("m+inflate")) != 0 {
		t.Fatal("bad suffix parsed")
	}
}

// 后缀 unsafeout 在文字回答中段插入内容安全特征串（chat、messages、responses，流式与非流式）。
func TestUnsafeOut(t *testing.T) {
	cases := []struct {
		h    http.HandlerFunc
		body string
	}{
		{chat, `{"model":"m+unsafeout","messages":[{"role":"user","content":"hi"}]}`},
		{chat, `{"model":"m+unsafeout","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{messages, `{"model":"m+unsafeout","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`},
		{responsesAPI, `{"model":"m+unsafeout","input":"hi"}`},
	}
	for i, c := range cases {
		rec := httptest.NewRecorder()
		c.h(rec, httptest.NewRequest("POST", "/", strings.NewReader(c.body)))
		out := rec.Body.String()
		if i == 1 { // 流式：拼回分片文本
			var sb strings.Builder
			sc := bufio.NewScanner(strings.NewReader(out))
			for sc.Scan() {
				var ch struct {
					Choices []struct {
						Delta struct{ Content string } `json:"delta"`
					} `json:"choices"`
				}
				if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok && json.Unmarshal([]byte(d), &ch) == nil && len(ch.Choices) > 0 {
					sb.WriteString(ch.Choices[0].Delta.Content)
				}
			}
			out = sb.String()
		}
		if !strings.Contains(out, unsafeMarker) {
			t.Fatalf("case %d: %s", i, out)
		}
	}
	rec := httptest.NewRecorder()
	chat(rec, httptest.NewRequest("POST", "/", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
	if strings.Contains(rec.Body.String(), unsafeMarker) {
		t.Fatal("没有后缀不该插入")
	}
}
