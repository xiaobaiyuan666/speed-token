package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"speedtoken/server/internal/platform/httpx"
)

// /v1/responses 的协议转换：
// 上游不支持 Responses API 的挂牌，网关把 Responses 请求转成 chat/completions，再把 chat 结果（含流式分片）转回 Responses 格式。
//
// 请求侧（responsesToChat）：
//   - instructions → 第一条 system 消息；input 字符串 → 一条 user 消息；
//   - input 数组：message（role user / assistant / system / developer，content 字符串或 input_text / output_text / input_image / input_file 块）、
//     function_call（并进前一条 assistant 消息的 tool_calls）、function_call_output（role tool 消息）；reasoning 条目丢弃（上游不认）；
//   - tools 只转 type = function（{type, name, description, parameters, strict} → {type, function:{…}}）；tool_choice 同理；
//   - temperature、top_p、parallel_tool_calls、stream、service_tier 原样；max_output_tokens → max_tokens（buildBody 按模型改成 max_completion_tokens）；
//     text.format → response_format；reasoning.effort → reasoning_effort。
//   - 网关不保存会话状态：previous_response_id、conversation、background、prompt 模板、内置工具（web_search 等）、file_id 引用都转不了，
//     这类请求只能走原生支持 Responses 的挂牌（没有时 503 no_native_listing，写明哪个字段）。
//
// 响应侧（rspBuilder）：非流式和流式共用一个状态机，chat 的 delta 依次喂进去，产出 Responses 事件序列：
// response.created → response.in_progress →（reasoning / message / function_call 各条目的 output_item.added、
// reasoning_summary_text.delta、output_text.delta、function_call_arguments.delta、各自的 done）→ response.completed（带 usage；
// finish_reason = length / content_filter 时是 response.incomplete）。非流式取状态机最后的 response 对象。

// rspState 是一次 /v1/responses 请求的转换状态。
type rspState struct {
	chat    map[string]json.RawMessage // 转好的 chat/completions 请求体（model、stream_options、输出上限键在 buildBody 里补）
	convErr *apiErr                    // 转换不了的原因：只能走原生挂牌
	echo    map[string]json.RawMessage // 回给买家的请求回显字段（instructions、tools、temperature 等）
	native  bool                       // 本次尝试是否直通（attempt 里按目标挂牌设）
}

// Responses 请求里回显到 response 对象上的字段（与 OpenAI 行为一致：response 对象带着这些请求参数）。
var rspEchoKeys = []string{"instructions", "max_output_tokens", "parallel_tool_calls", "temperature", "top_p", "tool_choice",
	"tools", "text", "reasoning", "metadata", "truncation", "service_tier", "store"}

func needNative(field string) *apiErr {
	return newErr(httpx.CodeNoNativeListing,
		fmt.Sprintf("该模型当前没有原生支持 Responses API 的挂牌，请求里的 %s 无法转换成 chat/completions：请去掉它，或改用 /v1/chat/completions", field))
}

func rspBad(msg string) *apiErr { return newErr(httpx.CodeInvalidRequest, msg) }

type rspInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

type rspContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Refusal  string          `json:"refusal"`
	ImageURL json.RawMessage `json:"image_url"`
	FileID   string          `json:"file_id"`
	Detail   string          `json:"detail"`
	FileData string          `json:"file_data"`
	FileURL  string          `json:"file_url"`
	Filename string          `json:"filename"`
}

func isNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || string(t) == "null"
}

// responsesToChat 把 Responses 请求体转成 chat/completions 请求体。
// 第一个返回值总是尽量转好的 chat 体（转不了的部分跳过，输入侧平台计数也用它）；bad 是请求本身不合法（400，直接拒绝）；
// conv 是合法但转不了（只能走原生挂牌）。
func responsesToChat(body map[string]json.RawMessage) (chat map[string]json.RawMessage, bad, conv *apiErr) {
	chat = map[string]json.RawMessage{}
	noteConv := func(field string) {
		if conv == nil {
			conv = needNative(field)
		}
	}
	var msgs []map[string]any

	if raw, ok := body["instructions"]; ok && !isNull(raw) {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return chat, rspBad("instructions 必须是字符串"), nil
		}
		if s != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": s})
		}
	}

	raw := bytes.TrimSpace(body["input"])
	switch {
	case isNull(raw):
		if isNull(body["previous_response_id"]) && isNull(body["conversation"]) && isNull(body["prompt"]) {
			return chat, rspBad("缺少 input"), nil
		}
	case raw[0] == '"':
		var s string
		_ = json.Unmarshal(raw, &s)
		msgs = append(msgs, map[string]any{"role": "user", "content": s})
	case raw[0] == '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return chat, rspBad("input 必须是字符串或数组"), nil
		}
		for i, it := range items {
			var item rspInputItem
			if json.Unmarshal(it, &item) != nil {
				return chat, rspBad(fmt.Sprintf("input[%d] 必须是对象", i)), nil
			}
			typ := item.Type
			if typ == "" && item.Role != "" {
				typ = "message"
			}
			switch typ {
			case "message":
				m, e, cf := rspMessage(item, i)
				if e != nil {
					return chat, e, nil
				}
				if cf != "" {
					noteConv(cf)
				}
				if m != nil {
					msgs = append(msgs, m)
				}
			case "function_call":
				if item.CallID == "" || item.Name == "" {
					return chat, rspBad(fmt.Sprintf("input[%d] function_call 缺少 call_id 或 name", i)), nil
				}
				tc := map[string]any{"id": item.CallID, "type": "function",
					"function": map[string]any{"name": item.Name, "arguments": item.Arguments}}
				if n := len(msgs); n > 0 && msgs[n-1]["role"] == "assistant" {
					calls, _ := msgs[n-1]["tool_calls"].([]any)
					msgs[n-1]["tool_calls"] = append(calls, tc)
				} else {
					msgs = append(msgs, map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{tc}})
				}
			case "function_call_output":
				if item.CallID == "" {
					return chat, rspBad(fmt.Sprintf("input[%d] function_call_output 缺少 call_id", i)), nil
				}
				msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": item.CallID, "content": rspOutputText(item.Output)})
			case "reasoning":
				// 推理条目（含加密推理）只有原生上游认得；转换时丢弃，不影响对话语义
			case "item_reference":
				noteConv("input[].item_reference")
			default:
				noteConv("input[].type = " + truncate(typ, 40))
			}
		}
	default:
		return chat, rspBad("input 必须是字符串或数组"), nil
	}
	mb, _ := json.Marshal(msgs)
	if msgs == nil {
		mb = []byte("[]")
	}
	chat["messages"] = mb

	for _, k := range []string{"previous_response_id", "conversation", "prompt"} {
		if !isNull(body[k]) {
			noteConv(k)
		}
	}
	if raw := body["background"]; !isNull(raw) && string(bytes.TrimSpace(raw)) != "false" {
		noteConv("background")
	}

	// 工具
	if raw := body["tools"]; !isNull(raw) {
		var tools []map[string]json.RawMessage
		if json.Unmarshal(raw, &tools) != nil {
			return chat, rspBad("tools 必须是数组"), nil
		}
		var out []map[string]any
		for i, t := range tools {
			var typ string
			_ = json.Unmarshal(t["type"], &typ)
			if typ != "function" {
				noteConv("tools[].type = " + truncate(typ, 40))
				continue
			}
			var name string
			if json.Unmarshal(t["name"], &name) != nil || name == "" {
				return chat, rspBad(fmt.Sprintf("tools[%d] 缺少 name", i)), nil
			}
			fn := map[string]any{"name": name}
			for _, k := range []string{"description", "parameters", "strict"} {
				if v, ok := t[k]; ok && !isNull(v) {
					fn[k] = v
				}
			}
			out = append(out, map[string]any{"type": "function", "function": fn})
		}
		if len(out) > 0 {
			chat["tools"] = encodeJSON(out)
		}
	}
	if raw := bytes.TrimSpace(body["tool_choice"]); !isNull(raw) {
		if raw[0] == '"' {
			chat["tool_choice"] = raw
		} else {
			var tc struct {
				Type string `json:"type"`
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &tc) != nil {
				return chat, rspBad("tool_choice 格式不对"), nil
			}
			if tc.Type == "function" && tc.Name != "" {
				chat["tool_choice"] = encodeJSON(map[string]any{"type": "function", "function": map[string]any{"name": tc.Name}})
			} else {
				noteConv("tool_choice.type = " + truncate(tc.Type, 40))
			}
		}
	}

	// 采样与输出参数
	for _, k := range []string{"temperature", "top_p", "parallel_tool_calls", "stream", "service_tier"} {
		if v, ok := body[k]; ok && !isNull(v) {
			chat[k] = v
		}
	}
	if v, ok := body["max_output_tokens"]; ok && !isNull(v) {
		chat["max_tokens"] = v
	}
	if raw := body["text"]; !isNull(raw) {
		var tx struct {
			Format map[string]json.RawMessage `json:"format"`
		}
		if json.Unmarshal(raw, &tx) != nil {
			return chat, rspBad("text 必须是对象"), nil
		}
		var ft string
		_ = json.Unmarshal(tx.Format["type"], &ft)
		switch ft {
		case "", "text":
		case "json_object":
			chat["response_format"] = json.RawMessage(`{"type":"json_object"}`)
		case "json_schema":
			js := map[string]json.RawMessage{}
			for _, k := range []string{"name", "schema", "strict", "description"} {
				if v, ok := tx.Format[k]; ok && !isNull(v) {
					js[k] = v
				}
			}
			chat["response_format"] = encodeJSON(map[string]any{"type": "json_schema", "json_schema": js})
		default:
			noteConv("text.format.type = " + truncate(ft, 40))
		}
	}
	if raw := body["reasoning"]; !isNull(raw) {
		var rs struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(raw, &rs) == nil && rs.Effort != "" {
			chat["reasoning_effort"], _ = json.Marshal(rs.Effort)
		}
	}
	return chat, nil, conv
}

// rspMessage 转一条 message 条目。返回 chat 消息、请求错误、转不了的字段名。
func rspMessage(item rspInputItem, i int) (map[string]any, *apiErr, string) {
	role := item.Role
	switch role {
	case "user", "assistant", "system":
	case "developer":
		role = "system" // chat 的 developer 角色不是每家都认，按 system 发
	default:
		return nil, rspBad(fmt.Sprintf("input[%d] 的 role 不支持：%s", i, truncate(role, 20))), ""
	}
	raw := bytes.TrimSpace(item.Content)
	if isNull(raw) {
		return map[string]any{"role": role, "content": ""}, nil, ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return map[string]any{"role": role, "content": s}, nil, ""
	}
	var parts []rspContentPart
	if json.Unmarshal(raw, &parts) != nil {
		return nil, rspBad(fmt.Sprintf("input[%d] 的 content 必须是字符串或数组", i)), ""
	}
	var texts []string
	var out []map[string]any
	onlyText := true
	conv := ""
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			texts = append(texts, p.Text)
			out = append(out, map[string]any{"type": "text", "text": p.Text})
		case "refusal":
			texts = append(texts, p.Refusal)
			out = append(out, map[string]any{"type": "text", "text": p.Refusal})
		case "input_image":
			onlyText = false
			var u string
			_ = json.Unmarshal(p.ImageURL, &u)
			if u == "" {
				conv = "input_image.file_id"
				continue
			}
			img := map[string]any{"url": u}
			if p.Detail != "" {
				img["detail"] = p.Detail
			}
			out = append(out, map[string]any{"type": "image_url", "image_url": img})
		case "input_file":
			onlyText = false
			if p.FileData == "" {
				conv = "input_file.file_id / file_url"
				continue
			}
			f := map[string]any{"file_data": p.FileData}
			if p.Filename != "" {
				f["filename"] = p.Filename
			}
			out = append(out, map[string]any{"type": "file", "file": f})
		default:
			conv = "content[].type = " + truncate(p.Type, 40)
		}
	}
	// system / assistant 与纯文字的 user 消息合成一个字符串（兼容只认字符串 content 的上游）
	if onlyText || role != "user" {
		return map[string]any{"role": role, "content": strings.Join(texts, "\n")}, nil, conv
	}
	return map[string]any{"role": role, "content": out}, nil, conv
}

// rspOutputText 取 function_call_output.output 的文字：字符串原样，数组拼接各块的 text。
func rspOutputText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if isNull(raw) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var parts []rspContentPart
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}
	return string(raw)
}

// ---- 响应侧：chat → Responses ----

// rspUsageFromChat 把 chat 的 usage 换成 Responses 的 usage 外形（input_tokens 含缓存，与 prompt_tokens 同口径）。
func rspUsageFromChat(raw json.RawMessage) map[string]any {
	var u struct {
		PromptTokens        int64 `json:"prompt_tokens"`
		CompletionTokens    int64 `json:"completion_tokens"`
		TotalTokens         int64 `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
		CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
	}
	if isNull(raw) || json.Unmarshal(raw, &u) != nil {
		return nil
	}
	cached := u.CacheReadInputTokens
	if d := u.PromptTokensDetails; d != nil {
		cached = max(cached, d.CachedTokens)
	}
	var reasoning int64
	if d := u.CompletionTokensDetails; d != nil {
		reasoning = d.ReasoningTokens
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return map[string]any{"input_tokens": u.PromptTokens, "input_tokens_details": map[string]any{"cached_tokens": cached},
		"output_tokens": u.CompletionTokens, "output_tokens_details": map[string]any{"reasoning_tokens": reasoning}, "total_tokens": total}
}

// rspUsageToChat 把 Responses 的 usage 换成 chat 外形，交给 engine.ReadBodyUsage 按统一口径规范化（原生直通计量用）。
func rspUsageToChat(raw json.RawMessage) []byte {
	var u struct {
		InputTokens        *int64 `json:"input_tokens"`
		OutputTokens       *int64 `json:"output_tokens"`
		InputTokensDetails *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails *struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
	if isNull(raw) || json.Unmarshal(raw, &u) != nil || (u.InputTokens == nil && u.OutputTokens == nil) {
		return nil
	}
	var in, out, cached, reasoning int64
	if u.InputTokens != nil {
		in = *u.InputTokens
	}
	if u.OutputTokens != nil {
		out = *u.OutputTokens
	}
	if d := u.InputTokensDetails; d != nil {
		cached = d.CachedTokens
	}
	if d := u.OutputTokensDetails; d != nil {
		reasoning = d.ReasoningTokens
	}
	b, _ := json.Marshal(map[string]any{"usage": map[string]any{"prompt_tokens": in, "completion_tokens": out,
		"prompt_tokens_details":     map[string]any{"cached_tokens": cached},
		"completion_tokens_details": map[string]any{"reasoning_tokens": reasoning}}})
	return b
}

// rspItemState 是一个输出条目（reasoning / message / function_call）的累计状态。
type rspItemState struct {
	kind   string // reasoning / message / function_call
	index  int    // output_index
	id     string
	text   strings.Builder // reasoning 摘要、message 正文、function_call 参数
	callID string
	name   string
	closed bool
}

// rspBuilder 把 chat 的 delta 序列转成 Responses 事件与最终 response 对象。
type rspBuilder struct {
	id      string
	created int64
	model   string
	echo    map[string]json.RawMessage
	seq     int
	started bool
	items   []*rspItemState
	reason  *rspItemState         // 当前打开的推理条目
	msg     *rspItemState         // 当前打开的消息条目
	tools   map[int]*rspItemState // chat tool_calls[].index → 条目
	finish  string
	usage   map[string]any
	done    bool
}

func newRspBuilder(id, model string, created int64, echo map[string]json.RawMessage) *rspBuilder {
	return &rspBuilder{id: id, model: model, created: created, echo: echo, tools: map[int]*rspItemState{}}
}

// rspResponseID 用网关请求 ID 派生 response id（resp_ 前缀，买家可拿它在控制台按请求号查）。
func rspResponseID(reqID string) string {
	return "resp_" + strings.TrimPrefix(reqID, "req_")
}

func (b *rspBuilder) ev(out *[]byte, typ string, payload map[string]any) {
	if out == nil {
		return
	}
	payload["type"] = typ
	payload["sequence_number"] = b.seq
	b.seq++
	*out = append(*out, sseFrame(typ, encodeJSON(payload))...)
}

// response 返回当前的 response 对象（status 由调用方给）。
func (b *rspBuilder) response(status string) map[string]any {
	r := map[string]any{"id": b.id, "object": "response", "created_at": b.created, "status": status, "model": b.model,
		"error": nil, "incomplete_details": nil, "output": b.outputItems(), "parallel_tool_calls": true, "previous_response_id": nil,
		"tool_choice": "auto", "tools": []any{}, "text": map[string]any{"format": map[string]any{"type": "text"}},
		"reasoning": map[string]any{"effort": nil, "summary": nil}, "truncation": "disabled", "metadata": map[string]any{},
		"store": false, "instructions": nil, "max_output_tokens": nil, "temperature": nil, "top_p": nil, "usage": nil}
	for k, v := range b.echo {
		if !isNull(v) {
			r[k] = v
		}
	}
	r["store"] = false // 转换模式不保存响应（没有服务端会话状态）
	if status == "completed" || status == "incomplete" {
		r["usage"] = b.usage
	}
	if status == "incomplete" {
		reason := "max_output_tokens"
		if b.finish == "content_filter" {
			reason = "content_filter"
		}
		r["incomplete_details"] = map[string]any{"reason": reason}
	}
	return r
}

func (b *rspBuilder) itemObject(it *rspItemState) map[string]any {
	status := "in_progress"
	if it.closed {
		status = "completed"
	}
	switch it.kind {
	case "reasoning":
		summary := []any{}
		if it.closed && it.text.Len() > 0 {
			summary = append(summary, map[string]any{"type": "summary_text", "text": it.text.String()})
		}
		return map[string]any{"id": it.id, "type": "reasoning", "summary": summary}
	case "function_call":
		args := ""
		if it.closed {
			args = it.text.String()
		}
		return map[string]any{"id": it.id, "type": "function_call", "status": status, "call_id": it.callID, "name": it.name, "arguments": args}
	default:
		content := []any{}
		if it.closed {
			content = append(content, map[string]any{"type": "output_text", "text": it.text.String(), "annotations": []any{}})
		}
		return map[string]any{"id": it.id, "type": "message", "status": status, "role": "assistant", "content": content}
	}
}

func (b *rspBuilder) outputItems() []any {
	out := make([]any, 0, len(b.items))
	for _, it := range b.items {
		out = append(out, b.itemObject(it))
	}
	return out
}

func (b *rspBuilder) newItem(out *[]byte, kind, prefix string) *rspItemState {
	it := &rspItemState{kind: kind, index: len(b.items), id: fmt.Sprintf("%s_%s_%d", prefix, strings.TrimPrefix(b.id, "resp_"), len(b.items))}
	b.items = append(b.items, it)
	return it
}

func (b *rspBuilder) start(out *[]byte) {
	if b.started {
		return
	}
	b.started = true
	b.ev(out, "response.created", map[string]any{"response": b.response("in_progress")})
	b.ev(out, "response.in_progress", map[string]any{"response": b.response("in_progress")})
}

func (b *rspBuilder) closeReason(out *[]byte) {
	it := b.reason
	if it == nil {
		return
	}
	b.reason = nil
	it.closed = true
	text := it.text.String()
	b.ev(out, "response.reasoning_summary_text.done", map[string]any{"item_id": it.id, "output_index": it.index, "summary_index": 0, "text": text})
	b.ev(out, "response.reasoning_summary_part.done", map[string]any{"item_id": it.id, "output_index": it.index, "summary_index": 0,
		"part": map[string]any{"type": "summary_text", "text": text}})
	b.ev(out, "response.output_item.done", map[string]any{"output_index": it.index, "item": b.itemObject(it)})
}

func (b *rspBuilder) closeMsg(out *[]byte) {
	it := b.msg
	if it == nil {
		return
	}
	b.msg = nil
	it.closed = true
	text := it.text.String()
	b.ev(out, "response.output_text.done", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0, "text": text})
	b.ev(out, "response.content_part.done", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}}})
	b.ev(out, "response.output_item.done", map[string]any{"output_index": it.index, "item": b.itemObject(it)})
}

func (b *rspBuilder) closeTool(out *[]byte, it *rspItemState) {
	if it.closed {
		return
	}
	it.closed = true
	b.ev(out, "response.function_call_arguments.done", map[string]any{"item_id": it.id, "output_index": it.index, "arguments": it.text.String()})
	b.ev(out, "response.output_item.done", map[string]any{"output_index": it.index, "item": b.itemObject(it)})
}

// rspChatDelta 是 chat 的 message / delta 里转换要用的部分。
type rspChatDelta struct {
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        string          `json:"reasoning"`
	Refusal          string          `json:"refusal"`
	ToolCalls        []struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func chatText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if isNull(raw) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var sb strings.Builder
	for _, p := range parts {
		sb.WriteString(p.Text)
	}
	return sb.String()
}

// delta 喂入一个 chat delta（流式分片的 choices[0].delta，或非流式的 choices[0].message）。out 为 nil 时不产出事件。
func (b *rspBuilder) delta(out *[]byte, d rspChatDelta) {
	b.start(out)
	if r := d.ReasoningContent + d.Reasoning; r != "" {
		if b.reason == nil {
			b.closeMsg(out)
			it := b.newItem(out, "reasoning", "rs")
			b.reason = it
			b.ev(out, "response.output_item.added", map[string]any{"output_index": it.index, "item": b.itemObject(it)})
			b.ev(out, "response.reasoning_summary_part.added", map[string]any{"item_id": it.id, "output_index": it.index, "summary_index": 0,
				"part": map[string]any{"type": "summary_text", "text": ""}})
		}
		b.reason.text.WriteString(r)
		b.ev(out, "response.reasoning_summary_text.delta", map[string]any{"item_id": b.reason.id, "output_index": b.reason.index,
			"summary_index": 0, "delta": r})
	}
	if t := chatText(d.Content) + d.Refusal; t != "" {
		b.closeReason(out)
		if b.msg == nil {
			it := b.newItem(out, "message", "msg")
			b.msg = it
			b.ev(out, "response.output_item.added", map[string]any{"output_index": it.index, "item": b.itemObject(it)})
			b.ev(out, "response.content_part.added", map[string]any{"item_id": it.id, "output_index": it.index, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		}
		b.msg.text.WriteString(t)
		b.ev(out, "response.output_text.delta", map[string]any{"item_id": b.msg.id, "output_index": b.msg.index, "content_index": 0, "delta": t})
	}
	for i, tc := range d.ToolCalls {
		idx := i
		if tc.Index != nil {
			idx = *tc.Index
		}
		it := b.tools[idx]
		if it == nil {
			b.closeReason(out)
			b.closeMsg(out)
			it = b.newItem(out, "function_call", "fc")
			it.callID, it.name = tc.ID, tc.Function.Name
			if it.callID == "" {
				it.callID = "call_" + it.id
			}
			b.tools[idx] = it
			b.ev(out, "response.output_item.added", map[string]any{"output_index": it.index, "item": b.itemObject(it)})
		} else if it.name == "" && tc.Function.Name != "" {
			it.name = tc.Function.Name
		}
		if a := tc.Function.Arguments; a != "" {
			it.text.WriteString(a)
			b.ev(out, "response.function_call_arguments.delta", map[string]any{"item_id": it.id, "output_index": it.index, "delta": a})
		}
	}
}

// status 是收尾时的 response 状态：finish_reason = length / content_filter 记 incomplete。
func (b *rspBuilder) status() string {
	if b.finish == "length" || b.finish == "content_filter" {
		return "incomplete"
	}
	return "completed"
}

// end 收尾：关掉还开着的条目，产出 response.completed（或 response.incomplete）。只产出一次。
func (b *rspBuilder) end(out *[]byte) {
	if b.done {
		return
	}
	b.start(out)
	b.done = true
	b.closeReason(out)
	b.closeMsg(out)
	for _, it := range b.items {
		if it.kind == "function_call" {
			b.closeTool(out, it)
		}
	}
	st := b.status()
	b.ev(out, "response."+st, map[string]any{"response": b.response(st)})
}

// failed 产出 response.failed（流式中途出错，已经写出 200 之后）：错误只带平台错误码与固定文案。
func (b *rspBuilder) failed(e *apiErr, requestID string) []byte {
	var out []byte
	b.done = true
	r := b.response("failed")
	r["error"] = map[string]any{"code": e.Code, "message": e.Message, "request_id": requestID}
	b.ev(&out, "response.failed", map[string]any{"response": r})
	return out
}

// chatChunk 是 chat 流式分片里转换要用的部分。
type chatChunk struct {
	Choices []struct {
		Delta        rspChatDelta `json:"delta"`
		Message      rspChatDelta `json:"message"`
		FinishReason *string      `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

// feedChunk 喂入一个 chat 流式分片的 data（JSON），返回要写给买家的 Responses 事件。
func (b *rspBuilder) feedChunk(data []byte) []byte {
	var c chatChunk
	if json.Unmarshal(data, &c) != nil {
		return nil
	}
	var out []byte
	b.start(&out)
	for _, ch := range c.Choices {
		b.delta(&out, ch.Delta)
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			b.finish = *ch.FinishReason
		}
	}
	if u := rspUsageFromChat(c.Usage); u != nil {
		b.usage = u
	}
	return out
}

// chatBodyToResponse 把非流式 chat completion 转成 Responses 的 response 对象 JSON。
func (b *rspBuilder) chatBodyToResponse(body []byte) ([]byte, bool) {
	var c chatChunk
	if json.Unmarshal(body, &c) != nil {
		return nil, false
	}
	for _, ch := range c.Choices[:min(1, len(c.Choices))] {
		b.delta(nil, ch.Message)
		if ch.FinishReason != nil {
			b.finish = *ch.FinishReason
		}
	}
	b.usage = rspUsageFromChat(c.Usage)
	b.end(nil)
	return encodeJSON(b.response(b.status())), true
}
