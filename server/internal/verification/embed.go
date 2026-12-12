package verification

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/tokencount"
)

// 向量与重排模型的验真。
//
// 这两类模型没有对话、流式、工具、长上下文、题库与分词指纹，验真只做三件事（对话专用的检测项一律不跑）：
//
//	V0-2  地址安全（与对话模型相同）
//	V1-E  连通与响应结构：embeddings 返回 data[].embedding（浮点数组或 base64），维度 > 0 且全是有限数；
//	      rerank 返回 results[]，index 在 documents 范围内且不重复，relevance_score 是有限数
//	V1-D  一致性：embeddings 一批 3 条不同长度的输入，向量维度全部相同且等于 V1-E 的维度、不同输入的向量不完全相同；
//	      rerank 4 篇文档带 top_n = 2，结果不超过 2 条（记录与 query 完全相同的文档是否排第一，只记不判）
//	V4-E  计量：每次调用都返回输入用量（> 0）；上游输入 token 不高于平台计数超过容差（与 V4 同一个容差与计数系数）
//
// 范围：上架 / 全量 / 快速 / 改上游模型名都跑上面全部；指纹抽检只跑 V1-E、V1-D；计量抽检跑 V1-E、V4-E；官方直连分词抽样只跑 V1-E。
// 探活、自测也按类型调 /v1/embeddings、/v1/rerank（EngineProber.Call 按 ProbeRequest.Kind 分流）。

const (
	CheckEmbedShape = "V1-E" // 向量 / 重排：连通与响应结构
	CheckEmbedDims  = "V1-D" // 向量维度一致 / 重排结果一致
	CheckEmbedMeter = "V4-E" // 向量 / 重排：usage 与计量
)

func init() {
	checkGroup[CheckEmbedShape] = GroupConnect
	checkGroup[CheckEmbedDims] = GroupConnect
	checkGroup[CheckEmbedMeter] = GroupMetering
}

// embedKind 表示目录模型是向量或重排（走本文件的检测项）。
func embedKind(kind int16) bool { return kind == enum.ModelEmbedding || kind == enum.ModelRerank }

// embedScopeChecks 是向量、重排模型各范围要跑的检测项。
func embedScopeChecks(s Scope) []string {
	switch s {
	case ScopeFull, ScopeQuick, ScopeQuickIdentity:
		return []string{CheckAddress, CheckEmbedShape, CheckEmbedDims, CheckEmbedMeter}
	case ScopeIdentity:
		return []string{CheckEmbedShape, CheckEmbedDims}
	case ScopeMeter:
		return []string{CheckEmbedShape, CheckEmbedMeter}
	default:
		return []string{CheckEmbedShape}
	}
}

// 探针用的固定文本（不含任何业务数据）。
var (
	embedProbeTexts = []string{
		"SpeedToken verification: embedding connectivity probe.",
		"短文本",
		"SpeedToken 验真：向量维度一致性检测。The quick brown fox jumps over the lazy dog, then rests under the old oak tree by the river.",
	}
	rerankQuery = "What is the capital of France?"
	rerankDocs  = []string{
		"Paris is the capital and most populous city of France.",
		"The Great Wall of China is thousands of kilometres long.",
		"Photosynthesis converts light energy into chemical energy.",
		"What is the capital of France?",
	}
)

// embedRequest 组装向量 / 重排探针。Messages 只放一条拼好的文本，供证据包与 token 预算预估使用（不会发出去）。
func embedRequest(kind int16, inputs []string, query string, docs []string, topN int) ProbeRequest {
	req := ProbeRequest{Kind: kind, Input: inputs, Query: query, Documents: docs, TopN: topN}
	text := strings.Join(inputs, "\n")
	if kind == enum.ModelRerank {
		text = query + "\n" + strings.Join(docs, "\n")
	}
	req.Messages = []Message{{Role: "user", Content: text}}
	return req
}

// ---- 探针调用：/v1/embeddings、/v1/rerank ----

// callEmbed 是 EngineProber.Call 对向量、重排模型的实现。res 已带 CallID。
func (p *EngineProber) callEmbed(ctx context.Context, req ProbeRequest, res ProbeResult) ProbeResult {
	body, path := embedBody(req)
	return p.postJSON(ctx, req, res, path, body, func(raw []byte, res *ProbeResult) { parseEmbedBody(raw, req, res) })
}

// postJSON 非流式发一次探针（向量、重排、Responses 共用）：连接与超时、非 2xx 的归类与 chat 同一口径，2xx 的正文交给 parse。
func (p *EngineProber) postJSON(ctx context.Context, req ProbeRequest, res ProbeResult, path string, body any, parse func([]byte, *ProbeResult)) ProbeResult {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, _ := json.Marshal(body)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Base+path, bytes.NewReader(b))
	if err != nil {
		res.Reason, res.Internal = ReasonChannel, err.Error()
		return res
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", "Bearer "+p.Key)
	hr.Header.Set(engine.HeaderCallID, res.CallID)
	start := time.Now()
	resp, err := p.Client.Do(hr)
	if err != nil {
		res.Duration = time.Since(start)
		res.Internal = err.Error()
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			res.Reason = ReasonTimeout
		} else {
			res.Reason = ReasonChannel
		}
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		res.Duration = time.Since(start)
		ae := engine.ParseError(resp.StatusCode, raw)
		res.EngineType, res.Internal = ae.Type, ae.Message
		res.Reason = classify(resp.StatusCode, ae.Type, ae.Message)
		return res
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody))
	res.Duration = time.Since(start)
	res.TTFT = res.Duration
	if err != nil {
		res.Reason, res.Internal = ReasonTimeout, err.Error()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Reason = ReasonUpstream
		}
		return res
	}
	parse(raw, &res)
	return res
}

// embedBody 是探针请求体与路径。Input 为空时（探活、自测传的是 Messages）取最后一条消息的文本。
func embedBody(req ProbeRequest) (map[string]any, string) {
	text := ""
	if n := len(req.Messages); n > 0 {
		if s, ok := req.Messages[n-1].Content.(string); ok {
			text = s
		}
	}
	if strings.TrimSpace(text) == "" {
		text = embedProbeTexts[0]
	}
	if req.Kind == enum.ModelRerank {
		q, docs := req.Query, req.Documents
		if q == "" {
			q = text
		}
		if len(docs) == 0 {
			docs = rerankDocs[:3]
		}
		body := map[string]any{"model": req.Model, "query": q, "documents": docs}
		if req.TopN > 0 {
			body["top_n"] = req.TopN
		}
		return body, "/v1/rerank"
	}
	in := req.Input
	if len(in) == 0 {
		in = []string{text}
	}
	return map[string]any{"model": req.Model, "input": in}, "/v1/embeddings"
}

// parseEmbedBody 解析向量 / 重排响应：结构不符记 bad_response（OK 仍为 false）；用量与网关同一个读取口径（engine.ReadEmbedUsage）。
func parseEmbedBody(raw []byte, req ProbeRequest, res *ProbeResult) {
	res.Usage, res.HasUsage = engine.ReadEmbedUsage(raw)
	if req.Kind == enum.ModelRerank {
		var r struct {
			ID      string `json:"id"`
			Results []struct {
				Index *int     `json:"index"`
				Score *float64 `json:"relevance_score"`
			} `json:"results"`
		}
		if json.Unmarshal(raw, &r) != nil || r.Results == nil {
			res.Reason = ReasonBadResponse
			return
		}
		res.RespID = r.ID
		for _, x := range r.Results {
			if x.Index == nil || x.Score == nil {
				res.Reason = ReasonBadResponse
				return
			}
			res.RankIndex = append(res.RankIndex, *x.Index)
			res.RankScore = append(res.RankScore, *x.Score)
		}
		res.OK = true
		return
	}
	var e struct {
		Object string `json:"object"`
		Model  string `json:"model"`
		Data   []struct {
			Index     *int            `json:"index"`
			Embedding json.RawMessage `json:"embedding"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Data == nil {
		res.Reason = ReasonBadResponse
		return
	}
	res.Object, res.ModelField = e.Object, e.Model
	for _, d := range e.Data {
		v, ok := decodeVector(d.Embedding)
		if !ok {
			res.Reason = ReasonBadResponse
			return
		}
		res.Vectors = append(res.Vectors, v)
	}
	res.OK = true
}

// decodeVector 解码一条向量：浮点数组，或 base64 编码的 float32 小端字节（encoding_format = base64）。
func decodeVector(raw json.RawMessage) ([]float64, bool) {
	var f []float64
	if json.Unmarshal(raw, &f) == nil {
		return f, true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b)%4 != 0 {
		return nil, false
	}
	out := make([]float64, len(b)/4)
	for i := range out {
		out[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:])))
	}
	return out, true
}

// ---- 检测项 ----

// vectorsOK：每条向量维度 > 0、全是有限数、不是全 0；返回统一维度（不一致时返回 -1）。
func vectorsOK(vs [][]float64) (dim int, finite bool) {
	dim, finite = 0, true
	for i, v := range vs {
		if i == 0 {
			dim = len(v)
		} else if len(v) != dim {
			dim = -1
		}
		nonZero := false
		for _, x := range v {
			if math.IsNaN(x) || math.IsInf(x, 0) {
				finite = false
			}
			if x != 0 {
				nonZero = true
			}
		}
		if len(v) == 0 || !nonZero {
			finite = false
		}
	}
	return dim, finite
}

// rerankOK：index 在 [0, n) 内且不重复、分数是有限数、条数不超过 limit（limit ≤ 0 时不超过 n）。
func rerankOK(idx []int, score []float64, n, limit int) bool {
	if limit <= 0 || limit > n {
		limit = n
	}
	if len(idx) == 0 || len(idx) > limit || len(idx) != len(score) {
		return false
	}
	seen := map[int]bool{}
	for i, x := range idx {
		if x < 0 || x >= n || seen[x] || math.IsNaN(score[i]) || math.IsInf(score[i], 0) {
			return false
		}
		seen[x] = true
	}
	return true
}

func (r *run) embedCall(ctx context.Context, check string, req ProbeRequest) (ProbeResult, bool) {
	req.Check = check
	res, ok := r.call(ctx, check, "", req)
	if ok {
		r.mu.Lock()
		r.embedRes = append(r.embedRes, embedSample{req: req, res: res})
		r.mu.Unlock()
	}
	return res, ok
}

// checkEmbedShape（V1-E）：连通与响应结构。
func (r *run) checkEmbedShape(ctx context.Context) CheckResult {
	start := time.Now()
	kind := r.l.ModelKind
	req := embedRequest(kind, embedProbeTexts[:1], "", nil, 0)
	if kind == enum.ModelRerank {
		req = embedRequest(kind, nil, rerankQuery, rerankDocs[:3], 0)
	}
	res, ok := r.embedCall(ctx, CheckEmbedShape, req)
	cr := CheckResult{Code: CheckEmbedShape, DurationMs: timed(start)}
	if !ok {
		cr.Status, cr.Reason = StFail, ReasonBudget
		return cr
	}
	cr.Metrics = map[string]any{"status_code": res.Status, "has_usage": res.HasUsage, "input_tokens": res.Usage.InputTotal(),
		"latency_ms": res.Duration.Milliseconds(), "kind": enum.ModelKind(kind).Code()}
	if !res.OK {
		cr.Status, cr.Reason = StFail, failReason(res, ReasonUpstream)
		return cr
	}
	if kind == enum.ModelRerank {
		cr.Metrics["results"] = len(res.RankIndex)
		if !rerankOK(res.RankIndex, res.RankScore, 3, 0) {
			cr.Status, cr.Reason = StFail, ReasonBadResponse
			return cr
		}
		cr.Status = StPass
		return cr
	}
	dim, finite := vectorsOK(res.Vectors)
	cr.Metrics["vectors"], cr.Metrics["dimension"] = len(res.Vectors), dim
	if len(res.Vectors) != 1 || dim <= 0 || !finite {
		cr.Status, cr.Reason = StFail, ReasonBadResponse
		return cr
	}
	r.mu.Lock()
	r.embedDim = dim
	r.mu.Unlock()
	cr.Status = StPass
	return cr
}

// checkEmbedDims（V1-D）：向量维度一致（批量、不同长度、与 V1-E 相同，不同输入的向量不完全相同）；重排 top_n 生效且结构正确。
func (r *run) checkEmbedDims(ctx context.Context) CheckResult {
	start := time.Now()
	kind := r.l.ModelKind
	cr := CheckResult{Code: CheckEmbedDims}
	if kind == enum.ModelRerank {
		res, ok := r.embedCall(ctx, CheckEmbedDims, embedRequest(kind, nil, rerankQuery, rerankDocs, 2))
		cr.DurationMs = timed(start)
		if !ok {
			cr.Status, cr.Reason = StFail, ReasonBudget
			return cr
		}
		cr.Metrics = map[string]any{"status_code": res.Status, "results": len(res.RankIndex), "top_n": 2}
		if !res.OK {
			cr.Status, cr.Reason = StFail, failReason(res, ReasonUpstream)
			return cr
		}
		if !rerankOK(res.RankIndex, res.RankScore, len(rerankDocs), 2) {
			cr.Status, cr.Reason = StFail, ReasonBadResponse
			return cr
		}
		// 与 query 完全相同的文档（下标 3）是否排第一：只记录，不判（不同重排模型的打分习惯不同）
		best := 0
		for i := range res.RankScore {
			if res.RankScore[i] > res.RankScore[best] {
				best = i
			}
		}
		cr.Metrics["exact_match_top"] = res.RankIndex[best] == len(rerankDocs)-1
		cr.Status = StPass
		return cr
	}
	res, ok := r.embedCall(ctx, CheckEmbedDims, embedRequest(kind, embedProbeTexts, "", nil, 0))
	cr.DurationMs = timed(start)
	if !ok {
		cr.Status, cr.Reason = StFail, ReasonBudget
		return cr
	}
	r.mu.Lock()
	first := r.embedDim
	r.mu.Unlock()
	dim, finite := vectorsOK(res.Vectors)
	cr.Metrics = map[string]any{"status_code": res.Status, "vectors": len(res.Vectors), "dimension": dim, "first_dimension": first}
	if !res.OK {
		cr.Status, cr.Reason = StFail, failReason(res, ReasonUpstream)
		return cr
	}
	distinct := len(res.Vectors) == len(embedProbeTexts) && !allSame(res.Vectors)
	cr.Metrics["distinct"] = distinct
	if len(res.Vectors) != len(embedProbeTexts) || dim <= 0 || !finite || (first > 0 && dim != first) || !distinct {
		cr.Status, cr.Reason = StFail, ReasonBadResponse
		return cr
	}
	cr.Status = StPass
	return cr
}

func allSame(vs [][]float64) bool {
	for i := 1; i < len(vs); i++ {
		if len(vs[i]) != len(vs[0]) {
			return false
		}
		for j := range vs[i] {
			if vs[i][j] != vs[0][j] {
				return false
			}
		}
	}
	return true
}

// embedPlatformIn 是平台对向量 / 重排探针输入的计数（与网关 countEmbedInput 同口径：文本逐条，不加对话开销）。
func embedPlatformIn(c tokencount.Coef, req ProbeRequest) int64 {
	cnt := tokencount.NewCounter(c)
	if req.Kind == enum.ModelRerank {
		cnt.Add(req.Query)
		for _, d := range req.Documents {
			cnt.Break()
			cnt.Add(d)
		}
		return cnt.Tokens()
	}
	for i, s := range req.Input {
		if i > 0 {
			cnt.Break()
		}
		cnt.Add(s)
	}
	return cnt.Tokens()
}

// checkEmbedMeter（V4-E）：本次所有成功调用都有输入用量；上游输入不高于平台计数超过容差。
func (r *run) checkEmbedMeter(ctx context.Context) CheckResult {
	start := time.Now()
	r.mu.Lock()
	samples := append([]embedSample(nil), r.embedRes...)
	r.mu.Unlock()
	if len(samples) == 0 {
		// 计量抽检之外单独跑：补一次调用
		kind := r.l.ModelKind
		req := embedRequest(kind, embedProbeTexts[:1], "", nil, 0)
		if kind == enum.ModelRerank {
			req = embedRequest(kind, nil, rerankQuery, rerankDocs[:3], 0)
		}
		if _, ok := r.embedCall(ctx, CheckEmbedMeter, req); !ok {
			return CheckResult{Code: CheckEmbedMeter, Status: StFail, Reason: ReasonBudget, DurationMs: timed(start)}
		}
		r.mu.Lock()
		samples = append([]embedSample(nil), r.embedRes...)
		r.mu.Unlock()
	}
	var coef tokencount.Coef
	if r.base != nil {
		coef = r.base.Count
	}
	tolIn, _ := r.tolerances()
	cr := CheckResult{Code: CheckEmbedMeter, Status: StPass}
	var upIn, refIn int64
	okCalls, noUsage := 0, 0
	var detail []map[string]any
	for _, s := range samples {
		if !s.res.OK {
			continue
		}
		okCalls++
		ref := embedPlatformIn(coef, s.req)
		up := s.res.Usage.InputTotal()
		detail = append(detail, map[string]any{"check": s.req.Check, "upstream_in": up, "platform_in": ref, "has_usage": s.res.HasUsage})
		if !s.res.HasUsage || up <= 0 {
			noUsage++
			continue
		}
		upIn += up
		refIn += ref
	}
	cr.DurationMs = timed(start)
	cr.Detail = detail
	inflated, devPPM := overReported(upIn, refIn, tolIn, r.p.AbsFloor) // 与 V4 同一个容差与绝对下限
	cr.Metrics = map[string]any{"calls": okCalls, "no_usage": noUsage, "upstream_in": upIn, "platform_in": refIn, "deviation_ppm": devPPM, "tol_in_ppm": tolIn, "abs_floor": r.p.AbsFloor}
	switch {
	case okCalls == 0:
		cr.Status, cr.Reason = StFail, ReasonUpstream
	case noUsage > 0:
		cr.Status, cr.Reason = StFail, ReasonNoUsage
	case inflated:
		cr.Status, cr.Reason = StFail, ReasonUsageInflated
	}
	return cr
}

// embedSample 是一次向量 / 重排探针（请求 + 结果），V4-E 复用前面各项的调用，不额外花探针费。
type embedSample struct {
	req ProbeRequest
	res ProbeResult
}

// executeEmbed 是向量、重排模型的执行顺序：地址安全 → 连通（V1-E、V1-D）→ 计量（V4-E）。连通失败后其余组不再执行。
func (r *run) executeEmbed(ctx context.Context) error {
	step := func(g Group, fns ...func() CheckResult) error {
		if !r.items.containsPlanned(g) || len(fns) == 0 {
			return nil
		}
		r.startGroup(g)
		if err := r.persist(ctx, &g); err != nil {
			return err
		}
		for _, f := range fns {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cr := f()
			r.addCheck(cr)
			if cr.Status == StFail || r.channelBroken() {
				break // 连通或结构已失败：同组后面的项不再花探针费
			}
		}
		return r.endGroup(ctx, g)
	}
	pl := r.planned
	if pl[CheckAddress] {
		if err := step(GroupAddress, func() CheckResult { return r.checkAddress(ctx) }); err != nil {
			return err
		}
		if r.groupFailed(GroupAddress) {
			r.skipRest(ReasonPrereqFailed)
			return nil
		}
	}
	var connect []func() CheckResult
	if pl[CheckEmbedShape] {
		connect = append(connect, func() CheckResult { return r.checkEmbedShape(ctx) })
	}
	if pl[CheckEmbedDims] {
		connect = append(connect, func() CheckResult { return r.checkEmbedDims(ctx) })
	}
	if err := step(GroupConnect, connect...); err != nil {
		return err
	}
	if r.groupFailed(GroupConnect) || r.channelBroken() {
		r.skipRest(ReasonPrereqFailed)
		return nil
	}
	if pl[CheckEmbedMeter] {
		if err := step(GroupMetering, func() CheckResult { return r.checkEmbedMeter(ctx) }); err != nil {
			return err
		}
	}
	return nil
}
