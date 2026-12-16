package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// POST /v1/responses（OpenAI Responses API）：
//
//	选路：与 chat 同一条链路（鉴权、余额、Key 范围、候选集、计量）；候选里有「原生支持 Responses」的挂牌（Listing.ResponsesNative）时只在它们里选，
//	      请求原样（去掉 stripKeys）发到引擎 /v1/responses 直通；没有时转成 chat/completions 发到引擎 /v1/chat/completions，
//	      结果转回 Responses 格式，响应头 X-ST-Protocol-Converted: 1，用量记录 protocol_converted = true。
//	      转不了的请求（previous_response_id、内置工具等，见 responses_convert.go）在没有原生挂牌时 503 no_native_listing。
//	计量：直通读 Responses 的 usage（input_tokens 含缓存，换成 chat 外形后与 chat 同一套规范化）；转换读 chat 的 usage。
//	      输入侧平台计数按转换后的 chat 请求数（直通也一样，计数只看内容）；输出侧按直通事件 / chat 分片数。
//	错误：OpenAI 风格错误体；流式已写出 200 之后出错写 response.failed（只带平台错误码与固定文案）。

const (
	pathResponses = "/v1/responses"
	pathChat      = "/v1/chat/completions"
)

// prepResponses 在读完请求体后转换一次（readBody 调）：请求不合法 400；转不了的记下，选路时只用原生挂牌。
func (x *exchange) prepResponses() *apiErr {
	if e := rspPricedTool(x.body); e != nil {
		return e
	}
	chat, bad, conv := responsesToChat(x.body)
	if bad != nil {
		return bad
	}
	echo := map[string]json.RawMessage{}
	for _, k := range rspEchoKeys {
		if v, ok := x.body[k]; ok {
			echo[k] = v
		}
	}
	x.rsp = &rspState{chat: chat, convErr: conv, echo: echo}
	return nil
}

// responsesMaxTokens 读 max_output_tokens（requestedMaxTokens 调）：必须是正整数，不超过模型输出上限。
func (x *exchange) responsesMaxTokens() (int64, *apiErr) {
	raw, ok := x.body["max_output_tokens"]
	if !ok || isNull(raw) {
		return 0, nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
		return 0, newErr(httpx.CodeInvalidRequest, "max_output_tokens 必须是正整数")
	}
	if x.model.MaxOutput > 0 && n > x.model.MaxOutput {
		return 0, newErr(httpx.CodeInvalidRequest, fmt.Sprintf("max_output_tokens 超过该模型的输出上限 %d", x.model.MaxOutput))
	}
	return n, nil
}

// rspNativeOK 报告挂牌能否接这次 /v1/responses：原生支持的总能接；不支持的要请求能转换。
func (x *exchange) rspNativeOK(l *Listing) bool {
	return l.ResponsesNative || x.rsp == nil || x.rsp.convErr == nil
}

// rspNativeTarget 判断这次尝试是否直通：定向挂牌看挂牌；组内选路（候选 = 全组）要全组都原生。
func rspNativeTarget(t target, p *plan) bool {
	if t.listing != nil {
		return t.listing.ResponsesNative
	}
	if len(p.cands) == 0 {
		return false
	}
	for _, l := range p.cands {
		if !l.ResponsesNative {
			return false
		}
	}
	return true
}

// prepAttempt 在每次尝试前定下直通还是转换，并设好引擎路径。
func (x *exchange) rspPrepAttempt(t target, p *plan) {
	x.rsp.native = rspNativeTarget(t, p)
	x.path = pathChat
	if x.rsp.native {
		x.path = pathResponses
	}
}

// buildResponsesBody 组引擎请求体：直通用原请求体，转换用 chat 体。
func (x *exchange) buildResponsesBody(t target) ([]byte, error) {
	src := x.rsp.chat
	if x.rsp.native {
		src = x.body
	}
	out := make(map[string]json.RawMessage, len(src)+2)
	for k, v := range src {
		if !stripKey(k) {
			out[k] = v
		}
	}
	model := x.model.Code
	if t.listing != nil {
		model = t.listing.Ext
		out["num_retries"] = json.RawMessage("0")
	}
	mb, _ := json.Marshal(model)
	out["model"] = mb
	if x.rsp.native {
		if x.capped != nil {
			out["max_output_tokens"] = json.RawMessage(strconv.FormatInt(*x.capped, 10))
		}
		return json.Marshal(out)
	}
	if v, ok := out["max_tokens"]; ok && x.model.MaxTokensKey != "" && x.model.MaxTokensKey != "max_tokens" {
		delete(out, "max_tokens")
		out[x.model.MaxTokensKey] = v
	}
	if x.stream {
		out["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	if x.capped != nil {
		out[x.model.MaxTokensKey] = json.RawMessage(strconv.FormatInt(*x.capped, 10))
	}
	return json.Marshal(out)
}

// relayResponses 处理 /v1/responses 的成功响应（attempt 调）。
func (x *exchange) relayResponses(resp *http.Response, lst *Listing, m *Meter, ttfb int64) *attemptFail {
	if x.stream && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return x.relayResponsesStream(resp, lst, m, ttfb)
	}
	g := x.g
	limit := g.setInt(x.ctx, "max_response_mb", 32) << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if x.r.Context().Err() != nil {
			m.ClientDisconnect, m.StatusCode, m.ErrorCode = true, 499, "client_disconnected"
			x.committed = true
			return nil
		}
		m.StatusCode, m.ErrorCode = 502, string(httpx.CodeUpstreamError)
		return &attemptFail{err: errUpstream, retryable: true}
	}
	if int64(len(b)) > limit {
		m.responseLimit = true
		g.log.Warn("gateway: response too large", "request_id", m.RequestID)
		m.StatusCode, m.ErrorCode = 502, string(httpx.CodeUpstreamError)
		return &attemptFail{err: errUpstream}
	}
	cnt := newOutCounter(x.model.Coef)
	cnt.tc, cnt.jc = x.newToolCheck(), x.newJSONCheck()
	var out []byte
	if x.rsp.native {
		var env struct {
			Usage json.RawMessage `json:"usage"`
		}
		_ = json.Unmarshal(b, &env)
		if cb := rspUsageToChat(env.Usage); cb != nil {
			if u, ok := engine.ReadBodyUsage(cb); ok {
				fillUsage(m, u)
			}
		}
		countResponsesOutput(cnt, b)
		out = x.cleanResponseBody(b)
	} else {
		if u, ok := engine.ReadBodyUsage(b); ok {
			fillUsage(m, u)
		}
		countChatOutput(cnt, b)
		conv, ok := newRspBuilder(rspResponseID(x.reqID), x.model.Code, x.g.now().Unix(), x.rsp.echo).chatBodyToResponse(b)
		if !ok {
			g.log.Warn("gateway: responses conversion failed: engine body not json", "request_id", m.RequestID)
			m.StatusCode, m.ErrorCode = 502, string(httpx.CodeUpstreamError)
			return &attemptFail{err: errUpstream}
		}
		out = conv
	}
	setOutCount(m, cnt)
	m.TTFTMs = &ttfb
	// 非流式输出整段查完再返回（直通查 response 对象，转换查 chat 原文）
	if x.cs != nil {
		texts := chatBodyTexts(b)
		if x.rsp.native {
			texts = []csDelta{{text: responsesBodyText(b)}}
		}
		if f := x.checkOutputBody(texts, lst, m); f != nil {
			return f
		}
	}
	x.writeHeaders("application/json", lst, http.StatusOK)
	if _, err := x.w.Write(out); err != nil {
		m.ClientDisconnect = true
	}
	m.StatusCode, m.ContentForwarded = http.StatusOK, len(out) > 0
	return nil
}

// cleanResponseBody 清理直通的 response 对象：model 改成统一模型名，删私有元数据键（顶层、output[] 条目），usage.cost 删掉。
func (x *exchange) cleanResponseBody(b []byte) []byte {
	nb, ch := editObject(b, x.cleanResponseObj)
	if !ch {
		return b
	}
	return nb
}

func (x *exchange) cleanResponseObj(top map[string]json.RawMessage) bool {
	changed := x.clean.setModel(top)
	if dropPrivate(top) {
		changed = true
	}
	if raw, ok := top["output"]; ok {
		if nv, ch := editArray(raw, dropPrivate); ch {
			top["output"], changed = nv, true
		}
	}
	if u, ok := top["usage"]; ok {
		if nu, ch := dropKey(u, "cost"); ch {
			top["usage"], changed = nu, true
		}
	}
	return changed
}

// rspEvent 是直通流式事件里要看的部分。
type rspEvent struct {
	Type     string          `json:"type"`
	Delta    string          `json:"delta"`
	Response json.RawMessage `json:"response"`
	Item     json.RawMessage `json:"item"`
	Seq      *int            `json:"sequence_number"`
}

// countResponsesEvent 数一个直通流式事件的输出；返回是否带内容。
func countResponsesEvent(o *outCounter, ev *rspEvent) bool {
	// function_call 条目结束时带完整参数，在这里校验；response.incomplete = 被截断，不计入
	switch ev.Type {
	case "response.output_item.done":
		var it struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if o.tc != nil && json.Unmarshal(ev.Item, &it) == nil && it.Type == "function_call" {
			o.tc.whole(it.Name, []byte(it.Arguments))
		}
	case "response.incomplete":
		o.stopReason("incomplete")
	}
	if ev.Delta == "" {
		return false
	}
	switch ev.Type {
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta":
		switch ev.Type { // 结构化输出校验只看正文；拒答不计入
		case "response.output_text.delta":
			o.jc.text(ev.Delta)
		case "response.refusal.delta":
			o.jc.drop()
		}
		o.main.Add(ev.Delta)
		return true
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		o.reason.Add(ev.Delta)
		return true
	}
	return false
}

// countResponsesOutput 数非流式 response 对象的 output[]：message 的 output_text / refusal、function_call 的名字与参数、reasoning 摘要。
func countResponsesOutput(o *outCounter, body []byte) {
	var r struct {
		Status string `json:"status"`
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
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
		return
	}
	if r.Status == "incomplete" {
		o.stopReason("incomplete")
	}
	for _, it := range r.Output {
		switch it.Type {
		case "message":
			for _, c := range it.Content {
				o.jc.text(c.Text)
				if c.Refusal != "" {
					o.jc.drop()
				}
				o.main.Add(c.Text + c.Refusal)
			}
		case "function_call":
			o.tc.whole(it.Name, []byte(it.Arguments))
			o.main.Break()
			o.main.Add(it.Name)
			o.main.Break()
			o.main.Add(it.Arguments)
		case "reasoning":
			for _, s := range it.Summary {
				o.reason.Add(s.Text)
			}
		}
	}
}

// relayResponsesStream 逐片转发 /v1/responses 的流（规则同 relayStream：首个事件前不写状态行、错误分片换成平台错误、分片与总量上限、空闲超时）。
// 直通：事件原样转发（response 对象里的 model 改写、私有键删掉），usage 取 response.completed / incomplete / failed 里的 response.usage。
// 转换：chat 分片喂给 rspBuilder，写出 Responses 事件；[DONE] 或流结束时写 response.completed。
func (x *exchange) relayResponsesStream(resp *http.Response, lst *Listing, m *Meter, ttfb int64) *attemptFail {
	g := x.g
	maxChunk := int(g.setInt(x.ctx, "max_chunk_kb", 1024) << 10)
	maxTotal := g.setInt(x.ctx, "max_stream_mb", 64) << 20
	rd := &sseReader{br: bufio.NewReaderSize(resp.Body, maxChunk+16), maxEvent: maxChunk}
	native := x.rsp.native
	su := engine.NewStreamUsage(enum.CallChat) // 转换模式：chat 分片的 usage
	var nativeUsage *engine.Usage
	cnt := newOutCounter(x.model.Coef)
	cnt.tc, cnt.jc = x.newToolCheck(), x.newJSONCheck()
	rc := http.NewResponseController(x.w)
	activeStreams.Inc()
	defer activeStreams.Dec()
	og := x.newOutGuard(m, lst) // 流式输出检查；nil = 不查
	defer og.close()
	bld := newRspBuilder(rspResponseID(x.reqID), x.model.Code, g.now().Unix(), x.rsp.echo)
	if native {
		bld.started = true // 直通由上游发 response.created；失败事件沿用上游的 id 与序号
	}

	idle := time.AfterFunc(g.idleTimeout, func() { resp.Body.Close() })
	defer idle.Stop()

	var total int64
	first := true
	finish := func(status int, code string) {
		setOutCount(m, cnt)
		if native {
			if nativeUsage != nil {
				fillUsage(m, *nativeUsage)
			}
		} else if u, ok := su.Result(); ok {
			fillUsage(m, u)
		}
		m.StatusCode = status
		if code != "" {
			m.ErrorCode = code
		}
	}
	commit := func() {
		h := x.w.Header()
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		x.writeHeaders("text/event-stream; charset=utf-8", lst, http.StatusOK)
		_ = rc.Flush()
	}
	write := func(b []byte) bool {
		if len(b) == 0 {
			return true
		}
		if _, err := x.w.Write(b); err != nil {
			m.ClientDisconnect = true
			finish(499, "client_disconnected")
			return false
		}
		if err := rc.Flush(); err != nil {
			m.ClientDisconnect = true
			finish(499, "client_disconnected")
			return false
		}
		return true
	}
	midFail := func(e *apiErr) {
		_, _ = x.w.Write(bld.failed(e, x.reqID))
		_ = rc.Flush()
		finish(http.StatusOK, string(e.Code))
	}
	// safetyStop 是内容安全中断：还没写出状态行时返回 JSON 错误（不可重试），否则写 response.failed 后结束。
	safetyStop := func(o *csOutcome) *attemptFail {
		og.apply(o, !first)
		if first {
			finish(o.err.Status, string(o.err.Code))
			return &attemptFail{err: o.err}
		}
		midFail(o.err)
		return nil
	}
	for {
		ev, err := rd.next()
		if err != nil {
			if x.r.Context().Err() != nil {
				m.ClientDisconnect = true
				finish(499, "client_disconnected")
				x.committed = true
				return nil
			}
			if errors.Is(err, io.EOF) {
				if o := og.Finish(); o != nil { // response.completed 带全文：先查最后一段
					return safetyStop(o)
				}
				// 直通必须等到响应级结束事件，条目级 *.done 不能代替整条响应。
				if !first && !native && cnt.streamFinished() {
					var out []byte
					bld.end(&out)
					if write(out) {
						finish(http.StatusOK, "")
					}
					return nil
				}
				err = io.ErrUnexpectedEOF
			}
			m.responseLimit = errors.Is(err, errChunkTooLarge)
			g.log.Warn("gateway: stream read failed", "request_id", m.RequestID, "err", err)
			if first {
				finish(502, string(httpx.CodeUpstreamError))
				return &attemptFail{err: errUpstream, retryable: !errors.Is(err, errChunkTooLarge)}
			}
			midFail(errUpstream)
			return nil
		}
		idle.Reset(g.idleTimeout)
		total += int64(len(ev.raw))
		if total > maxTotal {
			m.responseLimit = true
			g.log.Warn("gateway: stream too large", "request_id", m.RequestID)
			if first {
				finish(502, string(httpx.CodeUpstreamError))
				return &attemptFail{err: errUpstream}
			}
			midFail(errUpstream)
			return nil
		}
		sev := engine.SSEEvent{Event: ev.event, Data: ev.data}
		d := bytes.TrimSpace(ev.data)
		var rev rspEvent
		if native && len(d) > 0 && d[0] == '{' {
			_ = json.Unmarshal(d, &rev)
			if rev.Seq != nil {
				bld.seq = *rev.Seq + 1
			}
			if rev.Type == "response.created" && len(rev.Response) > 0 {
				var r struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(rev.Response, &r) == nil && r.ID != "" {
					bld.id = r.ID
				}
			}
		}
		ge, isErr := engine.TranslateStreamError(sev)
		upstreamFailed := native && (rev.Type == "response.failed" || rev.Type == "error")
		if isErr || ev.event == "error" || upstreamFailed {
			if !isErr {
				ge = engine.TranslateError(http.StatusInternalServerError, ev.data)
			}
			if native && rev.Type == "response.failed" {
				// 上游的失败事件里也带 usage（已消耗的部分照样计量）
				nativeUsage = responseUsage(rev.Response)
			}
			x.logEngineError(m.RequestID, ge)
			e := fromGateway(ge)
			if first {
				finish(e.Status, string(e.Code))
				return &attemptFail{err: e, retryable: e.Status == http.StatusTooManyRequests || e.Status >= 500}
			}
			midFail(e)
			return nil
		}
		if first && ev.heartbeat() {
			continue
		}
		if !native && first && string(d) == "[DONE]" {
			finish(502, string(httpx.CodeUpstreamError))
			return &attemptFail{err: errUpstream, retryable: true}
		}
		// 文本增量先过词库、取回护栏结论；会带出全文或结束响应的事件（*.done、response.completed、[DONE]）前做结束前检查
		if og != nil {
			var o *csOutcome
			terminal := false
			if native {
				o = og.Feed(0, responsesEventDelta(&rev))
				terminal = responsesTerminal(rev.Type)
			} else if string(d) == "[DONE]" {
				terminal = true
			} else if len(d) > 0 && d[0] == '{' {
				for _, cd := range chatChunkDeltas(d) {
					if o = og.Feed(cd.idx, cd.text); o != nil {
						break
					}
				}
			}
			if o == nil {
				o = og.poll()
			}
			if o == nil && terminal {
				o = og.Finish()
			}
			if o != nil {
				return safetyStop(o)
			}
		}
		var out []byte
		hasContent := false
		complete := false
		if native {
			out = ev.raw
			if len(rev.Response) > 0 {
				switch rev.Type {
				case "response.completed", "response.incomplete":
					complete = rev.Response[0] == '{'
					nativeUsage = responseUsage(rev.Response)
				}
			}
			hasContent = countResponsesEvent(cnt, &rev)
			if len(d) > 0 && d[0] == '{' {
				if nd, changed := editObject(d, x.cleanResponsesEvent); changed {
					out = sseFrame(ev.event, nd)
				}
			}
		} else if string(d) == "[DONE]" {
			bld.end(&out)
			complete = true
		} else if len(d) > 0 && d[0] == '{' {
			su.Feed(sev)
			hasContent = countChatChunk(cnt, d)
			out = bld.feedChunk(d)
			if og != nil && bytes.Contains(out, []byte(".done")) { // 换条目时会带出上一条的全文
				if o := og.Finish(); o != nil {
					return safetyStop(o)
				}
			}
		}
		if len(out) == 0 {
			continue
		}
		if first {
			commit()
			first = false
		}
		if hasContent && !m.ContentForwarded {
			m.ContentForwarded = true
			t := g.now().Sub(x.start).Milliseconds()
			m.TTFTMs = &t
		}
		if !write(out) {
			return nil
		}
		if complete {
			finish(http.StatusOK, "")
			return nil
		}
	}
}

// cleanResponsesEvent 清理直通事件：response 对象（created / in_progress / completed 等）与 item 对象删私有键、改 model。
func (x *exchange) cleanResponsesEvent(top map[string]json.RawMessage) bool {
	changed := false
	if raw, ok := top["response"]; ok {
		if nv, ch := editObject(raw, x.cleanResponseObj); ch {
			top["response"], changed = nv, true
		}
	}
	if raw, ok := top["item"]; ok {
		if nv, ch := editObject(raw, dropPrivate); ch {
			top["item"], changed = nv, true
		}
	}
	return changed
}

// responseUsage 取 response 对象里的 usage，规范化成 engine.Usage。
func responseUsage(raw json.RawMessage) *engine.Usage {
	var r struct {
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil
	}
	cb := rspUsageToChat(r.Usage)
	if cb == nil {
		return nil
	}
	if u, ok := engine.ReadBodyUsage(cb); ok {
		return &u
	}
	return nil
}

// countResponsesInput 是 /v1/responses 的输入侧平台计数：按转换后的 chat 请求数（直通也一样，内容相同）。
func (x *exchange) countResponsesInput(cnt *Counter) {
	countChatInput(cnt, x.rsp.chat)
}

// rspStateful 报告这次请求转不了（只能直通原生挂牌）：previous_response_id、conversation、prompt、
// item_reference、file_id 等引用的内容在上游，平台看不到，平台计数只是下限——输入侧记为没校准
// （不判输入侧偏差、不按平台计数改判，按上游用量计费），余额预检按 rspHoldInCount 兜底。
func (x *exchange) rspStateful() bool {
	return x.ct == enum.CallResponses && x.rsp != nil && x.rsp.convErr != nil
}

// rspStatefulMinIn 是转不了的请求在余额预检里至少按多少输入 token 预估：
// 上游会把历史对话等算进 input_tokens，按平台看到的那点内容预估会让低余额买家越过余额；取 32k 与模型上下文中较小者。
const rspStatefulMinIn = 32_768

// rspHoldInCount 是余额预检用的输入 token 数：一般就是平台计数；转不了的请求至少按 rspStatefulMinIn。
func (x *exchange) rspHoldInCount() int64 {
	if !x.rspStateful() {
		return x.inCount
	}
	floor := int64(rspStatefulMinIn)
	if x.model.ContextLength > 0 {
		floor = min(floor, x.model.ContextLength)
	}
	return max(x.inCount, floor)
}

// rspPricedToolPrefixes 是上游按次另收费的内置工具：费用记在卖家上游账户，平台账单里没有这一项，
// 买家用了卖家白付——一律 400 拒绝，不转发。客户端执行的工具（function、custom、local_shell、shell、apply_patch、mcp）照常。
var rspPricedToolPrefixes = []string{"web_search", "file_search", "code_interpreter", "image_generation", "computer_use"}

func rspPricedToolType(typ string) bool {
	for _, p := range rspPricedToolPrefixes {
		if strings.HasPrefix(typ, p) {
			return true
		}
	}
	return false
}

// rspPricedTool 查 tools[].type 与 tool_choice.type，碰到按次收费的内置工具返回 400。
func rspPricedTool(body map[string]json.RawMessage) *apiErr {
	var types []string
	if raw := body["tools"]; !isNull(raw) {
		var tools []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &tools) == nil {
			for _, t := range tools {
				types = append(types, t.Type)
			}
		}
	}
	if raw := body["tool_choice"]; !isNull(raw) {
		var tc struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &tc) == nil {
			types = append(types, tc.Type)
		}
	}
	for _, t := range types {
		if rspPricedToolType(t) {
			return newErr(httpx.CodeInvalidRequest, "平台暂不支持上游按次收费的内置工具 "+truncate(t, 40)+
				"（工具费用无法计入平台账单）：请去掉它，或改用 function 工具自行实现")
		}
	}
	return nil
}
