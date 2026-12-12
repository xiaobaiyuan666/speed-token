package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// 能力模拟（默认支持；notools / novision / nojson 缺能力）。
const imgOA = `[{"type":"text","text":"What color is this image?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`
const imgAN = `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"text","text":"What color?"}]`

func chatText(t *testing.T, body string) (int, string) {
	t.Helper()
	w := post(t, chat, body)
	if w.Code != 200 {
		return w.Code, w.Body.String()
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil || len(r.Choices) == 0 {
		t.Fatalf("decode %s", w.Body.String())
	}
	return 200, r.Choices[0].Message.Content
}

func TestCapFlags(t *testing.T) {
	for _, c := range []struct {
		model      string
		nt, nv, nj bool
	}{
		{"mock-gpt-4o", false, false, false},
		{"mock-gpt-4o+notools", true, false, false},
		{"mock-gpt-4o-novision", false, true, false},
		{"mock-gpt-4o-nojson+slow", false, false, true},
		{"mock-gpt-4o+notools+novision+nojson", true, true, true},
	} {
		nt, nv, nj := capFlags(c.model)
		if nt != c.nt || nv != c.nv || nj != c.nj {
			t.Errorf("%s = %v %v %v", c.model, nt, nv, nj)
		}
	}
}

func TestChatCaps(t *testing.T) {
	// 图片：支持时回答描述；novision 400
	if code, text := chatText(t, `{"model":"mock-gpt-4o","messages":[{"role":"user","content":`+imgOA+`}]}`); code != 200 || !strings.Contains(text, "red") {
		t.Fatalf("vision %d %s", code, text)
	}
	if code, _ := chatText(t, `{"model":"mock-gpt-4o-novision","messages":[{"role":"user","content":`+imgOA+`}]}`); code != 400 {
		t.Fatalf("novision %d", code)
	}
	// JSON 模式：支持时回答可解析的 JSON；nojson 忽略
	jreq := func(model string) string {
		return `{"model":"` + model + `","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"Return JSON. Output JSON only."}]}`
	}
	code, text := chatText(t, jreq("mock-gpt-4o"))
	var m map[string]any
	if code != 200 || json.Unmarshal([]byte(text), &m) != nil {
		t.Fatalf("json %d %s", code, text)
	}
	if code, text := chatText(t, jreq("mock-gpt-4o+nojson")); code != 200 || json.Unmarshal([]byte(text), &m) == nil {
		t.Fatalf("nojson %d %s", code, text)
	}
	// 工具：notools 400；默认照常返回 tool_calls
	if w := post(t, chat, `{"model":"mock-gpt-4o-notools","messages":[{"role":"user","content":"weather?"}],"tools":`+weatherOA+`}`); w.Code != 400 {
		t.Fatalf("notools %d", w.Code)
	}
	if w := post(t, chat, `{"model":"mock-gpt-4o","messages":[{"role":"user","content":"weather?"}],"tools":`+weatherOA+`}`); w.Code != 200 || !strings.Contains(w.Body.String(), "tool_calls") {
		t.Fatalf("tools %d %s", w.Code, w.Body.String())
	}
	// 不用到能力的请求不受后缀影响
	if code, _ := chatText(t, `{"model":"mock-gpt-4o+notools+novision","messages":[{"role":"user","content":"hi"}]}`); code != 200 {
		t.Fatalf("plain %d", code)
	}
}

func TestMessagesCaps(t *testing.T) {
	w := post(t, messages, `{"model":"mock-claude","max_tokens":16,"messages":[{"role":"user","content":`+imgAN+`}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "red") {
		t.Fatalf("vision %d %s", w.Code, w.Body.String())
	}
	if w := post(t, messages, `{"model":"mock-claude+novision","max_tokens":16,"messages":[{"role":"user","content":`+imgAN+`}]}`); w.Code != 400 {
		t.Fatalf("novision %d", w.Code)
	}
	if w := post(t, messages, `{"model":"mock-claude+notools","max_tokens":16,"messages":[{"role":"user","content":"weather?"}],"tools":`+weatherAN+`}`); w.Code != 400 {
		t.Fatalf("notools %d", w.Code)
	}
	w = post(t, messages, `{"model":"mock-claude","max_tokens":64,"messages":[{"role":"user","content":"Return {\"ok\":true}. Output JSON only."}]}`)
	if !strings.Contains(w.Body.String(), `\"ok\": true`) {
		t.Fatalf("json %s", w.Body.String())
	}
}
