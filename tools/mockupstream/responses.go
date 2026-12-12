package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ---- OpenAI Responses API----
//
// POST /v1/responses（及 /responses，LiteLLM 的 openai/ 部署按 {api_base}/responses 调）：模拟原生支持 Responses 的上游，
// 供网关 /v1/responses 直通的测试用。回答内容与 chat 同一套规则（工具调用、上文召回、固定回答），后缀行为同样生效
// （e429 / e500 / e401 / redirect / slow / inflate / overheadN / midfail / nousage / fixedid）。
// usage 用 Responses 外形：input_tokens（含缓存）、output_tokens、input_tokens_details、output_tokens_details。

type rsInputItem struct {
	Type      string `json:"type"`
	Role      string `json:"role"`
	Content   any    `json:"content"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Output    any    `json:"output"`
}

type rsTool struct {
	Type       string         `json:"type"`
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters"`
}

// rsMessages 把 Responses 的 instructions + input 换成 chat 消息（只为复用 decideOpenAI 判定回答）。
func rsMessages(instructions string, input json.RawMessage) []oaMessage {
	var msgs []oaMessage
	if instructions != "" {
		msgs = append(msgs, oaMessage{Role: "system", Content: instructions})
	}
	var s string
	if json.Unmarshal(input, &s) == nil {
		return append(msgs, oaMessage{Role: "user", Content: s})
	}
	var items []rsInputItem
	_ = json.Unmarshal(input, &items)
	for _, it := range items {
		switch it.Type {
		case "", "message":
			msgs = append(msgs, oaMessage{Role: it.Role, Content: it.Content})
		case "function_call":
			msgs = append(msgs, oaMessage{Role: "assistant", Content: it.Name + it.Arguments})
		case "function_call_output":
			msgs = append(msgs, oaMessage{Role: "tool", Content: it.Output})
		}
	}
	return msgs
}

func responsesAPI(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model        string          `json:"model"`
		Stream       bool            `json:"stream"`
		Instructions string          `json:"instructions"`
		Input        json.RawMessage `json:"input"`
		Tools        []rsTool        `json:"tools"`
		ToolChoice   any             `json:"tool_choice"`
	}
	_ = json.Unmarshal(body, &req)
	record(r, req.Model, body)
	f := flags(req.Model)
	if errorOut(w, f) {
		return
	}
	msgs := rsMessages(req.Instructions, req.Input)
	var tools []oaTool
	for _, t := range req.Tools {
		if t.Type != "function" {
			continue
		}
		var ot oaTool
		ot.Type, ot.Function.Name, ot.Function.Parameters = "function", t.Name, t.Parameters
		tools = append(tools, ot)
	}
	choice := req.ToolChoice
	if m, ok := choice.(map[string]any); ok && m["name"] != nil {
		choice = map[string]any{"type": "function", "function": map[string]any{"name": m["name"]}}
	}
	rep := unsafeReply(decideOpenAI(msgs, tools, choice), f)
	in := 0
	for _, m := range msgs {
		b, _ := json.Marshal(m.Content)
		in += tokens(string(b))
	}
	out := rep.outTokens()
	reportIn, reportOut := in, out
	if f["inflate"] {
		reportIn, reportOut = in*3, out*3
	}
	reportIn += overheadN(f)
	id := respID(f, "resp_mock_")
	usage := map[string]any{"input_tokens": reportIn, "input_tokens_details": map[string]any{"cached_tokens": 0},
		"output_tokens": reportOut, "output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": reportIn + reportOut}
	itemID := "msg_" + strings.TrimPrefix(id, "resp_")
	var item map[string]any
	if rep.Tool != nil {
		itemID = "fc_" + strings.TrimPrefix(id, "resp_")
		item = map[string]any{"id": itemID, "type": "function_call", "status": "completed", "call_id": "call_" + strings.TrimPrefix(id, "resp_"),
			"name": rep.Tool.Name, "arguments": rep.argsJSON()}
	} else {
		item = map[string]any{"id": itemID, "type": "message", "status": "completed", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": rep.Text, "annotations": []any{}}}}
	}
	resp := func(status string, output []any, u any) map[string]any {
		return map[string]any{"id": id, "object": "response", "created_at": time.Now().Unix(), "status": status, "model": req.Model,
			"output": output, "usage": u, "error": nil, "incomplete_details": nil}
	}
	if f["slow"] {
		time.Sleep(2 * time.Second)
	}
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp("completed", []any{item}, usage))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	seq := 0
	send := func(typ string, v map[string]any) {
		v["type"], v["sequence_number"] = typ, seq
		seq++
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
		if fl != nil {
			fl.Flush()
		}
	}
	send("response.created", map[string]any{"response": resp("in_progress", []any{}, nil)})
	send("response.in_progress", map[string]any{"response": resp("in_progress", []any{}, nil)})
	var parts []string
	if rep.Tool != nil {
		added := map[string]any{}
		for k, v := range item {
			added[k] = v
		}
		added["arguments"], added["status"] = "", "in_progress"
		send("response.output_item.added", map[string]any{"output_index": 0, "item": added})
		parts = pieces(rep.argsJSON(), 8)
	} else {
		send("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"id": itemID, "type": "message",
			"status": "in_progress", "role": "assistant", "content": []any{}}})
		send("response.content_part.added", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		parts = pieces(rep.Text, 6)
	}
	delay := 20 * time.Millisecond
	if f["verylong"] {
		delay = 200 * time.Second / time.Duration(len(parts)+1)
	}
	for i, p := range parts {
		if f["midfail"] && i > 0 && i >= len(parts)/2 {
			send("response.failed", map[string]any{"response": map[string]any{"id": id, "object": "response", "status": "failed",
				"error": map[string]any{"code": "server_error", "message": "mock upstream SECRET-INTERNAL-DETAIL mid-stream"}}})
			return
		}
		if rep.Tool != nil {
			send("response.function_call_arguments.delta", map[string]any{"item_id": itemID, "output_index": 0, "delta": p})
		} else {
			send("response.output_text.delta", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "delta": p})
		}
		time.Sleep(delay)
	}
	if rep.Tool != nil {
		send("response.function_call_arguments.done", map[string]any{"item_id": itemID, "output_index": 0, "arguments": rep.argsJSON()})
	} else {
		send("response.output_text.done", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0, "text": rep.Text})
		send("response.content_part.done", map[string]any{"item_id": itemID, "output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": rep.Text, "annotations": []any{}}})
	}
	send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
	var u any = usage
	if f["nousage"] {
		u = nil
	}
	send("response.completed", map[string]any{"response": resp("completed", []any{item}, u)})
}
