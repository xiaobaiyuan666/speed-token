package verification

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/caps"
	"speedtoken/server/internal/platform/enum"
)

// ---- 功能声明 V8（挂牌能力声明与核实）----
//
// 每次跑 V8 都实测三项能力：工具调用（返回函数调用且参数是合法 JSON）、图片输入（内联 base64 小图能被描述）、
// JSON 模式（response_format json_object 返回可解析的 JSON）。判定：
//   - 卖家在挂牌上声明了（declared_*），或目录模型声明了（models_catalog.capabilities）的能力实测不通过
//     → 本项失败，原因「声明支持的功能实际不可用」，卖家须修好上游或取消声明后重新验真；
//   - 未声明的能力实测不通过只记录（cap_* = 3），不判失败；
//   - 没有任何声明时本项只记录（info），功能声明组显示通过。
// 不论是否声明，实测结论都写回 listings.cap_*（2 支持 / 3 不支持）与 caps_verified_at，供网关按能力路由（R1 组）与报价、可信报告展示。
// V8 只在全量范围里（上架验真、全量复验、自动重测、手动重新验真），即「上架验真与定期复测」。

// tinyPNG 是 8×8 的红色 PNG（图片输入测试）。
const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAgAAAAICAIAAABLbSncAAAAEklEQVR4nGP4z8CAFWEXHbQSACj/P8Fu7N9hAAAAAElFTkSuQmCC"

// catalogCapKeys 是目录 capabilities JSON 里对应三项能力的键（任一为真即视为声明）。
var catalogCapKeys = map[string][]string{
	caps.Tools:  {"tools", "tool_calls", "function_calling"},
	caps.JSON:   {"json", "json_output", "json_mode"},
	caps.Vision: {"vision", "image_input"},
}

// declared 判断某项能力是否被声明：挂牌声明或目录声明。
func (r *run) declared(name string) bool {
	switch name {
	case caps.Tools:
		if r.l.Caps.DeclTools {
			return true
		}
	case caps.Vision:
		if r.l.Caps.DeclVision {
			return true
		}
	case caps.JSON:
		if r.l.Caps.DeclJSON {
			return true
		}
	}
	for _, k := range catalogCapKeys[name] {
		if r.l.Capabilities[k] {
			return true
		}
	}
	return false
}

// refusalHints 是「看不到图片」类回答的特征（模型忽略了图片时常见），命中视为不支持图片输入。
var refusalHints = []string{"can't see", "cannot see", "unable to see", "unable to view", "cannot view", "no image", "not able to see",
	"don't see any image", "无法查看", "看不到", "无法识别图片", "不支持图片"}

// probeTools 发一次强制工具调用，返回 (结论, 失败原因)；结论 nil = 没测出（预算、通道）。
func (r *run) probeTools(ctx context.Context) (*bool, string) {
	anth := r.l.Protocol == enum.ProtocolAnthropic
	var tools json.RawMessage
	var choice any
	if anth {
		tools = json.RawMessage(`[{"name":"get_weather","description":"Get the current weather for a city","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]`)
		choice = map[string]any{"type": "tool", "name": "get_weather"}
	} else {
		tools = json.RawMessage(`[{"type":"function","function":{"name":"get_weather","description":"Get the current weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]`)
		choice = map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}
	}
	msgs := []Message{{Role: "user", Content: "What is the weather in Paris? Use the tool."}}
	res, ok := r.call(ctx, CheckFeatures, "tools", ProbeRequest{Messages: msgs, MaxTokens: roomyMaxTokens, Tools: tools, ToolChoice: choice})
	// Claude 5 系列不支持强制 tool_choice（400「does not support forced tool_choice; use auto or none」），
	// 但 auto 下照常调用工具。强制方式被 400 / 422 拒绝时改用 auto 再试一次，按是否真的调用了工具判断。
	if ok && !res.OK && forcedChoiceRejected(res) {
		auto := any("auto")
		if anth {
			auto = map[string]any{"type": "auto"}
		}
		res, ok = r.call(ctx, CheckFeatures, "tools", ProbeRequest{Messages: msgs, MaxTokens: roomyMaxTokens, Tools: tools, ToolChoice: auto})
	}
	return judgeTools(res, ok)
}

// forcedChoiceRejected 报告强制工具调用被上游当作参数错误拒绝（400 / 422），这时值得改用 auto 再试。
func forcedChoiceRejected(res ProbeResult) bool {
	return res.Status == 400 || res.Status == 422
}

// judgeTools：有一次工具调用的参数是合法 JSON 对象且含必填字段 city 即支持。
func judgeTools(res ProbeResult, sent bool) (*bool, string) {
	if !sent {
		return nil, ReasonBudget
	}
	if !res.OK {
		return capFail(res)
	}
	for _, a := range res.ToolArgs {
		var m map[string]any
		if json.Unmarshal([]byte(a), &m) == nil && m["city"] != nil {
			return ptr(true), ""
		}
	}
	return ptr(false), ReasonFeature
}

// probeJSON 用 response_format json_object（Anthropic 协议没有该参数，只靠提示词）要求只输出 JSON。
func (r *run) probeJSON(ctx context.Context) (*bool, string) {
	req := ProbeRequest{Messages: []Message{{Role: "user", Content: `Return a JSON object with exactly one key "ok" whose value is true. Output JSON only.`}}, MaxTokens: roomyMaxTokens}
	if r.l.Protocol != enum.ProtocolAnthropic {
		req.ResponseFormat = map[string]any{"type": "json_object"}
	}
	res, ok := r.call(ctx, CheckFeatures, "json", req)
	return judgeJSON(res, ok)
}

// judgeJSON：回答（去掉 ```json 围栏后）能解析成 JSON 对象即支持。
func judgeJSON(res ProbeResult, sent bool) (*bool, string) {
	if !sent {
		return nil, ReasonBudget
	}
	if !res.OK {
		return capFail(res)
	}
	t := strings.TrimSpace(res.Text)
	t = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(t, "```json"), "```"), "```")
	var m map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(t)), &m) == nil {
		return ptr(true), ""
	}
	return ptr(false), ReasonFeature
}

// probeVision 发一张内联 base64 小图（8×8 红色 PNG），要求描述颜色。
func (r *run) probeVision(ctx context.Context) (*bool, string) {
	var content any
	if r.l.Protocol == enum.ProtocolAnthropic {
		content = []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": tinyPNG}},
			map[string]any{"type": "text", "text": "What color is this image? Answer in one word."}}
	} else {
		content = []any{map[string]any{"type": "text", "text": "What color is this image? Answer in one word."},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + tinyPNG}}}
	}
	res, ok := r.call(ctx, CheckFeatures, "vision", ProbeRequest{Messages: []Message{{Role: "user", Content: content}}, MaxTokens: roomyMaxTokens})
	return judgeVision(res, ok)
}

// judgeVision：请求成功、回答非空且不是「看不到图片」类回答即支持。
func judgeVision(res ProbeResult, sent bool) (*bool, string) {
	if !sent {
		return nil, ReasonBudget
	}
	if !res.OK {
		return capFail(res)
	}
	t := strings.ToLower(strings.TrimSpace(res.Text))
	if t == "" {
		return ptr(false), ReasonFeature
	}
	for _, h := range refusalHints {
		if strings.Contains(t, h) {
			return ptr(false), ReasonFeature
		}
	}
	return ptr(true), ""
}

// capFail 把失败的探针归类：平台通道不可用、超时、上游 5xx、429 这类与能力无关的原因不下结论（nil），
// 其余（4xx 参数不支持、响应结构不符）视为不支持。
func capFail(res ProbeResult) (*bool, string) {
	reason := failReason(res, ReasonFeature)
	switch reason {
	case ReasonChannel, ReasonTimeout, ReasonUpstream, ReasonRateLimited, ReasonUnreachable, ReasonBudget, ReasonAuth, ReasonPayment,
		ReasonProxyAuth, ReasonProxyUnreachable, ReasonProxyRefused:
		return nil, reason
	}
	return ptr(false), ReasonFeature
}

// capResult 是一项能力的实测结果（metrics 里的取值）。
func capResult(v *bool) string {
	switch {
	case v == nil:
		return "unknown"
	case *v:
		return "pass"
	}
	return "fail"
}

func (r *run) checkFeatures(ctx context.Context) CheckResult {
	start := time.Now()
	probes := []struct {
		name string
		run  func(context.Context) (*bool, string)
	}{{caps.Tools, r.probeTools}, {caps.JSON, r.probeJSON}, {caps.Vision, r.probeVision}}
	cr := CheckResult{Code: CheckFeatures}
	metrics := map[string]any{}
	declared := []string{}
	failedDeclared := []string{}
	failedReason := ""
	measured := map[string]bool{}
	for _, p := range probes {
		if ctx.Err() != nil {
			break
		}
		decl := r.declared(p.name)
		if decl {
			declared = append(declared, p.name)
		}
		v, reason := p.run(ctx)
		metrics[p.name] = capResult(v)
		if v != nil {
			measured[p.name] = *v
		}
		if v != nil && *v {
			continue
		}
		if reason == ReasonChannel && failedReason == "" {
			failedReason = ReasonChannel // 平台侧原因：不论声明与否都按通道不可用处理（报告记出错，不出结论）
		}
		if !decl {
			continue // 未声明的能力不支持只记录，不判失败
		}
		failedDeclared = append(failedDeclared, p.name)
		if failedReason == "" {
			failedReason = ReasonFeature
			if v == nil {
				failedReason = reason // 预算不足等：说明没测成，不说成不支持
			}
		}
	}
	// Responses API 只记录、不判失败（卖家没有这一项声明）；平台侧没测成也不影响本组结论
	var resp *bool
	if ctx.Err() == nil {
		if v, _ := r.probeResponses(ctx); v != nil {
			resp = v
			metrics[capResponses] = capResult(v)
		}
	}
	metrics["declared"] = declared
	if len(failedDeclared) > 0 {
		metrics["failed_declared"] = failedDeclared
	}
	r.mu.Lock()
	r.capsMeasured = measured
	r.respMeasured = resp
	r.mu.Unlock()
	cr.Metrics = metrics
	cr.DurationMs = timed(start)
	switch {
	case failedReason != "":
		cr.Status, cr.Reason = StFail, failedReason
	case len(declared) == 0:
		cr.Status = StInfo // 没有声明：只记录实测结论
	default:
		cr.Status = StPass
	}
	return cr
}

// writeCaps 把 V8 实测结论写回挂牌（finalize 的事务里）：待生效变更（M3）的验真只在通过时写（不通过时生效的仍是旧配置）。
// 返回是否有取值变化（变化时由调用方即时重算行情，报价表的能力标记随之更新）。
func (s *Service) writeCaps(ctx context.Context, tx pgx.Tx, r *run, verdict int16) (bool, error) {
	r.mu.Lock()
	m, resp := r.capsMeasured, r.respMeasured
	r.mu.Unlock()
	if r.l.Pending && verdict != enum.VerdictPass {
		return false, nil
	}
	respChanged, err := writeCapResponses(ctx, tx, r.l.ID, resp)
	if err != nil || len(m) == 0 {
		return respChanged, err
	}
	get := func(name string) *bool {
		if v, ok := m[name]; ok {
			return &v
		}
		return nil
	}
	cur := r.l.Caps
	t, v, j := caps.OnVerify(cur.Tools, get(caps.Tools)), caps.OnVerify(cur.Vision, get(caps.Vision)), caps.OnVerify(cur.JSON, get(caps.JSON))
	if _, err := tx.Exec(ctx, `UPDATE listings SET cap_tools = $2, cap_vision = $3, cap_json = $4, caps_verified_at = now() WHERE id = $1`,
		r.l.ID, t, v, j); err != nil {
		return false, err
	}
	return respChanged || t != cur.Tools || v != cur.Vision || j != cur.JSON, nil
}

// capResponses 是 V8 指标里 Responses API 实测结论的键。
const capResponses = "responses"

// writeCapResponses 写回 Responses API 实测结论，返回取值是否变化。v 为 nil（没测或没测出）时不动。
func writeCapResponses(ctx context.Context, tx pgx.Tx, listingID int64, v *bool) (bool, error) {
	if v == nil {
		return false, nil
	}
	val := caps.OnVerify(caps.None, v)
	var changed bool
	err := tx.QueryRow(ctx, `WITH o AS (SELECT cap_responses FROM listings WHERE id = $1)
		UPDATE listings l SET cap_responses = $2, cap_responses_at = now() FROM o WHERE l.id = $1
		RETURNING o.cap_responses <> $2`, listingID, val).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return changed, err
}

// capNames 是三项能力的中文名。
var capNames = map[string]string{caps.Tools: "工具调用", caps.Vision: "图片输入", caps.JSON: "JSON 模式"}

// capsSummary 是功能声明组通过时的摘要：逐项写实测结论，如「实测：工具调用支持、图片输入不支持、JSON 模式支持」。
func capsSummary(cs []CheckResult) string {
	for _, c := range cs {
		if c.Code != CheckFeatures || c.Metrics == nil {
			continue
		}
		var parts []string
		for _, n := range caps.Names {
			switch c.Metrics[n] {
			case "pass":
				parts = append(parts, capNames[n]+"支持")
			case "fail":
				parts = append(parts, capNames[n]+"不支持")
			}
		}
		switch c.Metrics[capResponses] {
		case "pass":
			parts = append(parts, "原生 Responses API 支持")
		case "fail":
			parts = append(parts, "原生 Responses API 不支持")
		}
		if len(parts) > 0 {
			return "实测：" + strings.Join(parts, "、")
		}
	}
	return ""
}

// capsFailedNames 是声明了却核实不通过的能力（中文名，顿号分隔）。
func capsFailedNames(cs []CheckResult) string {
	for _, c := range cs {
		if c.Code != CheckFeatures || c.Metrics == nil {
			continue
		}
		var names []string
		switch v := c.Metrics["failed_declared"].(type) {
		case []string:
			names = v
		case []any: // 从报告 JSON 读回时
			for _, x := range v {
				if s, ok := x.(string); ok {
					names = append(names, s)
				}
			}
		}
		parts := make([]string, 0, len(names))
		for _, n := range names {
			parts = append(parts, capNames[n])
		}
		return strings.Join(parts, "、")
	}
	return ""
}
