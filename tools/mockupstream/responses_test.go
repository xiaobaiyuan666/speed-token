package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// Responses API 假上游。

func TestResponsesText(t *testing.T) {
	w := post(t, responsesAPI, `{"model":"mock-gpt-4o","instructions":"短","input":"hello"}`)
	var r struct {
		Object string
		Status string
		Output []struct {
			Type    string
			Content []struct{ Type, Text string }
		}
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r.Object != "response" || r.Status != "completed" || len(r.Output) != 1 || r.Output[0].Content[0].Text != answer ||
		r.Usage.InputTokens <= 0 || r.Usage.OutputTokens != tokens(answer) {
		t.Fatalf("resp = %s", w.Body.String())
	}
}

func TestResponsesToolsStream(t *testing.T) {
	tools := `[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]`
	w := post(t, responsesAPI, `{"model":"mock-gpt-4o","stream":true,"input":[{"role":"user","content":"weather?"}],"tools":`+tools+`}`)
	body := w.Body.String()
	var args strings.Builder
	var last map[string]any
	for _, blk := range strings.Split(body, "\n\n") {
		_, data, ok := strings.Cut(blk, "data: ")
		if !ok {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		if ev["type"] == "response.function_call_arguments.delta" {
			args.WriteString(ev["delta"].(string))
		}
		last = ev
	}
	if args.String() != `{"city":"example"}` || last["type"] != "response.completed" {
		t.Fatalf("args = %q body = %s", args.String(), body)
	}
	u := last["response"].(map[string]any)["usage"].(map[string]any)
	if u["input_tokens"].(float64) <= 0 {
		t.Fatalf("usage = %v", u)
	}
	// 工具结果回来后改为文字回答
	w = post(t, responsesAPI, `{"model":"mock-gpt-4o","input":[{"role":"user","content":"weather?"},
		{"type":"function_call","call_id":"c1","name":"get_weather","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"sunny"}],"tools":`+tools+`}`)
	if !strings.Contains(w.Body.String(), `"output_text"`) {
		t.Fatalf("after tool output: %s", w.Body.String())
	}
}

func TestResponsesFlags(t *testing.T) {
	if w := post(t, responsesAPI, `{"model":"mock-gpt-4o+e429","input":"x"}`); w.Code != 429 {
		t.Fatalf("e429: %d", w.Code)
	}
	w := post(t, responsesAPI, `{"model":"mock-gpt-4o+midfail","stream":true,"input":"x"}`)
	if !strings.Contains(w.Body.String(), "response.failed") || strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("midfail: %s", w.Body.String())
	}
}
