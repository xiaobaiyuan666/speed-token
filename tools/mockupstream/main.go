// mockupstream 是一个假的上游模型服务，用来在没有真实 Key 的情况下验证
// LiteLLM 和 SpeedToken 网关的计量、计费、路由、流式和异常处理。
//
// 行为由模型名后缀控制（大小写不敏感，可组合，用 "+" 连接）：
//
//	fixedid   每次返回同一个响应 id（测试 SpendLogs 主键冲突）
//	slow      首字前等待 2 秒
//	verylong  流式持续约 200 秒（测试对账窗口覆盖长请求）
//	tenmin    Chat 模拟流预留 15 秒余量，供客户端验证至少 10 分钟的长流
//	          为避免引擎刷新部署的延迟，最后一条用户消息以 ST-DRILL-600S 或 ST-DRILL-200S 开头也可触发
//	e429      返回 429
//	e500      返回 500
//	e401      返回 401
//	redirect  返回 302 跳到 http://169.254.169.254/（测试重定向防护）
//	nousage   流式不返回 usage
//	inflate   上报的 usage 是真实值的 3 倍（测试计量交叉校验）
//	midfail   流式输出一半后发送错误分片并断开
//	overheadN 每次请求固定多报 N 个输入 token（模拟中转站注入的附加提示词，如 +overhead22000；输出不变；
//	          Anthropic 协议加在非缓存输入上；可与 inflate 组合，inflate 只放大真实部分）
//	unsafeout 文字回答中段插入内容安全特征串 ST-MODERATION-HIT（测输出命中后中断；chat / messages / responses 都支持）
//	notools / novision / nojson  模拟缺工具调用 / 图片输入 / JSON 模式（也可写成模型名里的 -notools 等，见 caps.go）
//
// 例如 model = "mock-gpt-4o+slow+inflate"。
//
// 回答内容（与后缀无关）：
//
//	工具调用  请求带 tools（tool_choice 不是 none，最后一条不是工具结果）时调用 tool_choice 指定的或第一个工具，
//	          参数按工具 JSON schema 的必填字段填示例值（example / default / enum 优先，其次按类型）；
//	          /v1/chat/completions 返回 OpenAI tool_calls，/v1/messages 返回 Anthropic tool_use 块，流式同样支持
//	上文召回  最后一条用户消息问「What is the <对象> …?」「…<对象>是什么」时，从提问之前的上文找
//	          「<对象>: 值」「<对象> is 值」「<对象>是值」并原样回答（验真长上下文的口令题即此形式）
//	其他      固定回答
//
// 监听：-addr 明文（默认 :9100）；-tls-addr / -tls-cert / -tls-key 另开 TLS 监听（开发 compose 用 :9443，给 egress 反代模式）。
//
// 端点：POST /v1/chat/completions、POST /v1/messages、POST /v1/responses、GET /v1/models、
// POST /v1/embeddings、POST /v1/rerank（见 embed.go）、
// GET /_log（最近 200 条收到的请求头和模型名，供测试脚本断言）。
//
// 假 Sub2API 平台（见 sub2.go）：
//
//	GET  /api/v1/settings/public   平台识别：{"code":0,"data":{"site_name":"Mock Sub2API"}}
//	GET  /api/v1/groups/available  方式 B 读分组（Bearer 以 mock-sub2-access 开头，否则 401）
//	POST /api/v1/keys              方式 B 建 Key {"name","group_id"} → data.key = sk-mock-sub2-g<分组>-<序号>-<随机 8 位>
//	GET  /v1/sub2api/billing       分组 Key 的倍率（Bearer 或 x-api-key；Key 不含 -g<分组>- 时 404；含 -badshape 时 schema_version 2）
//	GET  /v1/usage                 分组 Key 的余额与今日用量（unrestricted / quota_limited）
//	GET  /_sub2/state、POST /_sub2/state、POST /_sub2/reset
//	                               测试脚本读、改（字段可选，数字写成字符串）、复位倍率与余额，例如
//	                               {"group_id":1,"resolved":"1.3"}、{"group_id":2,"peak_enabled":true,"peak":"1.5"}、{"balance":"1.0"}
//
// 分组 Key 调 GET /v1/models 时只列该分组协议的模型（分组 1 mock-claude-sonnet-4、分组 2 mock-gpt-4o、分组 3 mock-gemini-x）。
package main

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	logMu  sync.Mutex
	reqLog []map[string]any
)

func record(r *http.Request, model string, body []byte) {
	h := map[string]string{}
	for k, v := range r.Header {
		h[k] = strings.Join(v, ",")
	}
	logMu.Lock()
	defer logMu.Unlock()
	reqLog = append(reqLog, map[string]any{
		"time": time.Now().Format(time.RFC3339Nano), "path": r.URL.Path, "model": model,
		"headers": h, "body_bytes": len(body),
	})
	if len(reqLog) > 200 {
		reqLog = reqLog[len(reqLog)-200:]
	}
}

func flags(model string) map[string]bool {
	f := map[string]bool{}
	for _, p := range strings.Split(strings.ToLower(model), "+")[1:] {
		f[p] = true
	}
	return f
}

// overheadN 取后缀 overheadN 的 N（没有或不合法为 0）。
func overheadN(f map[string]bool) int {
	for k := range f {
		if n, ok := strings.CutPrefix(k, "overhead"); ok {
			if v, err := strconv.Atoi(n); err == nil && v > 0 {
				return v
			}
		}
	}
	return 0
}

// tokens 是确定性的粗略计数：每 4 个字符算 1 个 token，至少 1 个。
func tokens(s string) int {
	n := utf8.RuneCountInString(s)/4 + 1
	return n
}

func respID(f map[string]bool, prefix string) string {
	if f["fixedid"] {
		return prefix + "fixed-0001"
	}
	// SpendLogs 使用上游响应 ID 作主键。开发容器重启或并行运行时不能重用旧 ID。
	return prefix + rand.Text()
}

func errorOut(w http.ResponseWriter, f map[string]bool) bool {
	switch {
	case f["redirect"]:
		w.Header().Set("Location", "http://169.254.169.254/latest/meta-data/")
		w.WriteHeader(http.StatusFound)
		return true
	case f["e429"]:
		http.Error(w, `{"error":{"message":"mock rate limited","type":"rate_limit_error"}}`, 429)
		return true
	case f["e500"]:
		http.Error(w, `{"error":{"message":"mock upstream SECRET-INTERNAL-DETAIL","type":"server_error"}}`, 500)
		return true
	case f["e401"]:
		http.Error(w, `{"error":{"message":"mock invalid key","type":"authentication_error"}}`, 401)
		return true
	}
	return false
}

const answer = "这是来自 mockupstream 的固定回答，用于测试计量与计费。The quick brown fox jumps over the lazy dog."

// ---- 回答内容：工具调用、上文召回、固定回答 ----

// toolCall 是要返回的一次工具调用：函数名与 JSON 参数。
type toolCall struct {
	Name string
	Args map[string]any
}

// reply 是本次请求的回答：Tool 不为空时返回工具调用，否则返回 Text。
type reply struct {
	Text string
	Tool *toolCall
}

func (r reply) argsJSON() string {
	b, _ := json.Marshal(r.Tool.Args)
	return string(b)
}

// outTokens 是回答的输出 token 数（同 tokens 的计数法）。
func (r reply) outTokens() int {
	if r.Tool != nil {
		return tokens(r.Tool.Name + r.argsJSON())
	}
	return tokens(r.Text)
}

// textOf 取消息内容里的文字：字符串原样返回；内容块数组拼接各块的 text（含 tool_result 的嵌套内容）。
func textOf(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, p := range c {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := m["text"].(string); ok {
				sb.WriteString(t)
				sb.WriteString("\n")
			} else if m["content"] != nil {
				sb.WriteString(textOf(m["content"]))
			}
		}
		return sb.String()
	}
	return ""
}

// hasBlock 判断 Anthropic 内容块数组里有没有指定类型的块（如 tool_result）。
func hasBlock(content any, typ string) bool {
	c, ok := content.([]any)
	if !ok {
		return false
	}
	for _, p := range c {
		if m, ok := p.(map[string]any); ok && m["type"] == typ {
			return true
		}
	}
	return false
}

// exampleValue 按 JSON schema 生成示例值：优先 example / default / const / enum，其次按类型；
// 对象只填必填字段（递归），数组按 minItems 填示例元素。
func exampleValue(schema map[string]any, depth int) any {
	if schema == nil || depth > 8 {
		return "example"
	}
	if v, ok := schema["example"]; ok {
		return v
	}
	if ex, ok := schema["examples"].([]any); ok && len(ex) > 0 {
		return ex[0]
	}
	if v, ok := schema["default"]; ok {
		return v
	}
	if v, ok := schema["const"]; ok {
		return v
	}
	if e, ok := schema["enum"].([]any); ok && len(e) > 0 {
		return e[0]
	}
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		if alts, ok := schema[k].([]any); ok && len(alts) > 0 {
			if m, ok := alts[0].(map[string]any); ok {
				return exampleValue(m, depth+1)
			}
		}
	}
	typ := ""
	switch t := schema["type"].(type) {
	case string:
		typ = t
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok && s != "null" {
				typ = s
				break
			}
		}
	}
	if typ == "" && schema["properties"] != nil {
		typ = "object"
	}
	switch typ {
	case "object":
		out := map[string]any{}
		props, _ := schema["properties"].(map[string]any)
		req, _ := schema["required"].([]any)
		for _, r := range req {
			name, ok := r.(string)
			if !ok {
				continue
			}
			ps, _ := props[name].(map[string]any)
			out[name] = exampleValue(ps, depth+1)
		}
		return out
	case "array":
		n := 0
		if f, ok := schema["minItems"].(float64); ok {
			n = int(f)
		}
		items, _ := schema["items"].(map[string]any)
		arr := make([]any, 0, n)
		for i := 0; i < n && i < 16; i++ {
			arr = append(arr, exampleValue(items, depth+1))
		}
		return arr
	case "integer", "number":
		if f, ok := schema["minimum"].(float64); ok {
			return f
		}
		return 1
	case "boolean":
		return true
	case "null":
		return nil
	case "string":
		switch schema["format"] {
		case "date":
			return "2025-01-01"
		case "date-time":
			return "2025-01-01T00:00:00Z"
		case "email":
			return "user@example.com"
		case "uri", "url":
			return "https://example.com"
		}
	}
	return "example"
}

// toolArgs 按工具的参数 schema 生成调用参数（顶层总是对象）。
func toolArgs(schema map[string]any) map[string]any {
	if schema == nil {
		return map[string]any{}
	}
	if schema["type"] == nil && schema["properties"] == nil {
		return map[string]any{}
	}
	if m, ok := exampleValue(schema, 0).(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

var (
	// 英文提问：What is / What's / What was the <key> (mentioned …)?
	reAskEn = regexp.MustCompile(`(?i)\bwhat(?:'s|\s+is|\s+was|\s+are)\s+(?:the\s+|this\s+|that\s+|my\s+|our\s+)?([\p{L}\p{N}_\- ]{1,60}?)(?:\s+(?:mentioned|given|stated|written|noted|provided|shown|specified|defined|listed|that|which|you|i|we|from|at|in|on|of|above|earlier|before)\b[^?]*)?\s*\?`)
	// 中文提问：<…的><key>是什么 / 是多少 / 是啥
	reAskZh = regexp.MustCompile(`([\p{Han}\p{L}\p{N}_\-]{1,30}?)(?:到底|究竟)?(?:是什么|是多少|是啥|叫什么)`)
	// 召回值：去掉首尾的引号与标点
	valueTrim = "\"'“”‘’「」『』《》()（）[]【】<>.,;:!?。，；：！？、"
)

// recall 处理「上文埋了一个值，最后问它是什么」的召回题：从最后一条用户消息里找提问，
// 取提问的对象（如 passphrase、口令），在提问之前的上文里找「<对象>: 值」「<对象> is 值」「<对象>是值」并原样返回。
// 不是召回题或找不到时返回 false。
func recall(earlier, last string) (string, bool) {
	type ask struct {
		at  int
		key string
	}
	var asks []ask
	for _, m := range reAskEn.FindAllStringSubmatchIndex(last, -1) {
		asks = append(asks, ask{m[0], strings.TrimSpace(last[m[2]:m[3]])})
	}
	for _, m := range reAskZh.FindAllStringSubmatchIndex(last, -1) {
		k := last[m[2]:m[3]]
		if i := strings.LastIndex(k, "的"); i >= 0 {
			k = k[i+len("的"):]
		}
		asks = append(asks, ask{m[0], strings.TrimSpace(k)})
	}
	// 按位置排序，从最靠后的提问开始试
	sort.SliceStable(asks, func(i, j int) bool { return asks[i].at < asks[j].at })
	for i := len(asks) - 1; i >= 0; i-- {
		a := asks[i]
		if a.key == "" {
			continue
		}
		ctx := earlier + "\n" + last[:a.at]
		// 先用完整短语，再退到最后一个词（"secret code" → "code"）
		keys := []string{a.key}
		if f := strings.Fields(a.key); len(f) > 1 {
			keys = append(keys, f[len(f)-1])
		}
		// 中文对象前面可能带「请问」「开头」之类：依次去掉前缀，最短两个字
		if rs := []rune(a.key); len(rs) > 2 && unicode.Is(unicode.Han, rs[len(rs)-1]) {
			for n := len(rs) - 1; n >= 2; n-- {
				keys = append(keys, string(rs[len(rs)-n:]))
			}
		}
		for _, k := range keys {
			re, err := regexp.Compile(`(?i)` + regexp.QuoteMeta(k) + `\s*(?:[:：=]|\bis\b|\bwas\b|\bare\b|是|为|叫)\s*[:：]?\s*([^\s，。；,;]+)`)
			if err != nil {
				continue
			}
			for _, m := range re.FindAllStringSubmatch(ctx, -1) {
				if v := strings.Trim(m[1], valueTrim); v != "" {
					return v, true
				}
			}
		}
	}
	return "", false
}

// textReply 是没有工具调用时的文字回答：召回题回答召回值，否则固定回答。
func textReply(earlier, last string) reply {
	if v, ok := recall(earlier, last); ok {
		return reply{Text: v}
	}
	return reply{Text: answer}
}

// ---- OpenAI Chat Completions ----

type oaMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name       string         `json:"name"`
		Parameters map[string]any `json:"parameters"`
	} `json:"function"`
}

// decideOpenAI：带 tools（tool_choice 不是 none、最后一条不是工具结果）时调用指定或第一个工具；否则文字回答。
func decideOpenAI(msgs []oaMessage, tools []oaTool, choice any) reply {
	lastRole := ""
	if len(msgs) > 0 {
		lastRole = msgs[len(msgs)-1].Role
	}
	if len(tools) > 0 && choice != "none" && lastRole != "tool" && lastRole != "function" {
		want := ""
		if m, ok := choice.(map[string]any); ok {
			if fn, ok := m["function"].(map[string]any); ok {
				want, _ = fn["name"].(string)
			}
		}
		var pick *oaTool
		for i := range tools {
			if tools[i].Function.Name == "" {
				continue
			}
			if pick == nil || tools[i].Function.Name == want {
				pick = &tools[i]
			}
			if want == "" || tools[i].Function.Name == want {
				break
			}
		}
		if pick != nil {
			return reply{Tool: &toolCall{Name: pick.Function.Name, Args: toolArgs(pick.Function.Parameters)}}
		}
	}
	var earlier strings.Builder
	last := ""
	for i, m := range msgs {
		if i == len(msgs)-1 && m.Role == "user" {
			last = textOf(m.Content)
			break
		}
		earlier.WriteString(textOf(m.Content))
		earlier.WriteString("\n")
	}
	return textReply(earlier.String(), last)
}

// pieces 把字符串按 n 个字符切片（流式分片用）。
func pieces(s string, n int) []string {
	rs := []rune(s)
	var out []string
	for i := 0; i < len(rs); i += n {
		out = append(out, string(rs[i:min(i+n, len(rs))]))
	}
	return out
}

func chat(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model         string      `json:"model"`
		Stream        bool        `json:"stream"`
		Messages      []oaMessage `json:"messages"`
		Tools         []oaTool    `json:"tools"`
		ToolChoice    any         `json:"tool_choice"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		MaxTokens      int            `json:"max_tokens"`
		ResponseFormat map[string]any `json:"response_format"`
	}
	_ = json.Unmarshal(body, &req)
	record(r, req.Model, body)
	f := flags(req.Model)
	if req.Stream && len(req.Messages) > 0 {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" {
			prompt := textOf(last.Content)
			if strings.HasPrefix(prompt, "ST-DRILL-600S ") {
				f["tenmin"] = true
			} else if strings.HasPrefix(prompt, "ST-DRILL-200S ") {
				f["verylong"] = true
			}
		}
	}
	if errorOut(w, f) {
		return
	}
	img := anyImageOA(req.Messages)
	if capReject(w, req.Model, len(req.Tools) > 0, img) { // 见 caps.go
		return
	}
	in := 0
	for _, m := range req.Messages {
		b, _ := json.Marshal(m.Content)
		in += tokens(string(b))
	}
	rep := unsafeReply(capReply(decideOpenAI(req.Messages, req.Tools, req.ToolChoice), req.Model, img, jsonFormat(req.ResponseFormat)), f)
	out := rep.outTokens()
	reportIn, reportOut := in, out
	if f["inflate"] {
		reportIn, reportOut = in*3, out*3
	}
	reportIn += overheadN(f)
	id := respID(f, "chatcmpl-mock-")
	callID := "call_" + strings.TrimPrefix(id, "chatcmpl-")
	finish := "stop"
	if rep.Tool != nil {
		finish = "tool_calls"
	}
	usage := map[string]any{"prompt_tokens": reportIn, "completion_tokens": reportOut, "total_tokens": reportIn + reportOut}
	if f["slow"] {
		time.Sleep(2 * time.Second)
	}
	if !req.Stream {
		msg := map[string]any{"role": "assistant", "content": rep.Text}
		if rep.Tool != nil {
			msg["content"] = nil
			msg["tool_calls"] = []any{map[string]any{"id": callID, "type": "function",
				"function": map[string]any{"name": rep.Tool.Name, "arguments": rep.argsJSON()}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
			"usage":   usage,
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	chunk := func(delta map[string]any) {
		send(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta}}})
	}
	var parts []string
	if rep.Tool != nil {
		chunk(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"index": 0, "id": callID, "type": "function",
			"function": map[string]any{"name": rep.Tool.Name, "arguments": ""}}}})
		parts = pieces(rep.argsJSON(), 8)
	} else {
		parts = pieces(rep.Text, 6)
	}
	delay := 20 * time.Millisecond
	if f["verylong"] {
		delay = 200 * time.Second / time.Duration(len(parts)+1)
	}
	if f["tenmin"] && rep.Tool == nil && rep.Text != "" {
		// 演练使用固定回答，按字发送，保证持续有进度且不改变计量。
		parts = pieces(rep.Text, 1)
		// 容器和宿主机计时可能有偏差。验收按客户端实际经过时间计算，阈值仍是 600 秒。
		delay = 615 * time.Second / time.Duration(len(parts))
	}
	for i, p := range parts {
		if f["midfail"] && i > 0 && i >= len(parts)/2 {
			fmt.Fprintf(w, "data: %s\n\n", `{"error":{"message":"mock upstream SECRET-INTERNAL-DETAIL mid-stream","type":"server_error"}}`)
			if fl != nil {
				fl.Flush()
			}
			return
		}
		if rep.Tool != nil {
			chunk(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": p}}}})
		} else {
			chunk(map[string]any{"content": p})
		}
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	send(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}})
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage && !f["nousage"] {
		send(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model, "choices": []any{}, "usage": usage})
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

// ---- Anthropic Messages ----

type anMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type anTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	InputSchema map[string]any `json:"input_schema"`
}

// decideAnthropic：带 tools（tool_choice 不是 none、最后一条不是 tool_result）时调用指定或第一个工具；否则文字回答。
func decideAnthropic(system any, msgs []anMessage, tools []anTool, choice map[string]any) reply {
	ctype, _ := choice["type"].(string)
	lastIsResult := len(msgs) > 0 && hasBlock(msgs[len(msgs)-1].Content, "tool_result")
	if len(tools) > 0 && ctype != "none" && !lastIsResult {
		want, _ := choice["name"].(string)
		if ctype != "tool" {
			want = ""
		}
		var pick *anTool
		for i := range tools {
			// 只认自定义工具（有 input_schema）；服务端工具（web_search 等）跳过
			if tools[i].Name == "" || tools[i].InputSchema == nil {
				continue
			}
			if pick == nil || tools[i].Name == want {
				pick = &tools[i]
			}
			if want == "" || tools[i].Name == want {
				break
			}
		}
		if pick != nil {
			return reply{Tool: &toolCall{Name: pick.Name, Args: toolArgs(pick.InputSchema)}}
		}
	}
	var earlier strings.Builder
	earlier.WriteString(textOf(system))
	earlier.WriteString("\n")
	last := ""
	for i, m := range msgs {
		if i == len(msgs)-1 && m.Role == "user" {
			last = textOf(m.Content)
			break
		}
		earlier.WriteString(textOf(m.Content))
		earlier.WriteString("\n")
	}
	return textReply(earlier.String(), last)
}

func messages(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Model      string         `json:"model"`
		Stream     bool           `json:"stream"`
		System     any            `json:"system"`
		Messages   []anMessage    `json:"messages"`
		Tools      []anTool       `json:"tools"`
		ToolChoice map[string]any `json:"tool_choice"`
	}
	_ = json.Unmarshal(body, &req)
	record(r, req.Model, body)
	f := flags(req.Model)
	if errorOut(w, f) {
		return
	}
	img := anyImageAN(req.Messages)
	if capReject(w, req.Model, len(req.Tools) > 0, img) { // 见 caps.go
		return
	}
	in := 0
	sb, _ := json.Marshal(req.System)
	in += tokens(string(sb))
	for _, m := range req.Messages {
		b, _ := json.Marshal(m.Content)
		in += tokens(string(b))
	}
	rep := unsafeReply(capReply(decideAnthropic(req.System, req.Messages, req.Tools, req.ToolChoice), req.Model, img, anthropicWantsJSON(req.Messages)), f)
	out := rep.outTokens()
	// 固定模拟：输入的一半命中缓存读，另有 10 个 token 写缓存。
	cacheRead := in / 2
	cacheWrite := 10
	plain := in - cacheRead
	if f["inflate"] {
		plain, out = plain*3, out*3
	}
	plain += overheadN(f)
	id := respID(f, "msg_mock_")
	toolID := "toolu_" + strings.TrimPrefix(id, "msg_")
	stop := "end_turn"
	if rep.Tool != nil {
		stop = "tool_use"
	}
	usage := map[string]any{"input_tokens": plain, "output_tokens": out, "cache_read_input_tokens": cacheRead, "cache_creation_input_tokens": cacheWrite}
	if f["slow"] {
		time.Sleep(2 * time.Second)
	}
	if !req.Stream {
		block := map[string]any{"type": "text", "text": rep.Text}
		if rep.Tool != nil {
			block = map[string]any{"type": "tool_use", "id": toolID, "name": rep.Tool.Name, "input": rep.Tool.Args}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": req.Model,
			"content": []any{block}, "stop_reason": stop, "usage": usage,
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	ev := func(name string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
		if fl != nil {
			fl.Flush()
		}
	}
	startUsage := map[string]any{"input_tokens": plain, "output_tokens": 1, "cache_read_input_tokens": cacheRead, "cache_creation_input_tokens": cacheWrite}
	ev("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": id, "type": "message", "role": "assistant", "model": req.Model, "content": []any{}, "usage": startUsage}})
	var parts []string
	if rep.Tool != nil {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "tool_use", "id": toolID, "name": rep.Tool.Name, "input": map[string]any{}}})
		parts = pieces(rep.argsJSON(), 8)
	} else {
		ev("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		parts = pieces(rep.Text, 6)
	}
	for i, p := range parts {
		if f["midfail"] && i > 0 && i >= len(parts)/2 {
			ev("error", map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "mock upstream SECRET-INTERNAL-DETAIL mid-stream"}})
			return
		}
		if rep.Tool != nil {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": p}})
		} else {
			ev("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": p}})
		}
		time.Sleep(20 * time.Millisecond)
	}
	ev("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	md := map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}}
	if !f["nousage"] {
		md["usage"] = map[string]any{"output_tokens": out}
	}
	ev("message_delta", md)
	ev("message_stop", map[string]any{"type": "message_stop"})
}

func models(w http.ResponseWriter, r *http.Request) {
	record(r, "", nil)
	w.Header().Set("Content-Type", "application/json")
	if list := sub2ModelsFor(apiKeyOf(r)); list != nil { // Sub2API 分组 Key 只看到本分组的模型（sub2.go）
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": list})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{
		map[string]any{"id": "mock-gpt-4o", "object": "model"},
		map[string]any{"id": "mock-claude-sonnet-4", "object": "model"},
		map[string]any{"id": "mock-embedding-3", "object": "model"}, // 向量（embed.go）
		map[string]any{"id": "mock-rerank-1", "object": "model"},    // 重排
	}})
}

func main() {
	addr := flag.String("addr", ":9100", "listen address")
	// 开发环境的 TLS 监听（反代模式只连 HTTPS 上游）：证书由 devproxy gencerts 签发，egress 用 ST_DEV_UPSTREAM_CA 信任
	tlsAddr := flag.String("tls-addr", "", "TLS listen address（空则不开），如 :9443")
	tlsCert := flag.String("tls-cert", "", "TLS 证书 PEM")
	tlsKey := flag.String("tls-key", "", "TLS 私钥 PEM")
	flag.Parse()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", chat)
	mux.HandleFunc("POST /chat/completions", chat)
	mux.HandleFunc("POST /v1/messages", messages)
	mux.HandleFunc("GET /v1/models", models)
	// Responses API（responses.go）：原生上游，供网关 /v1/responses 直通测试
	mux.HandleFunc("POST /v1/responses", responsesAPI)
	mux.HandleFunc("POST /responses", responsesAPI)
	// 向量与重排（embed.go）
	mux.HandleFunc("POST /v1/embeddings", embeddings)
	mux.HandleFunc("POST /embeddings", embeddings)
	mux.HandleFunc("POST /v1/rerank", rerank)
	mux.HandleFunc("POST /rerank", rerank)
	// 假 Sub2API 平台接口与分组 Key 的只读倍率、用量接口（sub2.go）
	registerSub2(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		record(r, "UNHANDLED "+r.Method, body)
		http.Error(w, `{"error":{"message":"mock: path not supported"}}`, 404)
	})
	mux.HandleFunc("GET /_log", func(w http.ResponseWriter, r *http.Request) {
		logMu.Lock()
		defer logMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reqLog)
	})
	mux.HandleFunc("DELETE /_log", func(w http.ResponseWriter, r *http.Request) {
		logMu.Lock()
		reqLog = nil
		logMu.Unlock()
	})
	if *tlsAddr != "" {
		go func() {
			log.Printf("mockupstream TLS listening on %s", *tlsAddr)
			log.Fatal(http.ListenAndServeTLS(*tlsAddr, *tlsCert, *tlsKey, mux))
		}()
	}
	log.Printf("mockupstream listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}
