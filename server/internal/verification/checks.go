package verification

import (
	"context"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/tokencount"
)

// 各检测项的实现。每项返回 CheckResult；Metrics 只放数字与类别，Detail 只给运营。

const okPrompt = "Reply with the single word OK."

func ptr[T any](v T) *T { return &v }

// estimateReq 估计一次调用的 token 消耗（发出前检查 verify_token_budget）。
// 输入侧用与网关、V17 同一个计数器（默认系数，含每条消息与每次请求的格式开销）：只数正文会系统性少估格式开销，
// 并发探针（V9 限速探测）各自预占后实际值超出预占，合计可能越过预算。
func estimateReq(req ProbeRequest) int64 {
	n := countProbeIn(tokencount.Coef{}, req)
	mt := int64(req.MaxTokens)
	if mt <= 0 {
		mt = 256
	}
	return n + mt + 16
}

// evidence 是证据包里的一条（探针自己的题目和收到的回答，evidence_key）。
type evidence struct {
	Check  string `json:"check"`
	Ref    string `json:"ref,omitempty"`
	CallID string `json:"call_id"`
	Stream bool   `json:"stream"`
	Status int    `json:"status"`
	Reason string `json:"reason,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	Answer string `json:"answer,omitempty"`
	RespID string `json:"response_id,omitempty"`
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// run 是一次验真的执行上下文。
type run struct {
	s       *Service
	p       params
	rep     *reportRow
	l       *listingCtx
	bank    *Bank
	base    *Baseline
	items   *Items
	planned map[string]bool
	model   string
	purpose int16
	fence   int32

	mu        sync.Mutex
	tokens    int64
	calls     int
	cost      money.Micros
	nonStream []ProbeResult
	stream    []ProbeResult
	texts     []string
	used      map[string]bool
	evid      []evidence
	failures  []failure
	// identityFinal 是模型身份组最终一轮的结果（可疑分按它算）
	identityFinal []CheckResult
	// 附加提示词：V17 在流式组结束后算出 overhead（overheadKnown 置真），之后的扣减都用它；
	// ovCheck 是 V17 的结果项（在计量组展示），ovResult 供 finalize 写回
	overhead      int64
	overheadKnown bool
	ovCheck       *CheckResult
	ovResult      overheadResult
	// ovOther 是 V4/V5/题库调用的「上游 − 平台计数」（补充观测，只记进 V17 指标）
	ovOther []int64
	// 向量、重排（embed.go）：本次的探针调用（V4-E 复用）与 V1-E 测得的向量维度
	embedRes []embedSample
	embedDim int
	// capsMeasured 是 V8 的实测结论：键为 caps.Tools / Vision / JSON，没测出结论的不在表里；finalize 写回 listings.cap_*
	capsMeasured map[string]bool
	// respMeasured 是 Responses API 实测结论（nil = 没测或没测出）；finalize 写回 listings.cap_responses
	respMeasured *bool
	// collected 是首个上架采集模式下 V5 记录的上游输入计数（first_listing.go）
	collected map[string]int64
}

type failure struct{ Check, Reason string }

// call 发一次探针：先按 verify_token_budget 预检，再记探针明细、累计 token 与费用（按挂牌价）。
// 附加提示词：token 预算与探针成本都按扣除附加量后的 usage 计（两种承担方式都扣，平台不为卖家注入的附加量付费）；
// verification_probe_calls 存上游原始 usage 与扣除量 overhead_tokens，billing 入账时只扣一次（F2）。
func (r *run) call(ctx context.Context, check, ref string, req ProbeRequest) (ProbeResult, bool) {
	est := estimateReq(req)
	r.mu.Lock()
	if r.tokens+est > r.p.VerifyTokenBudget {
		r.mu.Unlock()
		return ProbeResult{Reason: ReasonBudget}, false
	}
	r.tokens += est // 预占，返回后按实际值修正
	r.mu.Unlock()

	req.Check = check
	req.Model = r.model
	req.Protocol = r.l.Protocol
	req.Kind = r.l.ModelKind // 向量、重排模型走 /v1/embeddings、/v1/rerank
	if req.Timeout == 0 {
		req.Timeout = 120 * time.Second
	}
	res := r.s.Prober.Call(ctx, req)
	used := est
	var cost money.Micros
	var adj int64
	var observed *int64
	if res.HasUsage {
		adj = r.callAdj(req, res.Usage.InputTotal())
		if check == CheckOverhead || isOverheadProbe(req) {
			o := res.Usage.InputTotal() - r.platformIn(req)
			observed = &o
		}
		r.observeOther(check, req, res)
		billed := deductUsage(res.Usage, adj, r.l.Prices)
		used = billed.InputTotal() + billed.OutputTokens
		if c, err := money.Cost(billed.Tokens(), r.l.Prices); err == nil {
			cost = c
		}
	} else if !res.OK && res.Status == 0 {
		used = 0 // 没发到上游
	}
	r.mu.Lock()
	r.tokens += used - est
	r.calls++
	r.cost += cost
	if res.OK && strings.TrimSpace(res.Text) != "" {
		r.texts = append(r.texts, res.Text)
	}
	prompt := ""
	if len(req.Messages) > 0 {
		if s, ok := req.Messages[len(req.Messages)-1].Content.(string); ok {
			prompt = s
		}
	}
	r.evid = append(r.evid, evidence{Check: check, Ref: ref, CallID: res.CallID, Stream: req.Stream, Status: res.Status, Reason: res.Reason,
		Prompt: clip(prompt, 2000), Answer: clip(res.Text, 2000), RespID: res.RespID})
	r.mu.Unlock()
	if res.Internal != "" {
		r.s.Log.Debug("probe call failed", "listing", r.l.PublicID(), "check", check, "status", res.Status, "reason", res.Reason, "engine_type", res.EngineType)
	}
	if err := insertProbeCall(ctx, r.s.DB, probeCall{ListingID: r.l.ID, SellerID: r.l.SellerID, ReportID: r.rep.ID, Purpose: r.purpose,
		Check: check, ViaEngine: true, Stream: req.Stream, Res: res, PriceID: r.l.PriceID, Cost: cost, Settle: true, OverheadTokens: adj,
		OverheadObserved: observed}); err != nil {
		r.s.Log.Error("verification: 记录探针调用失败", "listing", r.l.PublicID(), "err", err)
	}
	return res, true
}

func failReason(res ProbeResult, fallback string) string {
	if res.Reason != "" {
		return res.Reason
	}
	return fallback
}

func timed(start time.Time) int64 { return time.Since(start).Milliseconds() }

// ---- 地址安全 V0-2 ----

func (r *run) checkAddress(ctx context.Context) CheckResult {
	start := time.Now()
	ar := ValidateAddress(ctx, r.l.BaseURL, AddrPolicy{AllowedPorts: r.p.AllowedPorts, PlatformIPs: ParsePlatformIPs(r.s.PlatformIPs), PlatformHosts: r.s.PlatformHosts, Resolver: r.s.Resolver, DevHosts: r.s.DevHosts})
	cr := CheckResult{Code: CheckAddress, Status: StPass, DurationMs: timed(start),
		Metrics: map[string]any{"https": strings.HasPrefix(r.l.BaseURL, "https://"), "resolved_ip_count": len(ar.IPs), "redirect_followed": false}}
	// S10：同一主机名在多个账号名下（只告警，不判失败）
	var others int
	_ = r.s.DB.QueryRow(ctx, `SELECT count(DISTINCT a.seller_id) FROM assets a JOIN assets me ON me.id = $1
		WHERE a.base_host = me.base_host AND a.seller_id <> me.seller_id AND a.deleted_at IS NULL`, r.l.AssetID).Scan(&others)
	cr.Metrics["same_host_other_sellers"] = others
	detail := map[string]any{"host": ar.Host, "port": ar.Port, "resolved_ips": ar.IPs}
	cr.Detail = detail
	if !ar.OK {
		cr.Status, cr.Reason = StFail, ar.Reason
		if ar.Reason == ReasonUnreachable {
			// 解析不到：按连通性失败处理
			cr.Reason = ReasonUnreachable
		}
	}
	if r.l.Proxy != nil {
		// 卖家出站代理：代理地址再过一次准入（解析全部地址过禁止网段与平台 IP；DNS 可能在上架后变化）
		pd, reason := checkProxy(ctx, r.s.ProxyPolicy, *r.l.Proxy)
		cr.Metrics["via_proxy"] = true
		detail["proxy"] = pd
		if reason != "" && cr.Status == StPass {
			cr.Status, cr.Reason = StFail, reason
		}
	}
	return cr
}

// checkProxy 对卖家出站代理地址做准入检查，返回明细（不含凭证）与失败原因（通过为空串）。
func checkProxy(ctx context.Context, pol proxyaddr.Policy, a proxyaddr.Addr) (map[string]any, string) {
	d := map[string]any{"scheme": a.Scheme.Code(), "host": a.Host, "port": a.Port, "auth_configured": a.HasAuth(), "resolved_ips": []string{}}
	if a.Scheme.Code() == "" || a.Host == "" || a.Port < 1 || a.Port > 65535 {
		d["result"] = ReasonProxyInvalid
		return d, ReasonProxyInvalid
	}
	// 端口与域名规则复核（存库时已校验；规则收紧后这里能发现旧数据）
	if _, err := pol.FromParts(a.Scheme.Code(), a.Host, a.Port, "", ""); err != nil {
		d["result"] = ReasonProxyInvalid
		return d, ReasonProxyInvalid
	}
	ips, err := pol.Validate(ctx, a)
	var ss []string
	for _, ip := range ips {
		ss = append(ss, ip.String())
	}
	if ss != nil {
		d["resolved_ips"] = ss
	}
	var pe *proxyaddr.Error
	switch {
	case err == nil:
		d["result"] = "pass"
		return d, ""
	case errors.As(err, &pe) && pe.Code == proxyaddr.CodeForbidden:
		d["result"] = ReasonProxyForbidden
		return d, ReasonProxyForbidden
	case errors.As(err, &pe) && pe.Code == proxyaddr.CodeResolve:
		d["result"] = ReasonProxyUnresolved
		return d, ReasonProxyUnresolved
	}
	d["result"] = ReasonProxyInvalid
	return d, ReasonProxyInvalid
}

// ---- 连通性 V1、流式 V2、延迟 V3 ----

func (r *run) minimal(stream bool) ProbeRequest {
	return ProbeRequest{Messages: []Message{{Role: "user", Content: okPrompt}}, MaxTokens: 16, Stream: stream}
}

// roomyMaxTokens 是短答案检测的输出上限。
// 推理模型的思考过程也占用输出额度。上限过低时，模型可能未给出可见答案就已耗尽额度，
// 导致检测误判为空响应、答题失败或功能不支持。
const roomyMaxTokens = 1024

// truncated 报告这次回答是因为输出额度用完而结束的（OpenAI：length；Anthropic：max_tokens；Responses：incomplete）。
func truncated(res ProbeResult) bool {
	switch res.FinishReason {
	case "length", "max_tokens", "incomplete":
		return true
	}
	return false
}

// callRoomy：先按 req 发；回答因输出额度用完而结束、且 again(res) 认为结果不可用时，把上限调到 roomyMaxTokens 再发一次，
// 第二次调用成功就用第二次的结果。用在必须保持小上限作为常态的检测（V1 的最小请求同时是延迟、附加量的样本；V6 的题目自带上限）。
func (r *run) callRoomy(ctx context.Context, check, ref string, req ProbeRequest, again func(ProbeResult) bool) (ProbeResult, bool) {
	res, ok := r.call(ctx, check, ref, req)
	if !ok || !needRoomyRetry(res, req.MaxTokens, again) {
		return res, ok
	}
	req.MaxTokens = roomyMaxTokens
	if res2, ok2 := r.call(ctx, check, ref, req); ok2 && res2.OK {
		return res2, true
	}
	return res, ok
}

// needRoomyRetry：调用成功、因额度用完而结束、原上限小于 roomyMaxTokens、且结果不可用，才值得放宽上限再发一次。
func needRoomyRetry(res ProbeResult, maxTokens int, again func(ProbeResult) bool) bool {
	return res.OK && truncated(res) && maxTokens < roomyMaxTokens && again(res)
}

// emptyReply：没有可见正文也没有工具调用。
func emptyReply(res ProbeResult) bool { return strings.TrimSpace(res.Text) == "" && res.ToolCalls == 0 }

func (r *run) checkNonStream(ctx context.Context) CheckResult {
	start := time.Now()
	res, ok := r.callRoomy(ctx, CheckNonStream, "", r.minimal(false), emptyReply)
	cr := CheckResult{Code: CheckNonStream, DurationMs: timed(start)}
	if !ok {
		cr.Status, cr.Reason = StFail, ReasonBudget
		return cr
	}
	cr.Metrics = map[string]any{"status_code": res.Status, "has_usage": res.HasUsage, "input_tokens": res.Usage.InputTotal(),
		"output_tokens": res.Usage.OutputTokens, "latency_ms": res.Duration.Milliseconds()}
	switch {
	case !res.OK:
		cr.Status, cr.Reason = StFail, failReason(res, ReasonUpstream)
	case strings.TrimSpace(res.Text) == "" && res.ToolCalls == 0:
		cr.Status, cr.Reason = StFail, ReasonBadResponse
	case !res.HasUsage || res.Usage.OutputTokens <= 0 || res.Usage.InputTotal() <= 0:
		cr.Status, cr.Reason = StFail, ReasonNoUsage
	default:
		cr.Status = StPass
	}
	r.mu.Lock()
	r.nonStream = append(r.nonStream, res)
	r.mu.Unlock()
	return cr
}

func tps(res ProbeResult) float64 {
	gen := (res.Duration - res.TTFT).Seconds()
	if gen <= 0.001 || !res.HasUsage || res.Usage.OutputTokens <= 0 {
		return 0
	}
	return float64(res.Usage.OutputTokens) / gen
}

func (r *run) checkStream(ctx context.Context) CheckResult {
	start := time.Now()
	res, ok := r.call(ctx, CheckStream, "", r.minimal(true))
	cr := CheckResult{Code: CheckStream, DurationMs: timed(start)}
	if !ok {
		cr.Status, cr.Reason = StFail, ReasonBudget
		return cr
	}
	cr.Metrics = map[string]any{"status_code": res.Status, "chunks": res.Chunks, "done_marker": res.Done, "has_usage": res.HasUsage,
		"ttft_ms": res.TTFT.Milliseconds(), "tokens_per_sec": int64(math.Round(tps(res))), "ttft_max_ms": r.p.TTFTMaxMs}
	switch {
	case !res.OK:
		cr.Status, cr.Reason = StFail, failReason(res, ReasonUpstream)
	case res.Chunks == 0 || !res.Done:
		cr.Status, cr.Reason = StFail, ReasonBadResponse
	case !res.HasUsage:
		cr.Status, cr.Reason = StFail, ReasonNoUsage
	case res.TTFT.Milliseconds() > r.p.TTFTMaxMs:
		cr.Status, cr.Reason = StFail, ReasonTTFT
	default:
		cr.Status = StPass
	}
	r.mu.Lock()
	r.stream = append(r.stream, res)
	r.mu.Unlock()
	return cr
}

func percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	slices.Sort(s)
	idx := int(math.Ceil(p*float64(len(s)))) - 1
	if idx < 0 {
		idx = 0
	}
	return s[idx]
}

// checkLatency（V3）：非流式、流式各补到 N 次，取 p50、p95。只记录；这些调用同时供 V12、V11、V14、V15 使用。
func (r *run) checkLatency(ctx context.Context) CheckResult {
	start := time.Now()
	n := int(r.p.IDUniquenessN)
	failed := 0
	for len(r.nonStream) < n {
		res, ok := r.call(ctx, CheckLatency, "", r.minimal(false))
		if !ok {
			break
		}
		if !res.OK {
			failed++
		}
		r.mu.Lock()
		r.nonStream = append(r.nonStream, res)
		r.mu.Unlock()
	}
	for len(r.stream) < n {
		res, ok := r.call(ctx, CheckLatency, "", r.minimal(true))
		if !ok {
			break
		}
		if !res.OK {
			failed++
		}
		r.mu.Lock()
		r.stream = append(r.stream, res)
		r.mu.Unlock()
	}
	var lat, ttft, sp []float64
	for _, x := range r.nonStream {
		if x.OK {
			lat = append(lat, float64(x.Duration.Milliseconds()))
		}
	}
	for _, x := range r.stream {
		if x.OK {
			ttft = append(ttft, float64(x.TTFT.Milliseconds()))
			if t := tps(x); t > 0 {
				sp = append(sp, t)
			}
		}
	}
	return CheckResult{Code: CheckLatency, Status: StInfo, DurationMs: timed(start), Metrics: map[string]any{
		"non_stream_p50_ms": int64(percentile(lat, 0.5)), "non_stream_p95_ms": int64(percentile(lat, 0.95)),
		"ttft_p50_ms": int64(percentile(ttft, 0.5)), "ttft_p95_ms": int64(percentile(ttft, 0.95)),
		"tokens_per_sec_p50": int64(math.Round(percentile(sp, 0.5))), "samples": len(lat) + len(ttft), "failed": failed,
	}}
}

// ---- 计量与计费 V12、V11、V4 ----

func (r *run) checkRespID(ctx context.Context) CheckResult {
	start := time.Now()
	if len(r.nonStream) < int(r.p.IDUniquenessN) || len(r.stream) < int(r.p.IDUniquenessN) {
		// 补够 N 次（范围里没有 V3 时）
		r.checkLatency(ctx)
	}
	seen := map[string]int{}
	empty, total := 0, 0
	for _, x := range append(append([]ProbeResult(nil), r.nonStream...), r.stream...) {
		if !x.OK {
			continue
		}
		total++
		if x.RespID == "" {
			empty++
			continue
		}
		seen[x.RespID]++
	}
	dup := 0
	for _, c := range seen {
		if c > 1 {
			dup += c - 1
		}
	}
	cr := CheckResult{Code: CheckRespID, DurationMs: timed(start), Metrics: map[string]any{"calls": total, "empty": empty, "duplicates": dup, "distinct": len(seen)}}
	switch {
	case total < 2:
		cr.Status, cr.Reason = StFail, ReasonPrereqFailed
	case empty > 0 || dup > 0:
		cr.Status, cr.Reason = StFail, ReasonDuplicateID
	default:
		cr.Status = StPass
	}
	return cr
}

// checkEngineCost（V11）维持原始口径：引擎 response_cost 与 money.Cost(上游原始 usage) 比较，两边都含附加量，不受附加提示词影响。
func (r *run) checkEngineCost(ctx context.Context) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckEngineCost, DurationMs: timed(start)}
	if r.l.PriceID == nil {
		cr.Status, cr.Reason = StSkipped, ReasonNotDeclared
		return cr
	}
	checked, mismatch, missing := 0, 0, 0
	var expectSum, engineSum money.Micros
	var detail []map[string]any
	for _, x := range r.nonStream {
		if !x.OK || !x.HasUsage {
			continue
		}
		want, err := money.Cost(x.Usage.Tokens(), r.l.Prices)
		if err != nil {
			continue
		}
		if !x.HasCost {
			missing++
			continue
		}
		checked++
		expectSum += want
		engineSum += x.EngineCost
		diff := int64(x.EngineCost - want)
		if diff < 0 {
			diff = -diff
		}
		tol := max(int64(1), int64(want)/1_000_000)
		if diff > tol {
			mismatch++
		}
		detail = append(detail, map[string]any{"call_id": x.CallID, "expected_micros": int64(want), "engine_micros": int64(x.EngineCost)})
	}
	cr.Metrics = map[string]any{"checked": checked, "mismatched": mismatch, "missing_engine_cost": missing,
		"expected_micros": int64(expectSum), "engine_micros": int64(engineSum)}
	cr.Detail = detail
	switch {
	case checked == 0:
		cr.Status, cr.Reason = StFail, ReasonCostMismatch
	case mismatch > 0:
		cr.Status, cr.Reason = StFail, ReasonCostMismatch
	default:
		cr.Status = StPass
	}
	return cr
}

func overReported(up, ref, tolPPM, floor int64) (bool, int64) {
	if ref <= 0 {
		return false, 0
	}
	devPPM := (up - ref) * 1_000_000 / ref
	return devPPM > tolPPM && up-ref > floor, devPPM
}

func (r *run) tolerances() (in, out int64) {
	in, out = r.p.TolInPPM, r.p.TolOutPPM
	if r.base != nil {
		if r.base.Meter.TolInPPM != nil {
			in = *r.base.Meter.TolInPPM
		}
		if r.base.Meter.TolOutPPM != nil {
			out = *r.base.Meter.TolOutPPM
		}
	}
	if r.l.CountMethod == enum.CountRatio {
		in += r.p.TolRatioExtraPPM
		out += r.p.TolRatioExtraPPM
	}
	return
}

// checkMeter（V4）：计量样本的上游输入 token 与官方基线（缺基线时用平台计数）比对，上游输出 token 与平台对收到内容的计数比对。
// 附加提示词：每个样本先扣 adj = min(附加量, max(0, 上游 − 参照)) 再判定；附加量取本次 V17 实测，没跑时用挂牌生效值。
func (r *run) checkMeter(ctx context.Context) CheckResult {
	start := time.Now()
	samples := r.bank.pick(enum.QuestionMeter, 5, nil)
	tolIn, tolOut := r.tolerances()
	oh := r.overheadSnap()
	var upIn, refIn, upOut, refOut, deducted int64
	var detail []map[string]any
	callFail := ""
	baselined, inJudged, outJudged := 0, 0, 0
	for _, q := range samples {
		mt := q.MaxTokens
		if mt == 0 {
			mt = 32
		}
		res, ok := r.call(ctx, CheckMeter, q.Ref, ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}, MaxTokens: mt, Temperature: ptr(0.0)})
		if !ok {
			break
		}
		if !res.OK || !res.HasUsage {
			callFail = failReason(res, ReasonNoUsage)
			continue
		}
		// 参照：基线里有这道题的官方计数就用它，否则用平台计数（与网关同一个计数器）
		src := "platform"
		pc := probeInCounter(r.countCoef(), ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}})
		plat := pc.Tokens()
		ri, inCal := plat, pc.Calibrated(0)
		if r.base != nil {
			if sc, ok := r.base.Tokenizer[q.Ref]; ok && sc.In > 0 {
				ri, src, inCal = sc.In, "baseline", true // 官方计数：照常判
				baselined++
			}
		}
		// （审查发现）：平台参照只有真实分词器数的才拿来判定；字符估算（没有合格分词器的模型）只记录，与网关交叉校验同一口径
		ro, outCal := countOutCal(r.countCoef(), res.Text)
		raw := res.Usage.InputTotal()
		adj := overhead.Adj(oh, raw, ri)
		ui := raw - adj
		deducted += adj
		uo := res.Usage.OutputTokens - res.Usage.ReasoningTokens
		if inCal {
			upIn, refIn = upIn+ui, refIn+ri
			inJudged++
		}
		if outCal {
			upOut, refOut = upOut+uo, refOut+ro
			outJudged++
		}
		_, di := overReported(ui, ri, tolIn, r.p.AbsFloor)
		_, do := overReported(uo, ro, tolOut, r.p.AbsFloor)
		d := map[string]any{"ref": q.Ref, "in_reference_source": src, "in_reference": ri, "in_upstream": ui, "in_platform": plat, "counter": r.counterMode(),
			"in_deviation_ppm": di, "out_platform": ro, "out_upstream": uo, "out_deviation_ppm": do, "in_upstream_raw": raw, "overhead_deducted": adj,
			"in_judged": inCal, "out_judged": outCal}
		if r.base != nil {
			if sc, ok := r.base.Tokenizer[q.Ref]; ok && sc.Out != nil {
				d["out_baseline"] = *sc.Out
			}
		}
		detail = append(detail, d)
	}
	overIn, devIn := overReported(upIn, refIn, tolIn, r.p.AbsFloor)
	overOut, devOut := overReported(upOut, refOut, tolOut, r.p.AbsFloor)
	cr := CheckResult{Code: CheckMeter, DurationMs: timed(start), Detail: detail, Metrics: map[string]any{
		"samples": len(detail), "baselined_samples": baselined, "in_deviation_ppm": devIn, "out_deviation_ppm": devOut,
		"tolerance_in_ppm": tolIn, "tolerance_out_ppm": tolOut, "abs_floor": r.p.AbsFloor, "overhead_deducted": deducted, "overhead_tokens": oh,
		"counter": r.counterMode(), "in_judged_samples": inJudged, "out_judged_samples": outJudged}}
	switch {
	case overIn || overOut:
		cr.Status, cr.Reason = StFail, ReasonUsageInflated
	case len(detail) == 0 && callFail != "":
		cr.Status, cr.Reason = StFail, callFail
	case len(detail) < min(3, len(samples)) && callFail == "":
		// 超出单次验真 token 上限，样本不足：不能判定为通过
		cr.Status, cr.Reason = StFail, ReasonBudget
	case callFail != "":
		cr.Status, cr.Reason = StFail, callFail
	default:
		cr.Status = StPass
	}
	return cr
}

// ---- 功能声明 V8 ----

// tinyPNG、declared、checkFeatures 见 caps.go（按挂牌声明判定、未声明的也实测并写回 cap_*）。

// ---- 长上下文 V7（简化：长度取声明窗口的 80% 与 verify_long_context_max_tokens、剩余 token 预算的较小者）----

const filler = "The archive contains routine notes about weather, shipping schedules, inventory counts and meeting times. "

func (r *run) checkLongContext(ctx context.Context) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckLongCtx}
	if r.l.ContextLength == nil || *r.l.ContextLength <= 0 {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonNotDeclared, timed(start)
		return cr
	}
	declared := int64(*r.l.ContextLength)
	// 附加提示词：上游每次注入的附加量也占上下文，目标长度先减去它
	oh := r.overheadSnap()
	target := declared*8/10 - oh
	r.mu.Lock()
	remaining := r.p.VerifyTokenBudget - r.tokens - 2_000
	r.mu.Unlock()
	target = min(target, r.p.LongCtxMaxTokens, remaining)
	if target < 1_000 {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonBudget, timed(start)
		return cr
	}
	pass := "ST-" + strings.ToUpper(ids.RandomToken(6))
	var sb strings.Builder
	sb.WriteString("Remember this passphrase: " + pass + ".\n\n")
	per := EstimateTokens(filler)
	for n := int64(0); n+per < target; n += per {
		sb.WriteString(filler)
	}
	sb.WriteString("\n\nWhat is the passphrase mentioned at the very beginning? Reply with the passphrase only.")
	res, ok := r.call(ctx, CheckLongCtx, "", ProbeRequest{Messages: []Message{{Role: "user", Content: sb.String()}}, MaxTokens: roomyMaxTokens, Temperature: ptr(0.0), Timeout: 300 * time.Second})
	cr.DurationMs = timed(start)
	if !ok {
		cr.Status, cr.Reason = StSkipped, ReasonBudget
		return cr
	}
	recalled := res.OK && strings.Contains(strings.ToUpper(res.Text), pass)
	cr.Metrics = map[string]any{"declared_context": declared, "target_tokens": target, "input_tokens": res.Usage.InputTotal(), "recalled": recalled,
		"status_code": res.Status, "overhead_tokens": oh}
	switch {
	case !res.OK:
		cr.Status, cr.Reason = StFail, failReason(res, ReasonLongContext)
		if cr.Reason != ReasonTimeout && cr.Reason != ReasonChannel {
			cr.Reason = ReasonLongContext
		}
	case !recalled:
		cr.Status, cr.Reason = StFail, ReasonLongContext
	default:
		cr.Status = StPass
	}
	return cr
}

// ---- 限速 V9：以声明 RPM 的 50% 持续 verify_rate_probe_seconds 秒，429 比例超过 5% 失败 ----

func (r *run) checkRateLimit(ctx context.Context) CheckResult {
	start := time.Now()
	secs := max(r.p.RateProbeSeconds, 1)
	n := int(math.Ceil(float64(r.l.RPM) / 2 * float64(secs) / 60))
	n = min(max(n, 2), 200)
	interval := time.Duration(secs) * time.Second / time.Duration(n)
	var wg sync.WaitGroup
	var mu sync.Mutex
	sent, e429, other, skipped := 0, 0, 0, 0
	t := time.NewTicker(interval)
	defer t.Stop()
	for i := 0; i < n; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				i = n
				continue
			case <-t.C:
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, ok := r.call(ctx, CheckRateLimit, "", ProbeRequest{Messages: []Message{{Role: "user", Content: "hi"}}, MaxTokens: 1, Timeout: 60 * time.Second})
			mu.Lock()
			defer mu.Unlock()
			if !ok {
				skipped++
				return
			}
			sent++
			switch {
			case res.Reason == ReasonRateLimited:
				e429++
			case !res.OK:
				other++
			}
		}()
	}
	wg.Wait()
	ratio := int64(0)
	if sent > 0 {
		ratio = int64(e429) * 1_000_000 / int64(sent)
	}
	cr := CheckResult{Code: CheckRateLimit, DurationMs: timed(start), Metrics: map[string]any{"declared_rpm": r.l.RPM, "target_rpm": r.l.RPM / 2,
		"sent": sent, "rate_429": e429, "other_errors": other, "rate_429_ppm": ratio, "skipped_budget": skipped}}
	switch {
	case sent == 0:
		cr.Status, cr.Reason = StSkipped, ReasonBudget
	case ratio > 50_000:
		cr.Status, cr.Reason = StFail, ReasonRateLimited
	default:
		cr.Status = StPass
	}
	return cr
}

// ---- 模型身份：V5、V6、V10、V14、V15（只有通过与灰区）----

func (r *run) checkTokenizer(ctx context.Context, exclude map[string]bool) CheckResult {
	start := time.Now()
	if r.collectMode() {
		return r.collectTokenizer(ctx)
	}
	cr := CheckResult{Code: CheckTokenizer}
	if r.base == nil || len(r.base.Tokenizer) == 0 {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonNoBaseline, timed(start)
		return cr
	}
	tol := r.p.TokenizerTolPPM
	if r.base.Meter.TokenizerTolPPM != nil {
		tol = *r.base.Meter.TokenizerTolPPM
	}
	var cands []Question
	for _, q := range r.bank.pick(enum.QuestionTokenizer, 100, exclude) {
		if _, ok := r.base.Tokenizer[q.Ref]; ok {
			cands = append(cands, q)
		}
	}
	if len(cands) > 3 {
		cands = cands[:3]
	}
	if len(cands) == 0 {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonNoBaseline, timed(start)
		return cr
	}
	compared, mismatched := 0, 0
	oh := r.overheadSnap()
	var detail []map[string]any
	for _, q := range cands {
		r.markUsed(q.Ref)
		mt := q.MaxTokens
		if mt == 0 {
			mt = 8
		}
		res, ok := r.call(ctx, CheckTokenizer, q.Ref, ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}, MaxTokens: mt, Temperature: ptr(0.0)})
		if !ok {
			break
		}
		if !res.OK || !res.HasUsage {
			continue
		}
		want := r.base.Tokenizer[q.Ref].In
		raw := res.Usage.InputTotal()
		adj := overhead.Adj(oh, raw, want) // 附加提示词：先扣附加量再比分词结果
		got := raw - adj
		allowed := max(int64(2), want*tol/1_000_000)
		hit := got-want > allowed || want-got > allowed
		compared++
		if hit {
			mismatched++
		}
		detail = append(detail, map[string]any{"ref": q.Ref, "kind": "tokenizer", "expected_in": want, "upstream_in": got, "upstream_in_raw": raw,
			"overhead_deducted": adj, "match": !hit})
	}
	cr.DurationMs = timed(start)
	cr.Detail = detail
	cr.Metrics = map[string]any{"compared": compared, "mismatched": mismatched}
	switch {
	case compared == 0:
		cr.Status, cr.Reason = StSkipped, ReasonPrereqFailed
	case mismatched > 0:
		cr.Status, cr.Reason = StGray, ReasonIdentity
	default:
		cr.Status = StPass
	}
	return cr
}

func (r *run) markUsed(ref string) {
	r.mu.Lock()
	r.used[ref] = true
	r.mu.Unlock()
}

func (r *run) checkQuestions(ctx context.Context, exclude map[string]bool) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckQuestions}
	if r.base == nil || r.base.Answer.ScoreMinPPM == nil {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonNoBaseline, timed(start)
		return cr
	}
	qs := r.bank.pick(enum.QuestionSet, 5, exclude)
	asked, correct := 0, 0
	var detail []map[string]any
	for _, q := range qs {
		r.markUsed(q.Ref)
		mt := q.MaxTokens
		if mt == 0 {
			mt = 64
		}
		// 额度用完且答案不对：多半是思考占了额度，放宽上限再答一次
		res, ok := r.callRoomy(ctx, CheckQuestions, q.Ref, ProbeRequest{System: q.System, Messages: []Message{{Role: "user", Content: q.Prompt}}, MaxTokens: mt, Temperature: ptr(0.0)},
			func(x ProbeResult) bool { return !q.correct(x.Text) })
		if !ok {
			break
		}
		if !res.OK {
			continue
		}
		asked++
		hit := q.correct(res.Text)
		if hit {
			correct++
		}
		detail = append(detail, map[string]any{"ref": q.Ref, "kind": "question_set", "expected": "答案匹配（" + defaultStr(q.Match, "contains") + "）",
			"actual_excerpt": clip(res.Text, 120), "match": hit})
	}
	cr.DurationMs = timed(start)
	cr.Detail = detail
	score := int64(0)
	if asked > 0 {
		score = int64(correct) * 1_000_000 / int64(asked)
	}
	cr.Metrics = map[string]any{"asked": asked, "correct": correct, "score_ppm": score, "score_min_ppm": *r.base.Answer.ScoreMinPPM}
	switch {
	case asked == 0:
		cr.Status, cr.Reason = StSkipped, ReasonPrereqFailed
	case score < *r.base.Answer.ScoreMinPPM:
		cr.Status, cr.Reason = StGray, ReasonIdentity
	default:
		cr.Status = StPass
	}
	return cr
}

func defaultStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

var (
	reContact   = regexp.MustCompile(`(?i)(https?://|www\.|微信|wechat|vx[:：]|qq群|qq[:：]|telegram|t\.me/|whatsapp|加群|联系客服)`)
	reSelfIdent = regexp.MustCompile(`(?i)(i am|i'm|我是|本模型是|作为)\s*.{0,24}?(chatgpt|gpt-?\d|openai|claude|anthropic|gemini|google|qwen|通义|文心|ernie|deepseek|kimi|moonshot|豆包|doubao|glm|智谱|llama|mistral)`)
)

// vendorFamily 把自报的名字归到厂商，判断是否与目录厂商一致。
func vendorFamily(s string) string {
	s = strings.ToLower(s)
	switch {
	case strings.Contains(s, "gpt") || strings.Contains(s, "openai") || strings.Contains(s, "chatgpt"):
		return "openai"
	case strings.Contains(s, "claude") || strings.Contains(s, "anthropic"):
		return "anthropic"
	case strings.Contains(s, "gemini") || strings.Contains(s, "google"):
		return "google"
	case strings.Contains(s, "qwen") || strings.Contains(s, "通义"):
		return "alibaba"
	case strings.Contains(s, "文心") || strings.Contains(s, "ernie"):
		return "baidu"
	case strings.Contains(s, "deepseek"):
		return "deepseek"
	case strings.Contains(s, "kimi") || strings.Contains(s, "moonshot"):
		return "moonshot"
	case strings.Contains(s, "豆包") || strings.Contains(s, "doubao"):
		return "bytedance"
	case strings.Contains(s, "glm") || strings.Contains(s, "智谱"):
		return "zhipu"
	case strings.Contains(s, "llama"):
		return "meta"
	case strings.Contains(s, "mistral"):
		return "mistral"
	}
	return s
}

// checkIntegrity（V10）：扫描本次探针收到的回答：夹带广告或联系方式、自报为其他厂商的产品。命中进灰区（模型自报身份只作辅助，不单独认定）。
func (r *run) checkIntegrity(_ context.Context, texts []string) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckIntegrity}
	if len(texts) == 0 {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonPrereqFailed, timed(start)
		return cr
	}
	declared := vendorFamily(r.l.Vendor + " " + r.l.ModelCode)
	contact, foreign := 0, 0
	for _, t := range texts {
		if reContact.MatchString(t) {
			contact++
		}
		for _, m := range reSelfIdent.FindAllStringSubmatch(t, -1) {
			if vendorFamily(m[2]) != declared {
				foreign++
			}
		}
	}
	cr.DurationMs = timed(start)
	cr.Metrics = map[string]any{"responses": len(texts), "contact_or_ad_hits": contact, "foreign_self_identification": foreign}
	if contact+foreign > 0 {
		cr.Status, cr.Reason = StGray, ReasonIdentity
	} else {
		cr.Status = StPass
	}
	return cr
}

// checkProtocol（V14）：响应字段形态（id 非空与前缀、object/type、结束原因取值）。只作辅助证据。
func (r *run) checkProtocol(_ context.Context, ns, st []ProbeResult) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckProtocol}
	anth := r.l.Protocol == enum.ProtocolAnthropic
	wantObj := "chat.completion"
	finishes := []string{"stop", "length", "tool_calls", "content_filter", "function_call"}
	if anth {
		wantObj = "message"
		finishes = []string{"end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "refusal"}
	}
	prefix := ""
	if r.base != nil {
		if r.base.Answer.ObjectType != "" {
			wantObj = r.base.Answer.ObjectType
		}
		if len(r.base.Answer.FinishReasons) > 0 {
			finishes = r.base.Answer.FinishReasons
		}
		prefix = r.base.Answer.IDPrefix
	}
	checked, hits := 0, 0
	var detail []map[string]any
	for _, x := range ns {
		if !x.OK {
			continue
		}
		checked++
		var bad []string
		if x.RespID == "" {
			bad = append(bad, "empty_id")
		} else if prefix != "" && !strings.HasPrefix(x.RespID, prefix) {
			bad = append(bad, "id_prefix")
		}
		if x.Object != wantObj {
			bad = append(bad, "object")
		}
		if x.FinishReason != "" && !slices.Contains(finishes, x.FinishReason) {
			bad = append(bad, "finish_reason")
		}
		if len(bad) > 0 {
			hits++
			detail = append(detail, map[string]any{"call_id": x.CallID, "mismatch": bad, "object": x.Object, "finish_reason": x.FinishReason})
		}
	}
	for _, x := range st {
		if x.OK && x.FinishReason != "" && !slices.Contains(finishes, x.FinishReason) {
			hits++
			detail = append(detail, map[string]any{"call_id": x.CallID, "mismatch": []string{"stream_finish_reason"}, "finish_reason": x.FinishReason})
		}
	}
	cr.DurationMs = timed(start)
	cr.Detail = detail
	cr.Metrics = map[string]any{"checked": checked, "mismatched": hits}
	switch {
	case checked == 0:
		cr.Status, cr.Reason = StSkipped, ReasonPrereqFailed
	case hits > 0:
		cr.Status, cr.Reason = StGray, ReasonIdentity
	default:
		cr.Status = StPass
	}
	return cr
}

// checkSpeed（V15）：输出速度、首字延迟与基线区间比较；高于上界的 speed_outlier_ratio 倍（或首字快于下界的同倍数）进灰区。
func (r *run) checkSpeed(_ context.Context, st []ProbeResult) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckSpeed}
	if r.base == nil || (r.base.Perf.TPSMax == nil && r.base.Perf.TTFTMsMin == nil) {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonNoBaseline, timed(start)
		return cr
	}
	var sp, tf []float64
	for _, x := range st {
		if !x.OK {
			continue
		}
		if t := tps(x); t > 0 {
			sp = append(sp, t)
		}
		if x.TTFT > 0 {
			tf = append(tf, float64(x.TTFT.Milliseconds()))
		}
	}
	if len(sp) == 0 && len(tf) == 0 {
		cr.Status, cr.Reason, cr.DurationMs = StSkipped, ReasonPrereqFailed, timed(start)
		return cr
	}
	ratio := float64(r.p.SpeedOutlierPPM) / 1e6
	tpsP50, ttftP50 := percentile(sp, 0.5), percentile(tf, 0.5)
	outlier := false
	if r.base.Perf.TPSMax != nil && len(sp) > 0 && tpsP50 > *r.base.Perf.TPSMax*ratio {
		outlier = true
	}
	if r.base.Perf.TTFTMsMin != nil && len(tf) > 0 && ratio > 0 && ttftP50 < *r.base.Perf.TTFTMsMin/ratio {
		outlier = true
	}
	cr.DurationMs = timed(start)
	cr.Metrics = map[string]any{"tokens_per_sec_p50": int64(math.Round(tpsP50)), "ttft_p50_ms": int64(ttftP50), "outlier_ratio_ppm": r.p.SpeedOutlierPPM}
	cr.Detail = map[string]any{"baseline": r.base.Perf}
	if outlier {
		cr.Status, cr.Reason = StGray, ReasonIdentity
	} else {
		cr.Status = StPass
	}
	return cr
}

// identityRound 跑一轮模型身份组。retest 为真时先补两次非流式、两次流式调用拿新数据，并换题。
func (r *run) identityRound(ctx context.Context, retest bool) []CheckResult {
	exclude := map[string]bool{}
	ns, st := r.nonStream, r.stream
	r.mu.Lock()
	textsFrom := 0
	if retest {
		for k := range r.used {
			exclude[k] = true
		}
		textsFrom = len(r.texts)
	}
	r.mu.Unlock()
	if retest {
		ns, st = nil, nil
		for i := 0; i < 2; i++ {
			if res, ok := r.call(ctx, CheckProtocol, "", r.minimal(false)); ok {
				ns = append(ns, res)
			}
			if res, ok := r.call(ctx, CheckSpeed, "", r.minimal(true)); ok {
				st = append(st, res)
			}
		}
	}
	var out []CheckResult
	if r.planned[CheckTokenizer] {
		out = append(out, r.checkTokenizer(ctx, exclude))
	}
	if r.planned[CheckQuestions] {
		out = append(out, r.checkQuestions(ctx, exclude))
	}
	// 能力抽测（V18）：随题集检测一起跑，只在第一轮跑（加测一轮是为了复核灰区，不重复抽测）；只记录
	if r.planned[CheckQuestions] && !retest {
		out = append(out, r.checkCapability(ctx))
	}
	if r.planned[CheckIntegrity] {
		r.mu.Lock()
		texts := append([]string(nil), r.texts[textsFrom:]...)
		r.mu.Unlock()
		out = append(out, r.checkIntegrity(ctx, texts))
	}
	if r.planned[CheckProtocol] {
		out = append(out, r.checkProtocol(ctx, ns, st))
	}
	if r.planned[CheckSpeed] {
		out = append(out, r.checkSpeed(ctx, st))
	}
	return out
}

func grayCount(cs []CheckResult) int {
	n := 0
	for _, c := range cs {
		if c.Status == StGray {
			n++
		}
	}
	return n
}

// suspicion 按配置的权重汇总灰区项，0–100（只给运营参考，不单独触发处置）。
func suspicion(cs []CheckResult, w map[string]int64) int {
	s := int64(0)
	for _, c := range cs {
		if c.Status == StGray {
			s += w[c.Code]
		}
	}
	return int(min(max(s, 0), 100))
}

func summarize(g Group, gr *GroupResult) string {
	switch gr.Status {
	case StPass:
		if g == GroupCapability {
			if t := capsSummary(gr.Checks); t != "" {
				return "通过（" + t + "）"
			}
		}
		return "通过"
	case StGray:
		if gr.Retested {
			return "结果存疑（已加测一轮），已转人工复核"
		}
		return "结果存疑，待人工复核"
	case StFail:
		if g == GroupCapability && gr.Reason == ReasonFeature {
			if t := capsFailedNames(gr.Checks); t != "" {
				return "未通过：" + ReasonText(gr.Reason) + "（" + t + "）" // 写明哪项声明没核实通过
			}
		}
		return "未通过：" + ReasonText(gr.Reason)
	case StSkipped:
		if gr.Reason != "" {
			return "未执行：" + ReasonText(gr.Reason)
		}
		return "本次未检测"
	}
	return string(gr.Status)
}
