package gateway

import (
	"bytes"
	"encoding/json"

	"speedtoken/server/internal/platform/tokencount"
)

// 平台计数：网关转发的同时在内存里数输入和输出 token，
// 请求结束只把数字写进 request_meters，不保留正文。
//
// 计数器本身（字符分类、系数、拟合信息）在 platform/tokencount，系数来自该模型当前验真基线的 meter_coef。
// 基线选中了真实分词器（meter_coef.tokenizer.name）时，计数用真实分词器 + 聊天格式常数（platform/tokenizer），
// 流式输出逐片喂入、攒够 16KB 先数稳定部分；字符估算只在没有合格分词器时兜底（这时交叉校验只记录）。
// 本文件只负责按协议从请求体和响应里取出要数的文本。图片、音频、文件等内容类型数不了，记 count_skipped。

// Coef 是计数系数（见 tokencount.Coef）。
type Coef = tokencount.Coef

// Counter 是可以分片累加的计数器（见 tokencount.Counter）。
type Counter = tokencount.Counter

// DefaultCoef 是没有校准基线时的系数。
var DefaultCoef = tokencount.DefaultCoef

// NewCounter 创建计数器。
func NewCounter(c Coef) *Counter { return tokencount.NewCounter(c) }

// newInputCounter 创建输入侧计数器：真实分词器最多数 MaxTokenizerBytes 字节（选路前同步数，防大请求拖住 CPU）。
func newInputCounter(c Coef) *Counter {
	cnt := tokencount.NewCounter(c)
	cnt.LimitBytes(tokencount.MaxTokenizerBytes)
	return cnt
}

// outCounter 是输出侧计数：可见正文（含工具调用）与可见推理（reasoning_content）分开数。
// 推理单独数是为了与上游 usage 对齐口径：上游报了 reasoning_tokens 时 billing 用「输出 − 推理」比正文，没报时用输出总量比正文 + 推理。
type outCounter struct {
	main, reason *Counter
	// 工具调用格式校验（toolcheck.go）；请求没带工具时为 nil
	tc *toolCheck
	// 结构化输出校验（toolcheck.go 的 jsonCheck）；请求没要求 JSON 输出时为 nil
	jc *jsonCheck
	// 部分上游只给停止原因，不另发终止帧。多候选必须逐个结束。
	stopped  bool // Messages
	expected int
	choices  map[int]bool
}

func (o *outCounter) streamFinished() bool {
	if o.stopped {
		return true
	}
	if len(o.choices) < max(1, o.expected) {
		return false
	}
	for _, finished := range o.choices {
		if !finished {
			return false
		}
	}
	return true
}

func newOutCounter(c Coef) *outCounter {
	return &outCounter{main: tokencount.NewCounter(c), reason: tokencount.NewCounter(c)}
}

// Tokens 是可见输出合计（正文 + 推理），Reasoning 是其中推理部分。
func (o *outCounter) Tokens() int64    { return o.main.Tokens() + o.reason.Tokens() }
func (o *outCounter) Reasoning() int64 { return o.reason.Tokens() }
func (o *outCounter) Skipped() bool    { return o.main.Skipped() || o.reason.Skipped() }
func (o *outCounter) Calibrated() bool { return o.main.Calibrated(0) && o.reason.Calibrated(0) }

// countTools 处理请求里的工具定义：已校准时加上隐藏开销并数 JSON 文本；没校准时标记无法计数。
func countTools(c *Counter, defs ...json.RawMessage) {
	n := 0
	for _, raw := range defs {
		var arr []json.RawMessage
		if json.Unmarshal(bytes.TrimSpace(raw), &arr) == nil {
			n += len(arr)
		}
	}
	if n == 0 {
		return
	}
	if c.Coef().ToolBase <= 0 && c.Coef().PerTool <= 0 {
		c.Skip()
		return
	}
	c.AddOverhead(c.Coef().ToolBase + c.Coef().PerTool*float64(n))
	for _, raw := range defs {
		countJSONText(c, raw)
	}
}

// ---- 输入侧 ----

// countChatInput 数 /v1/chat/completions 的输入：messages 的文本、名字、工具调用参数，以及工具定义。
func countChatInput(c *Counter, body map[string]json.RawMessage) {
	c.AddBase()
	var msgs []struct {
		Role      string          `json:"role"`
		Content   json.RawMessage `json:"content"`
		Name      string          `json:"name"`
		ToolCalls []struct {
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
		ReasoningContent string `json:"reasoning_content"`
	}
	_ = json.Unmarshal(body["messages"], &msgs)
	for _, m := range msgs {
		c.MessageRole(m.Role)
		if m.Name != "" {
			c.Name()
			c.Add(m.Name)
			c.Break()
		}
		countChatContent(c, m.Content)
		if len(m.ToolCalls) > 0 {
			c.Unsure() // 历史工具调用的隐藏格式各家不公开
		}
		for _, tc := range m.ToolCalls {
			c.Break()
			c.Add(tc.Function.Name)
			c.Break()
			c.Add(tc.Function.Arguments)
		}
		if m.ReasoningContent != "" {
			c.Break()
			c.Add(m.ReasoningContent)
		}
	}
	countTools(c, body["tools"], body["functions"])
	countJSONText(c, body["response_format"])
}

func countChatContent(c *Counter, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == 'n' {
		return
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		c.Add(s)
		return
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for _, p := range parts {
		c.Break()
		switch p.Type {
		case "text", "input_text", "":
			c.Add(p.Text)
		default: // image_url、input_audio、file …
			c.Skip()
		}
	}
}

// countMessagesInput 数 /v1/messages 的输入：system、messages 内容块（text、thinking、tool_use、tool_result）与工具定义。
func countMessagesInput(c *Counter, body map[string]json.RawMessage) {
	c.AddBase()
	if sys := bytes.TrimSpace(body["system"]); len(sys) > 0 {
		c.MessageRole("system")
		countAnthropicContent(c, sys)
	}
	var msgs []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(body["messages"], &msgs)
	for _, m := range msgs {
		c.MessageRole(m.Role)
		countAnthropicContent(c, m.Content)
	}
	countTools(c, body["tools"])
}

func countAnthropicContent(c *Counter, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == 'n' {
		return
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		c.Add(s)
		return
	}
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
		Content  json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		c.Break()
		switch b.Type {
		case "text":
			c.Add(b.Text)
		case "thinking":
			c.Add(b.Thinking)
		case "redacted_thinking":
			c.Skip()
		case "tool_use":
			c.Unsure()
			c.Add(b.Name)
			c.Break()
			countJSONText(c, b.Input)
		case "tool_result":
			c.Unsure()
			countAnthropicContent(c, b.Content)
		default: // image、document …
			c.Skip()
		}
	}
}

// countJSONText 把一段 JSON（工具定义、工具参数）按原文计数。
func countJSONText(c *Counter, raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	c.Break()
	c.Add(string(raw))
}

// ---- 输出侧 ----

// countChatOutput 数非流式 chat 响应：choices[].message 的 content、reasoning_content、tool_calls。
func countChatOutput(c *outCounter, body []byte) {
	var r struct {
		Choices []struct {
			Index        int       `json:"index"`
			Message      chatDelta `json:"message"`
			FinishReason string    `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &r) != nil {
		return
	}
	for _, ch := range r.Choices {
		c.jc.choice(ch.Index)
		ch.Message.count(c)
		c.stopReason(ch.FinishReason)
	}
}

type chatDelta struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Refusal          string          `json:"refusal"` // 只用于结构化输出校验：拒答不计入
	ToolCalls        []struct {
		Index    *int `json:"index"` // 流式分片里的工具调用序号
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// count 累加（正文进 o.main，reasoning_content 进 o.reason）；返回是否有任何内容（用于判断「已向买家转发内容」）。
func (d *chatDelta) count(o *outCounter) bool {
	c := o.main
	got := false
	if raw := bytes.TrimSpace(d.Content); len(raw) > 0 && raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		if s != "" {
			c.Add(s)
			o.jc.text(s)
			got = true
		}
	} else if len(raw) > 0 && raw[0] == '[' {
		countChatContent(c, raw)
		o.jc.drop() // 分块内容（多模态输出）不做 JSON 校验
		got = true
	}
	if d.Refusal != "" {
		o.jc.drop()
	}
	if d.ReasoningContent != "" {
		o.reason.Add(d.ReasoningContent)
		got = true
	}
	for i, tc := range d.ToolCalls {
		idx := i
		if tc.Index != nil {
			idx = *tc.Index
		}
		o.tc.part(idx, tc.Function.Name, tc.Function.Arguments)
		if tc.Function.Name != "" {
			c.Break()
			c.Add(tc.Function.Name)
			c.Break()
			got = true
		}
		if tc.Function.Arguments != "" {
			c.Add(tc.Function.Arguments)
			got = true
		}
	}
	return got
}

// countChatChunk 数一个流式 chat 分片；返回是否带内容。
func countChatChunk(c *outCounter, data []byte) bool {
	var r struct {
		Choices []struct {
			Index        int       `json:"index"`
			Delta        chatDelta `json:"delta"`
			FinishReason string    `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &r) != nil {
		return false
	}
	got := false
	for _, ch := range r.Choices {
		c.jc.choice(ch.Index)
		content := ch.Delta.count(c)
		got = got || content
		// LiteLLM 的 usage 尾帧可带空 delta，不能重新打开已停止的候选。
		if ch.FinishReason != "" || content || ch.Delta.Role != "" || ch.Delta.Refusal != "" || len(ch.Delta.ToolCalls) != 0 {
			if c.choices == nil {
				c.choices = make(map[int]bool)
			}
			c.choices[ch.Index] = ch.FinishReason != ""
		}
		c.stopReason(ch.FinishReason)
	}
	return got
}

// countMessagesOutput 数非流式 messages 响应的 content 块。
func countMessagesOutput(o *outCounter, body []byte) {
	var r struct {
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
	}
	if json.Unmarshal(body, &r) != nil {
		return
	}
	countAnthropicOutput(o, r.Content)
	o.stopReason(r.StopReason)
}

// countAnthropicOutput 数输出内容块：thinking 进推理计数，其余同输入（输出里的 tool_use 是模型生成的 JSON，照常数，不标 unsure）。
func countAnthropicOutput(o *outCounter, raw json.RawMessage) {
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	}
	if json.Unmarshal(bytes.TrimSpace(raw), &blocks) != nil {
		countAnthropicContent(o.main, raw)
		return
	}
	c := o.main
	for _, b := range blocks {
		c.Break()
		switch b.Type {
		case "text":
			c.Add(b.Text)
		case "thinking":
			o.reason.Break()
			o.reason.Add(b.Thinking)
		case "redacted_thinking":
			c.Skip()
		case "tool_use":
			o.tc.whole(b.Name, b.Input)
			c.Add(b.Name)
			c.Break()
			countJSONText(c, b.Input)
		default:
			c.Skip()
		}
	}
}

// countMessagesEvent 数一个流式 messages 事件（content_block_start / content_block_delta）；返回是否带内容。
func countMessagesEvent(o *outCounter, data []byte) bool {
	c := o.main
	var ev struct {
		Type         string `json:"type"`
		Index        int    `json:"index"`
		ContentBlock *struct {
			Type string `json:"type"`
			Text string `json:"text"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	switch ev.Type {
	case "message_stop":
		o.stopped = true
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			o.stopped = true
			o.stopReason(ev.Delta.StopReason)
		}
	case "content_block_start":
		if b := ev.ContentBlock; b != nil {
			if b.Type == "tool_use" {
				o.tc.part(ev.Index, b.Name, "")
			}
			c.Break()
			o.reason.Break()
			if b.Text != "" || b.Name != "" {
				c.Add(b.Text)
				c.Add(b.Name)
				c.Break()
				return true
			}
		}
	case "content_block_delta":
		if d := ev.Delta; d != nil {
			if d.Thinking != "" {
				o.reason.Add(d.Thinking)
			}
			o.tc.part(ev.Index, "", d.PartialJSON)
			if s := d.Text + d.PartialJSON; s != "" {
				c.Add(s)
			}
			return d.Text+d.Thinking+d.PartialJSON != ""
		}
	}
	return false
}
