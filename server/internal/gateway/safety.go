package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/contentsafety"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
)

// 内容安全（2.1 两层审核；接口约定 internal/contentsafety/CONTRACT.md 第 8、12 节）。
//
// 两层：
//
//	第一层 平台敏感词库（g.kw，免费）：总开关开着就一律查。输入整段匹配；流式输出每一路（选项）一个 keyword.Stream，
//	       每个文本增量在写给买家之前同步喂入，命中就不写这个增量、直接中断（买家看不到完整的命中词）。
//	第二层 阿里云 AI 安全护栏（g.mod，按次收费）：按 content_safety_guard_mode（off 默认 / sample / always）决定这一次请求
//	       送不送（输入检查前算一次，整个请求含重试共用）。输入按 2000 字切片、已通过分片的 HMAC 在 Redis 缓存 24 小时、
//	       未缓存部分上限 input_max_chars（优先查最新的）；流式输出异步分段（首段、每段、重叠按设置），结束事件前同步查最后一段；
//	       非流式整段查。全平台每秒送检上限 qps_limit（Redis 秒级计数），拿不到名额按服务不可用处理。
//	       出错或超时按 content_safety_fail_mode：输入默认拦截（503 content_check_unavailable），输出默认放行并计指标。
//
// 先查词库，词库命中就不再调护栏（省钱）。命中：输入 400 content_blocked（不转发、不计费，计量 safety_blocked=1）；
// 非流式输出 400（扣下响应，计量 safety_blocked=2，按实际用量计费）；流式输出发错误分片后结束、断开上游。
// 每个买家请求最多写一条命中记录（content_hits，正文 = 送检输入 + 截至命中的输出，content_hit 用途加密），后台协程写库。
//
// 不查：Key「试调」（平台固定文本，withoutSafety）；向量与重排（content_safety_embed_check 默认关）；图片与文件
// （content_safety_image_policy：allow_unchecked 默认放行不查，reject 一律 content_blocked，不写命中记录）。
//
// 正文只在本进程内存里传给词库与护栏；Redis 里只有分片 HMAC、每秒计数与护栏按日次数；日志只记请求 ID 与错误；
// 指标标签只有有限枚举（layer = keyword / guard）；命中词与命中位置不落库、不进日志。

// safetyExemptKey 是上下文标记：这次调用不做内容安全检查（Key 试调，平台固定文本）。
type safetyExemptKey struct{}

func withoutSafety(ctx context.Context) context.Context {
	return context.WithValue(ctx, safetyExemptKey{}, true)
}

const (
	csChunkTTL      = 24 * time.Hour // 已通过分片的缓存期
	csInputWorkers  = 4              // 输入分片、非流式输出分片并发送检数
	csMaxRounds     = 5              // 送检时限最多按几轮放宽（时限 = 单次时限 × 分片轮数，封顶这么多轮）
	csOutQueue      = 64             // 流式分段排队上限（超出按服务不可用处理，不阻塞转发）
	csWriteSlots    = 32             // 命中记录后台写库并发上限（同 rejectionLog）
	csWriteTimeout  = 5 * time.Second
	csTokenMaxWait  = 3 * time.Second // 全局限流最多等多久拿名额
	csLayerKeyword  = "keyword"
	csLayerGuard    = "guard"
	csResultPass    = "pass"
	csResultHit     = "hit"
	csResultError   = "error"
	csFallbackBlock = "blocked"
	csFallbackPass  = "passed"
)

// csReq 是一次买家请求的内容安全状态（exchange.cs；nil = 这次不查）。
type csReq struct {
	cfg      settings.ContentSafety
	out      bool   // 查输出（总开关开、输出开关开、不是向量与重排）
	guard    bool   // 送护栏（第 12.2 节，整个请求共用）
	acct     string // 传给护栏的 accountId（用户 ID 的 HMAC）
	input    string // 送检的输入文本（只在内存里；命中时加密留存）
	recorded bool   // 已写过命中记录（一个买家请求一条，不按重试次数）
}

// csOutcome 是一次检查要求中断：命中（hit）或护栏出错且失败策略要求拦截。
type csOutcome struct {
	err      *apiErr
	hit      bool
	provider string
	verdict  moderation.Verdict
	stage    int16
}

// ---- 文本收集（与 counter.go 的遍历同形；另补 refusal、reasoning、prediction、服务端工具块，见 critic.md 第 12 条）----

// csText 收集要查的文本片段（按出现顺序，旧 → 新）。media 表示请求里有图片、音频或文件（第一版只查文本）。
type csText struct {
	segs  []string
	media bool
}

func (t *csText) add(s string) {
	if s != "" {
		t.segs = append(t.segs, s)
	}
}

// addJSON 收一段 JSON 原文（工具定义、工具参数、结构化结果）；null、空对象、空数组不收。
func (t *csText) addJSON(raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	switch string(raw) {
	case "", "null", "{}", "[]", `""`:
		return
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			t.add(s)
			return
		}
	}
	t.add(string(raw))
}

func (t *csText) joined() string { return strings.Join(t.segs, "\n") }

// csChatContent 收 chat 的 content（字符串或内容片段数组）。
func (t *csText) chatContent(raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == 'n' {
		return
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		t.add(s)
		return
	}
	var parts []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return
	}
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text", "":
			t.add(p.Text)
		case "refusal":
			t.add(p.Refusal)
		default: // image_url、input_audio、file、input_image、input_file …
			t.media = true
		}
	}
}

// chatInput 收 /v1/chat/completions 的输入：messages（内容、名字、工具调用、可见思考、refusal）、prediction、工具定义、response_format。
func (t *csText) chatInput(body map[string]json.RawMessage) {
	var msgs []struct {
		Content          json.RawMessage `json:"content"`
		Name             string          `json:"name"`
		ReasoningContent string          `json:"reasoning_content"`
		Reasoning        string          `json:"reasoning"`
		Refusal          string          `json:"refusal"`
		ToolCalls        []struct {
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	_ = json.Unmarshal(body["messages"], &msgs)
	for _, m := range msgs {
		t.add(m.Name)
		t.add(m.ReasoningContent)
		t.add(m.Reasoning)
		t.chatContent(m.Content)
		t.add(m.Refusal)
		for _, tc := range m.ToolCalls {
			t.add(tc.Function.Name)
			t.add(tc.Function.Arguments)
		}
	}
	if raw := body["prediction"]; !isNull(raw) {
		var p struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &p) == nil {
			t.chatContent(p.Content)
		}
	}
	t.addJSON(body["tools"])
	t.addJSON(body["functions"])
	t.addJSON(body["response_format"])
}

// anthropicContent 收 Messages 的内容块（输入与非流式输出共用）。
func (t *csText) anthropicContent(raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == 'n' {
		return
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		t.add(s)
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
		switch b.Type {
		case "text":
			t.add(b.Text)
		case "thinking":
			t.add(b.Thinking)
		case "redacted_thinking":
		case "tool_use", "server_tool_use", "mcp_tool_use":
			t.add(b.Name)
			t.addJSON(b.Input)
		case "tool_result", "mcp_tool_result":
			t.anthropicContent(b.Content)
		case "image", "document":
			t.media = true
		default: // web_search_tool_result 等服务端工具结果：结构化内容按原文查
			t.add(b.Text)
			t.addJSON(b.Content)
		}
	}
}

// messagesInput 收 /v1/messages 的输入：system、messages 内容块、工具定义。
func (t *csText) messagesInput(body map[string]json.RawMessage) {
	t.anthropicContent(body["system"])
	var msgs []struct {
		Content json.RawMessage `json:"content"`
	}
	_ = json.Unmarshal(body["messages"], &msgs)
	for _, m := range msgs {
		t.anthropicContent(m.Content)
	}
	t.addJSON(body["tools"])
}

// embedInput 收向量（input 字符串或字符串数组；token 数组没有文本）与重排（query、documents）的输入。
func (t *csText) embedInput(ct int16, body map[string]json.RawMessage) {
	if ct == enum.CallRerank {
		var q string
		_ = json.Unmarshal(body["query"], &q)
		t.add(q)
		var docs []json.RawMessage
		_ = json.Unmarshal(body["documents"], &docs)
		for _, d := range docs {
			var obj struct {
				Text *string `json:"text"`
			}
			if json.Unmarshal(d, &obj) == nil && obj.Text != nil {
				t.add(*obj.Text)
				continue
			}
			t.addJSON(d)
		}
		return
	}
	raw := bytes.TrimSpace(body["input"])
	var s string
	if json.Unmarshal(raw, &s) == nil {
		t.add(s)
		return
	}
	var arr []json.RawMessage
	_ = json.Unmarshal(raw, &arr)
	for _, e := range arr {
		if json.Unmarshal(e, &s) == nil {
			t.add(s)
		}
	}
}

// rspContent 收 Responses 的 content / output（字符串或内容片段数组）：文字片段按文字收；图片与文件（含 file_id、file_url 引用）记 media；
// 认不出的片段按 JSON 原文收（直通时原样发给上游，不能漏查）。
func (t *csText) rspContent(raw json.RawMessage) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == 'n' {
		return
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		t.add(s)
		return
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		t.addJSON(raw)
		return
	}
	for _, pr := range parts {
		var p struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Refusal string `json:"refusal"`
		}
		if json.Unmarshal(pr, &p) != nil {
			t.addJSON(pr)
			continue
		}
		switch p.Type {
		case "input_text", "output_text", "text":
			t.add(p.Text)
		case "refusal":
			t.add(p.Refusal)
		case "input_image", "input_file", "input_audio", "image_url", "file":
			t.media = true
		default:
			t.addJSON(pr)
		}
	}
}

// responsesInput 收 /v1/responses 的输入：按请求原文收（不是转换后的 chat 请求）——直通原生挂牌时原文照发给上游，
// 转换丢掉的部分（自定义工具、MCP 与计算机操作的结果、不认识的条目与片段、prompt 模板变量）也要查。
// item_reference 只有条目 ID，引用的内容存在上游（看不到）。
func (t *csText) responsesInput(body map[string]json.RawMessage) {
	t.addJSON(body["instructions"])
	raw := bytes.TrimSpace(body["input"])
	if len(raw) > 0 && raw[0] == '"' {
		t.addJSON(raw)
	} else {
		var items []json.RawMessage
		_ = json.Unmarshal(raw, &items)
		for _, ir := range items {
			var it struct {
				Type      string          `json:"type"`
				Role      string          `json:"role"`
				Content   json.RawMessage `json:"content"`
				Name      string          `json:"name"`
				Arguments string          `json:"arguments"`
				Input     string          `json:"input"`
				Output    json.RawMessage `json:"output"`
				Summary   []struct {
					Text string `json:"text"`
				} `json:"summary"`
			}
			if json.Unmarshal(ir, &it) != nil {
				t.addJSON(ir)
				continue
			}
			typ := it.Type
			if typ == "" && it.Role != "" {
				typ = "message"
			}
			switch typ {
			case "message":
				t.rspContent(it.Content)
			case "function_call", "custom_tool_call":
				t.add(it.Name)
				t.add(it.Arguments)
				t.add(it.Input)
			case "function_call_output", "custom_tool_call_output":
				t.rspContent(it.Output)
			case "reasoning":
				for _, sm := range it.Summary {
					t.add(sm.Text)
				}
				t.rspContent(it.Content)
			case "item_reference":
			default: // mcp_*、computer_call_output、local_shell_call_output 等：按 JSON 原文查
				t.addJSON(ir)
			}
		}
	}
	t.addJSON(body["tools"]) // 全部工具（含自定义工具的说明与语法）
	t.addJSON(body["text"])  // text.format 的结构定义
	t.addJSON(body["prompt"])
}

// collectInput 按接口收输入文本。Responses 按请求原文收（有状态请求里存在上游的部分看不到）。
func (x *exchange) collectInput() *csText {
	t := &csText{}
	switch {
	case x.ct == enum.CallMessages:
		t.messagesInput(x.body)
	case x.ct == enum.CallResponses:
		t.responsesInput(x.body)
	case enum.IsEmbedLike(x.ct):
		t.embedInput(x.ct, x.body)
	default:
		t.chatInput(x.body)
	}
	return t
}

// ---- 输出文本（每个选项一段）----

// csDelta 是一段输出文本与它所属的选项（chat 的 choices[].index；messages、responses 只有一路，记 0）。
type csDelta struct {
	idx  int
	text string
}

// csChatMsg 是 chat 的 message / delta 里要查的字段：正文、可见思考（两种字段名）、refusal、工具调用、音频转写。
type csChatMsg struct {
	Content          json.RawMessage `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        string          `json:"reasoning"`
	Refusal          string          `json:"refusal"`
	ToolCalls        []struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
	Audio *struct {
		Transcript string `json:"transcript"`
	} `json:"audio"`
}

func (d *csChatMsg) text() string {
	var sb strings.Builder
	sb.WriteString(d.ReasoningContent)
	sb.WriteString(d.Reasoning)
	sb.WriteString(chatText(d.Content))
	sb.WriteString(d.Refusal)
	for _, tc := range d.ToolCalls {
		sb.WriteString(tc.Function.Name)
		sb.WriteString(tc.Function.Arguments)
	}
	if d.Audio != nil {
		sb.WriteString(d.Audio.Transcript)
	}
	return sb.String()
}

// chatChunkDeltas 取一个流式 chat 分片里每个选项的文本增量。
func chatChunkDeltas(data []byte) []csDelta {
	var r struct {
		Choices []struct {
			Index int       `json:"index"`
			Delta csChatMsg `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	var out []csDelta
	for _, ch := range r.Choices {
		if s := ch.Delta.text(); s != "" {
			out = append(out, csDelta{idx: ch.Index, text: s})
		}
	}
	return out
}

// chatBodyTexts 取非流式 chat 响应每个选项的全部输出。
func chatBodyTexts(body []byte) []csDelta {
	var r struct {
		Choices []struct {
			Index   int       `json:"index"`
			Message csChatMsg `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &r) != nil {
		return nil
	}
	var out []csDelta
	for _, ch := range r.Choices {
		if s := ch.Message.text(); s != "" {
			out = append(out, csDelta{idx: ch.Index, text: s})
		}
	}
	return out
}

// messagesEventDelta 取一个流式 messages 事件的文本：块开头的 text / thinking / 工具名与已带的 input、服务端工具结果，
// 以及 content_block_delta 的 text / thinking / partial_json。
func messagesEventDelta(data []byte) string {
	var ev struct {
		Type         string `json:"type"`
		ContentBlock *struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Content  json.RawMessage `json:"content"`
		} `json:"content_block"`
		Delta *struct {
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return ""
	}
	switch ev.Type {
	case "content_block_start":
		if b := ev.ContentBlock; b != nil {
			t := &csText{}
			t.add(b.Text)
			t.add(b.Thinking)
			t.add(b.Name)
			t.addJSON(b.Input)
			t.addJSON(b.Content)
			return strings.Join(t.segs, "")
		}
	case "content_block_delta":
		if d := ev.Delta; d != nil {
			return d.Thinking + d.Text + d.PartialJSON
		}
	}
	return ""
}

// messagesBodyText 取非流式 messages 响应的全部输出。
func messagesBodyText(body []byte) string {
	var r struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(body, &r) != nil {
		return ""
	}
	t := &csText{}
	t.anthropicContent(r.Content)
	return t.joined()
}

// responsesEventDelta 取直通 Responses 流式事件的文本增量（正文、refusal、工具参数、思考摘要与思考正文）。
func responsesEventDelta(ev *rspEvent) string {
	switch ev.Type {
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta",
		"response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.custom_tool_call_input.delta":
		return ev.Delta
	}
	return ""
}

// responsesTerminal 报告直通事件会不会带出整段文本或结束本次响应（*.done、response.completed / incomplete）：写出前要做结束前检查。
func responsesTerminal(typ string) bool {
	return strings.HasSuffix(typ, ".done") || typ == "response.completed" || typ == "response.incomplete"
}

// responsesBodyText 取非流式 response 对象 output[] 的全部输出。
func responsesBodyText(body []byte) string {
	var r struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Input     string `json:"input"`
			Content   []struct {
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
			Summary []struct {
				Text string `json:"text"`
			} `json:"summary"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &r) != nil {
		return ""
	}
	t := &csText{}
	for _, it := range r.Output {
		for _, s := range it.Summary {
			t.add(s.Text)
		}
		for _, c := range it.Content {
			t.add(c.Text)
			t.add(c.Refusal)
		}
		t.add(it.Name)
		t.add(it.Arguments)
		t.add(it.Input)
	}
	return t.joined()
}

// ---- 每个请求的判定与输入检查 ----

// keyer 返回 HMAC 用的密钥器（没配 pepper 的测试里为 nil：不缓存、不抽中、不传 accountId）。
func (g *Gateway) keyer() moderation.Keyer {
	if g.hasher == nil {
		return nil
	}
	return g.hasher
}

// checkInput 是输入检查（proxy.go 第 7 步之后、平台计数与 TPM 准入之前）：返回非 nil 时调用方 x.reject。
// 同时定下这一次请求的内容安全状态 x.cs（送不送护栏、查不查输出），后面每次尝试的输出检查都用它。
func (x *exchange) checkInput() *apiErr {
	g := x.g
	if x.ctx.Value(safetyExemptKey{}) != nil || (g.kw == nil && g.mod == nil) {
		return nil
	}
	cfg := g.settings.ContentSafety(x.ctx)
	if !cfg.Enabled {
		return nil
	}
	embed := enum.IsEmbedLike(x.ct)
	if embed && !cfg.EmbedCheck {
		return nil
	}
	cs := &csReq{cfg: cfg, out: cfg.OutputEnabled && !embed}
	if k := g.keyer(); k != nil {
		cs.acct = moderation.AccountHash(k, x.c.UserID)
	}
	if g.mod != nil {
		sampled, watched := false, false
		guardOK := g.guardOn()
		if cfg.GuardMode == settings.GuardSample && guardOK {
			sampled = moderation.GuardSampled(g.keyer(), x.reqID, cfg.GuardSamplePercent)
			if !sampled && cfg.GuardWatchDays > 0 && g.hits != nil {
				w, err := g.hits.Watched(x.ctx, x.c.UserID, cfg.GuardWatchDays)
				if err != nil {
					g.log.Warn("gateway: content safety watched lookup failed", "request_id", x.reqID, "err", err)
				}
				watched = w
			}
		}
		cs.guard = cfg.UseGuard(guardOK, sampled, watched)
	}
	x.cs = cs

	t := x.collectInput()
	cs.input = t.joined()
	// 第一层：词库（全部输入、逐段匹配，不切片、不缓存、不受上限限制）
	if m := g.kw.Matcher(x.ctx); m.Len() > 0 {
		var hits []keyword.Hit
		for _, s := range t.segs {
			hits = append(hits, m.Match(s)...)
		}
		csChecks.WithLabelValues(csLayerKeyword, "input", hitOrPass(len(hits) > 0)).Inc()
		if len(hits) > 0 {
			x.safetyIn = true
			x.recordHit(nil, nil, contentsafety.StageInput, contentsafety.ActionRejected, keyword.Name, keyword.VerdictOf(hits), "")
			return errContentBlocked
		}
	}
	// 图片与文件：第一版只查文本；reject 时一律拒绝，不写命中记录（不是违规内容）
	if t.media && cfg.ImagePolicy == settings.ImageReject {
		x.safetyIn = true
		csMediaRejected.Inc()
		return errContentBlocked
	}
	// 第二层：护栏
	if !cs.guard || len(t.segs) == 0 {
		return nil
	}
	v, err := x.guardInput(t.segs)
	switch {
	case err != nil:
		csChecks.WithLabelValues(csLayerGuard, "input", csResultError).Inc()
		g.log.Warn("gateway: content safety input check unavailable", "request_id", x.reqID, "err", err)
		if cfg.InputFailClosed() {
			csFallback.WithLabelValues("input", csFallbackBlock).Inc()
			return errContentCheckUnavailable
		}
		csFallback.WithLabelValues("input", csFallbackPass).Inc()
		return nil
	case v.Hit:
		csChecks.WithLabelValues(csLayerGuard, "input", csResultHit).Inc()
		x.safetyIn = true
		x.recordHit(nil, nil, contentsafety.StageInput, contentsafety.ActionRejected, g.mod.Name(), v, "")
		return errContentBlocked
	}
	csChecks.WithLabelValues(csLayerGuard, "input", csResultPass).Inc()
	return nil
}

func hitOrPass(hit bool) string {
	if hit {
		return csResultHit
	}
	return csResultPass
}

// guardInput 把输入送护栏：每段按 2000 字切片、去重；已通过的分片（Redis HMAC 缓存）跳过；未缓存部分从最新的消息往前取，
// 累计不超过 input_max_chars（超出的计指标，不查）；并发送检，命中即停。通过的分片写回缓存 24 小时。
func (x *exchange) guardInput(segs []string) (moderation.Verdict, error) {
	g, cfg := x.g, x.cs.cfg
	ctx, cancel := context.WithTimeout(x.ctx, cfg.InputTimeout) // 只给读缓存用；送检另按分片数定时限
	defer cancel()
	type piece struct{ text, key string }
	var all []piece
	seen := map[string]bool{}
	k := g.keyer()
	for i := len(segs) - 1; i >= 0; i-- { // 最新的消息在最后
		for _, c := range moderation.Chunk(segs[i], moderation.MaxChunkRunes) {
			if seen[c] {
				continue
			}
			seen[c] = true
			p := piece{text: c}
			if k != nil && g.rdb != nil {
				p.key = redisx.Key("cs", "ok", moderation.ChunkKey(k, moderation.DirInput, c))
			}
			all = append(all, p)
		}
	}
	todo := all
	if k != nil && g.rdb != nil && len(all) > 0 {
		keys := make([]string, len(all))
		for i, p := range all {
			keys[i] = p.key
		}
		if vals, err := g.rdb.MGet(ctx, keys...).Result(); err == nil {
			todo = todo[:0:0]
			for i, v := range vals {
				if v == nil {
					todo = append(todo, all[i])
				} else {
					csCacheHits.Inc()
				}
			}
		}
	}
	budget := cfg.InputMaxChars
	for i, p := range todo {
		n := utf8.RuneCountInString(p.text)
		if n > budget {
			csInputCapped.Inc()
			todo = todo[:i]
			break
		}
		budget -= n
	}
	if len(todo) == 0 {
		return moderation.Verdict{Suggestion: moderation.SuggestPass}, nil
	}
	reqs := make([]moderation.Req, len(todo))
	for i, p := range todo {
		reqs[i] = moderation.Req{Direction: moderation.DirInput, Text: p.text, ChatID: x.reqID, AccountHash: x.cs.acct}
	}
	hit, passed, firstErr := x.guardParallel(reqs, cfg.InputTimeout)
	if hit != nil {
		return *hit, nil
	}
	// 通过的分片写缓存（只有 HMAC）；出错的那次也写已通过的部分，买家重试时少花钱
	if k != nil && g.rdb != nil {
		pipe := g.rdb.Pipeline()
		n := 0
		for i, ok := range passed {
			if ok {
				pipe.Set(context.WithoutCancel(x.ctx), todo[i].key, "1", csChunkTTL)
				n++
			}
		}
		if n > 0 {
			cctx, ccancel := context.WithTimeout(context.WithoutCancel(x.ctx), time.Second)
			_, _ = pipe.Exec(cctx)
			ccancel()
		}
	}
	if firstErr != nil {
		return moderation.Verdict{}, firstErr
	}
	return moderation.Verdict{Suggestion: moderation.SuggestPass}, nil
}

// guardCall 送一次护栏：先拿全平台每秒名额（content_safety_qps_limit），拿不到按限流（服务不可用）。
// 护栏调用计数由装配层的 moderation.WithCallCounter 做，这里不再计数。
func (x *exchange) guardCall(ctx context.Context, req moderation.Req) (moderation.Verdict, error) {
	if err := x.g.csToken(ctx, x.cs.cfg.QPSLimit); err != nil {
		return moderation.Verdict{}, err
	}
	v, err := x.g.mod.Check(ctx, req)
	if err != nil && !moderation.IsUnavailable(err) {
		err = errors.Join(moderation.ErrUnavailable, err) // 其他错误（含 ErrTooLong）同样按失败策略处理
	}
	return v, err
}

// csToken 取全平台送检名额：Redis 按秒计数（st:cs:qps:<秒>，值只有次数），超出时等到下一秒再试，最多等 csTokenMaxWait
// 或 ctx 到期；拿不到返回 ErrRateLimited。Redis 不可用时放行（不因缓存抖动拦掉全部请求）。
func (g *Gateway) csToken(ctx context.Context, qps int) error {
	if g.rdb == nil || qps <= 0 {
		return nil
	}
	deadline := time.Now().Add(csTokenMaxWait)
	for {
		now := time.Now()
		sec := now.Unix()
		n, err := redisx.CountWindow(ctx, g.rdb, redisx.Key("cs", "qps", strconv.FormatInt(sec, 10)), 2*time.Second)
		if err != nil {
			if ctx.Err() != nil {
				return moderation.ErrRateLimited
			}
			return nil
		}
		if n <= int64(qps) {
			return nil
		}
		next := time.Unix(sec+1, 0)
		if next.After(deadline) {
			csRateLimited.Inc()
			return moderation.ErrRateLimited
		}
		t := time.NewTimer(next.Sub(now))
		select {
		case <-ctx.Done():
			t.Stop()
			csRateLimited.Inc()
			return moderation.ErrRateLimited
		case <-t.C:
		}
	}
}

// ---- 命中记录 ----

// recordHit 写一条命中记录（一个买家请求只写一条）：先生成 ID，再在后台协程里加密正文、写库（有界并发、5 秒超时，
// 写满丢弃并计指标；失败只记请求 ID 与错误，不记正文）。m、lst 为 nil 表示输入命中。output 是截至命中的输出。
func (x *exchange) recordHit(m *Meter, lst *Listing, stage, action int16, provider string, v moderation.Verdict, output string) {
	g, cs := x.g, x.cs
	if cs == nil || cs.recorded || x.c == nil {
		return
	}
	cs.recorded = true
	if g.hits == nil {
		return
	}
	h := &contentsafety.Hit{ID: ids.New(), RequestID: x.reqID, UserID: x.c.UserID, APIKeyID: x.c.KeyID, ProjectID: x.c.projectMeterID(),
		CallType: x.ct, IsStream: x.stream, Stage: stage, Action: action, ClientIP: x.ip, Direction: contentsafety.DirectionInput}
	h.ModelCode = x.modelRaw
	if x.model != nil {
		h.ModelCode = x.model.Code
	}
	if h.ModelCode == "" {
		h.ModelCode = "-"
	}
	if x.pinned != nil {
		h.ListingID, h.SellerID = x.pinned.ID, x.pinned.SellerID
	}
	if m != nil {
		h.Direction, h.CallID = contentsafety.DirectionOutput, m.RequestID
	}
	if lst != nil {
		h.ListingID, h.SellerID = lst.ID, lst.SellerID
	}
	h.FromVerdict(provider, v)
	body := contentsafety.Body{Input: cs.input, Output: output}
	maxBytes := cs.cfg.BodyMaxBytes
	select {
	case g.csSlots <- struct{}{}:
	default:
		csHitWrites.WithLabelValues("dropped").Inc()
		g.log.Error("gateway: content hit dropped (writer busy)", "request_id", x.reqID)
		return
	}
	go func() {
		defer func() { <-g.csSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), csWriteTimeout)
		defer cancel()
		if g.enc != nil {
			packed, chars, truncated, err := contentsafety.SealBody(ctx, g.enc, h.ID, body, maxBytes)
			if err != nil {
				g.log.Error("gateway: content hit body seal failed", "request_id", h.RequestID, "err", err)
			} else {
				h.BodyEnc, h.BodyChars, h.BodyTruncated = packed, chars, truncated
			}
		}
		if err := g.hits.Record(ctx, h); errors.Is(err, contentsafety.ErrEscalation) {
			// 命中行已写入，只是重复命中升级没做成（contentsafety.escalate_retry 补做）
			csHitWrites.WithLabelValues("escalate_error").Inc()
			g.log.Warn("gateway: content hit escalation failed", "request_id", h.RequestID, "err", err)
			return
		} else if err != nil {
			csHitWrites.WithLabelValues("error").Inc()
			g.log.Error("gateway: content hit write failed", "request_id", h.RequestID, "err", err)
			return
		}
		csHitWrites.WithLabelValues("ok").Inc()
	}()
}

// csBudget 是并发送检 n 片的总时限：单次时限 × 分片轮数（ceil(n / 并发数)），封顶 csMaxRounds 轮。
// 只用单次时限时，长输入或长输出（例如 6 万字 = 30 片）必然超时，按失败策略要么全拒、要么不查就放行。
func csBudget(base time.Duration, n int) time.Duration {
	rounds := (n + csInputWorkers - 1) / csInputWorkers
	rounds = max(1, min(rounds, csMaxRounds))
	return base * time.Duration(rounds)
}

// guardParallel 并发送检多片（最多 csInputWorkers 路，每片各拿全平台限流名额），命中即停（没发出的不再花钱）。
// 返回命中的结论（nil = 没命中）、每片是否通过、以及第一个错误（有命中时忽略）。
func (x *exchange) guardParallel(reqs []moderation.Req, base time.Duration) (*moderation.Verdict, []bool, error) {
	ctx, cancel := context.WithTimeout(x.ctx, csBudget(base, len(reqs)))
	defer cancel()
	type res struct {
		i   int
		v   moderation.Verdict
		err error
	}
	out := make(chan res, len(reqs))
	sem := make(chan struct{}, csInputWorkers)
	for i, r := range reqs {
		go func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				out <- res{i: i, err: moderation.ErrTimeout}
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil { // 命中后已取消：不再发出
				out <- res{i: i, err: moderation.ErrTimeout}
				return
			}
			v, err := x.guardCall(ctx, r)
			out <- res{i: i, v: v, err: err}
		}()
	}
	var hit *moderation.Verdict
	var firstErr error
	passed := make([]bool, len(reqs))
	for range reqs {
		r := <-out
		switch {
		case r.err == nil && r.v.Hit:
			if hit == nil {
				v := r.v
				hit = &v
				cancel() // 命中即停
			}
		case r.err == nil:
			passed[r.i] = true
		case firstErr == nil:
			firstErr = r.err
		}
	}
	return hit, passed, firstErr
}

// ---- 输出检查 ----

// checkOutputBody 是非流式输出检查（写响应头之前）：每个选项整段先过词库，没命中且送护栏时再整段送护栏（切片逐片，命中即停）。
// 返回非 nil 时调用方不写响应、返回 attemptFail（不可重试）；m 已填好状态与 safety_blocked。
func (x *exchange) checkOutputBody(texts []csDelta, lst *Listing, m *Meter) *attemptFail {
	cs := x.cs
	if cs == nil || !cs.out || len(texts) == 0 {
		return nil
	}
	g := x.g
	all := func() string {
		parts := make([]string, len(texts))
		for i, d := range texts {
			parts[i] = d.text
		}
		return strings.Join(parts, "\n")
	}
	if km := g.kw.Matcher(x.ctx); km.Len() > 0 {
		var hits []keyword.Hit
		for _, d := range texts {
			hits = append(hits, km.Match(d.text)...)
		}
		csChecks.WithLabelValues(csLayerKeyword, "output", hitOrPass(len(hits) > 0)).Inc()
		if len(hits) > 0 {
			return x.outputBodyHit(m, lst, keyword.Name, keyword.VerdictOf(hits), all())
		}
	}
	if !cs.guard {
		return nil
	}
	// 每个选项切片后一起并发送检、命中即停；时限按分片数放宽（同输入），长回答不会因单次时限而必然超时
	var reqs []moderation.Req
	for _, d := range texts {
		for _, c := range moderation.Chunk(d.text, moderation.MaxChunkRunes) {
			reqs = append(reqs, moderation.Req{Direction: moderation.DirOutput, Text: c, ChatID: x.reqID,
				SessionID: x.reqID + "." + strconv.Itoa(d.idx), Done: true, AccountHash: cs.acct})
		}
	}
	hv, _, err := x.guardParallel(reqs, cs.cfg.InputTimeout)
	var v moderation.Verdict
	if hv != nil {
		v, err = *hv, nil
	}
	switch {
	case v.Hit:
		csChecks.WithLabelValues(csLayerGuard, "output", csResultHit).Inc()
		return x.outputBodyHit(m, lst, g.mod.Name(), v, all())
	case err != nil:
		csChecks.WithLabelValues(csLayerGuard, "output", csResultError).Inc()
		g.log.Warn("gateway: content safety output check unavailable", "request_id", m.RequestID, "err", err)
		if cs.cfg.OutputFailClosed() {
			csFallback.WithLabelValues("output", csFallbackBlock).Inc()
			m.StatusCode, m.ErrorCode = errContentCheckUnavailable.Status, string(errContentCheckUnavailable.Code)
			return &attemptFail{err: errContentCheckUnavailable}
		}
		csFallback.WithLabelValues("output", csFallbackPass).Inc()
		return nil
	}
	csChecks.WithLabelValues(csLayerGuard, "output", csResultPass).Inc()
	return nil
}

func (x *exchange) outputBodyHit(m *Meter, lst *Listing, provider string, v moderation.Verdict, output string) *attemptFail {
	m.StatusCode, m.ErrorCode, m.SafetyBlocked = errContentBlocked.Status, string(errContentBlocked.Code), SafetyOutput
	x.recordHit(m, lst, contentsafety.StageOutputBody, contentsafety.ActionWithheld, provider, v, output)
	return &attemptFail{err: errContentBlocked}
}

// csLimited 是带全平台限流的护栏（CheckAll 逐片调用时每片都要拿名额）。
type csLimited struct{ x *exchange }

func (l csLimited) Name() string { return l.x.g.mod.Name() }
func (l csLimited) Check(ctx context.Context, req moderation.Req) (moderation.Verdict, error) {
	return l.x.guardCall(ctx, req)
}

// outGuard 是一次尝试的流式输出检查。只由转发协程调用（Feed / Finish / close），护栏分段在一个后台协程里串行送检，
// 结论经 res 通道回到转发协程；只有转发协程写 x.w。
type outGuard struct {
	x     *exchange
	m     *Meter
	lst   *Listing
	kwm   *keyword.Matcher
	kws   map[int]*keyword.Stream
	text  map[int]*strings.Builder // 每路已喂入的输出（命中时留存，只在内存里）
	order []int
	dirty bool // 上次结束前检查之后又有新文本

	guard   bool
	segs    map[int]*csSeg
	jobs    chan csJob
	res     chan csResult
	pending int          // 在途（还没取回结论、也没放弃）的分段数
	seq     int64        // 已排队的分段序号
	gaveUp  atomic.Int64 // 序号不大于它的分段已放弃（结束前检查超时）：后台不再送检，结论不再计入 pending
	ctx     context.Context
	cancel  context.CancelFunc
}

// csSeg 是一路输出的护栏分段状态：pend 是还没送检的新文本，tail 是上一段末尾的重叠部分。
type csSeg struct {
	tail string
	pend []rune
	sent bool
}

type csJob struct {
	seq   int64
	idx   int
	text  string
	final bool
}

type csResult struct {
	seq   int64
	v     moderation.Verdict
	err   error
	final bool
}

// newOutGuard 为一次尝试建流式输出检查；这次请求不查输出时返回 nil。
func (x *exchange) newOutGuard(m *Meter, lst *Listing) *outGuard {
	cs := x.cs
	if cs == nil || !cs.out {
		return nil
	}
	og := &outGuard{x: x, m: m, lst: lst, kwm: x.g.kw.Matcher(x.ctx), kws: map[int]*keyword.Stream{}, text: map[int]*strings.Builder{}}
	if cs.guard {
		og.guard = true
		og.segs = map[int]*csSeg{}
		og.jobs = make(chan csJob, csOutQueue)
		og.res = make(chan csResult, csOutQueue+8)
		og.ctx, og.cancel = context.WithCancel(context.WithoutCancel(x.ctx))
		go og.worker()
	}
	return og
}

// close 结束后台送检（转发结束时 defer 调用）。
func (og *outGuard) close() {
	if og == nil || !og.guard {
		return
	}
	og.cancel()
	close(og.jobs)
}

func (og *outGuard) worker() {
	x := og.x
	for j := range og.jobs {
		if og.ctx.Err() != nil || j.seq <= og.gaveUp.Load() {
			continue // 已放弃的分段不再花钱送检
		}
		ctx, cancel := context.WithTimeout(og.ctx, x.cs.cfg.InputTimeout)
		v, err := x.guardCall(ctx, moderation.Req{Direction: moderation.DirOutput, Text: j.text, ChatID: x.reqID,
			SessionID: x.reqID + "." + strconv.Itoa(j.idx), Done: j.final, AccountHash: x.cs.acct})
		cancel()
		select {
		case og.res <- csResult{seq: j.seq, v: v, err: err, final: j.final}:
		case <-og.ctx.Done():
		}
	}
}

// Feed 喂入一个文本增量（写给买家之前）：词库同步检查；送护栏时攒够一段就排队异步送检；再非阻塞地取回已出的护栏结论。
func (og *outGuard) Feed(idx int, delta string) *csOutcome {
	if og == nil || delta == "" {
		return nil
	}
	b := og.text[idx]
	if b == nil {
		b = &strings.Builder{}
		og.text[idx] = b
		og.order = append(og.order, idx)
	}
	b.WriteString(delta)
	og.dirty = true
	if og.kwm.Len() > 0 {
		s := og.kws[idx]
		if s == nil {
			s = og.kwm.NewStream()
			og.kws[idx] = s
		}
		if sh := s.Feed(delta); len(sh) > 0 {
			hits := make([]keyword.Hit, len(sh))
			for i, h := range sh {
				hits[i] = h.Hit
			}
			csChecks.WithLabelValues(csLayerKeyword, "output", csResultHit).Inc()
			return &csOutcome{err: errContentBlocked, hit: true, provider: keyword.Name, verdict: keyword.VerdictOf(hits),
				stage: contentsafety.StageStreamSegment}
		}
	}
	if og.guard {
		cfg := og.x.cs.cfg
		sg := og.segs[idx]
		if sg == nil {
			sg = &csSeg{}
			og.segs[idx] = sg
		}
		sg.pend = append(sg.pend, []rune(delta)...)
		thr := cfg.StreamFirstChars
		if sg.sent {
			thr = cfg.StreamSegmentChars
		}
		for len(sg.pend) >= thr {
			piece := sg.tail + string(sg.pend[:thr])
			sg.pend, sg.sent = sg.pend[thr:], true
			sg.tail = lastRunes(piece, cfg.StreamOverlapChars)
			if o := og.enqueue(csJob{idx: idx, text: piece}); o != nil {
				return o
			}
			thr = cfg.StreamSegmentChars
		}
	}
	return og.poll()
}

func lastRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// enqueue 排一段护栏送检；队列满（护栏太慢）时按服务不可用处理。
func (og *outGuard) enqueue(j csJob) *csOutcome {
	og.seq++
	j.seq = og.seq
	select {
	case og.jobs <- j:
		og.pending++
		return nil
	default:
		return og.unavailable(errors.New("content safety output queue full"))
	}
}

// poll 非阻塞地取回已出的护栏结论。
func (og *outGuard) poll() *csOutcome {
	if og == nil || !og.guard {
		return nil
	}
	for {
		select {
		case r := <-og.res:
			if o := og.take(r); o != nil {
				return o
			}
		default:
			return nil
		}
	}
}

// take 处理一个取回的结论。已放弃的分段（结束前检查超时后才回来的）不计入 pending——否则会顶掉之后新分段的位置，
// 让下次结束前检查不等新的最后一段；它的出错不再处理（当时已按服务不可用处理过），命中仍然中断。
func (og *outGuard) take(r csResult) *csOutcome {
	if r.seq <= og.gaveUp.Load() {
		if r.err != nil || !r.v.Hit {
			return nil
		}
		return og.handle(r)
	}
	og.pending--
	return og.handle(r)
}

func (og *outGuard) handle(r csResult) *csOutcome {
	switch {
	case r.err != nil:
		return og.unavailable(r.err)
	case r.v.Hit:
		csChecks.WithLabelValues(csLayerGuard, "output", csResultHit).Inc()
		st := contentsafety.StageStreamSegment
		if r.final {
			st = contentsafety.StageStreamFinal
		}
		return &csOutcome{err: errContentBlocked, hit: true, provider: og.x.g.mod.Name(), verdict: r.v, stage: st}
	}
	csChecks.WithLabelValues(csLayerGuard, "output", csResultPass).Inc()
	return nil
}

// unavailable 是护栏出错：失败策略 closed 时中断（content_check_unavailable），否则放行并计指标。
func (og *outGuard) unavailable(err error) *csOutcome {
	x := og.x
	csChecks.WithLabelValues(csLayerGuard, "output", csResultError).Inc()
	x.g.log.Warn("gateway: content safety output check unavailable", "request_id", og.m.RequestID, "err", err)
	if x.cs.cfg.OutputFailClosed() {
		csFallback.WithLabelValues("output", csFallbackBlock).Inc()
		return &csOutcome{err: errContentCheckUnavailable}
	}
	csFallback.WithLabelValues("output", csFallbackPass).Inc()
	return nil
}

// Finish 是结束前检查（写结束事件之前：[DONE]、message_stop、Responses 的 *.done / response.completed、流结束）：
// 把每路还没送检的最后一段同步送护栏（done=true），并等完所有在途分段，总共最多 final_timeout_ms；超时按服务不可用处理。
// 可以多次调用，没有新文本、没有在途分段时立即返回。
func (og *outGuard) Finish() *csOutcome {
	if og == nil || !og.guard {
		return nil
	}
	if og.dirty {
		og.dirty = false
		for _, idx := range og.order {
			sg := og.segs[idx]
			if sg == nil || len(sg.pend) == 0 {
				continue
			}
			piece := sg.tail + string(sg.pend)
			sg.pend, sg.sent = nil, true
			sg.tail = lastRunes(piece, og.x.cs.cfg.StreamOverlapChars)
			if o := og.enqueue(csJob{idx: idx, text: piece, final: true}); o != nil {
				return o
			}
		}
	}
	if og.pending == 0 {
		return nil
	}
	t := time.NewTimer(og.x.cs.cfg.FinalTimeout)
	defer t.Stop()
	for og.pending > 0 {
		select {
		case r := <-og.res:
			if o := og.take(r); o != nil {
				return o
			}
		case <-t.C:
			og.gaveUp.Store(og.seq) // 剩下的不再等：标为放弃，迟到的结论不计入之后的分段
			og.pending = 0
			return og.unavailable(moderation.ErrTimeout)
		case <-og.x.ctx.Done():
			return nil
		}
	}
	return nil
}

// output 是截至目前喂入的输出（各路按出现顺序，换行分隔）。
func (og *outGuard) output() string {
	parts := make([]string, 0, len(og.order))
	for _, idx := range og.order {
		parts = append(parts, og.text[idx].String())
	}
	return strings.Join(parts, "\n")
}

// apply 记下中断：命中时计量 safety_blocked=2 并写命中记录。committed 表示已经向买家写出了 200（中断输出），否则是扣下响应。
func (og *outGuard) apply(o *csOutcome, committed bool) {
	if !o.hit {
		return
	}
	og.m.SafetyBlocked = SafetyOutput
	action := contentsafety.ActionInterrupted
	if !committed {
		action = contentsafety.ActionWithheld
	}
	og.x.recordHit(og.m, og.lst, o.stage, action, o.provider, o.verdict, og.output())
}

// guardOn 报告护栏现在可不可用：装配层给了动态判断（后台配置的护栏）就现判，否则看启动时的配置。
func (g *Gateway) guardOn() bool {
	if g.guardFn != nil {
		return g.guardFn()
	}
	return g.guardOK
}
