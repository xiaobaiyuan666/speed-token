package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
)

// 推理请求的处理。

// 请求体里要删掉的顶层键（另加引擎能识别的计价、凭证、转发头参数）。
var stripKeys = map[string]bool{
	"api_base": true, "base_url": true, "api_key": true, "api_version": true, "custom_llm_provider": true, "user": true,
	"metadata": true, "tags": true, "mock_response": true, "fallbacks": true, "num_retries": true, "router_settings": true,
	// 底座之外补充：引擎会按请求覆盖计价、转发额外请求头、覆盖重试与超时、指定部署
	"input_cost_per_token": true, "output_cost_per_token": true, "input_cost_per_second": true, "output_cost_per_second": true,
	"cache_read_input_token_cost": true, "cache_creation_input_token_cost": true, "extra_headers": true, "headers": true,
	"model_list": true, "max_retries": true, "timeout": true, "stream_timeout": true, "context_window_fallbacks": true,
	"content_policy_fallbacks": true, "cache": true, "caching": true, "guardrails": true, "deployment_id": true, "model_info": true,
	"base_model": true, "proxy_server_request": true, "secret_fields": true, "organization": true, "api_type": true,
	// 引擎 get_litellm_params 认的其余参数（v1.108.5）：no-log 会让引擎跳过用量回调（litellm_logging.py should_run_callback），
	// 绕过 /internal/litellm/usage 的回调核对；cost_per_* 覆盖计价；其余是引擎内部开关，都不是协议字段。
	"no-log": true, "no_log": true, "cost_per_query": true, "cost_per_second": true, "cooldown_time": true, "ssl_verify": true,
	"use_litellm_proxy": true, "drop_params": true, "prompt_id": true, "prompt_variables": true, "custom_prompt_dict": true,
	"azure_ad_token_provider": true, "logger_fn": true, "force_timeout": true, "model_alias_map": true, "preset_cache_key": true,
	"completion_call_id": true, "acompletion": true, "aembedding": true, "async_call": true, "hf_model_name": true,
	"user_continue_message": true, "merge_reasoning_content_in_choices": true, "disable_add_transform_inline_image_block": true,
	"allm_passthrough_route": true, "text_completion": true, "verbose": true, "turn_off_message_logging": true,
	"disable_spend_logs": true, "client": true, "api_key_hash": true,
}

var stripPrefixes = []string{"litellm_", "mock_", "aws_", "vertex_", "azure_", "watsonx_"}

// stripKey 先把键归一化（小写、连字符当下划线），"no-log"、"No_Log"、"litellm-xxx" 这类变体一并删掉。
func stripKey(k string) bool {
	n := strings.ReplaceAll(strings.ToLower(k), "-", "_")
	if stripKeys[k] || stripKeys[n] {
		return true
	}
	for _, p := range stripPrefixes {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// exchange 是一次推理请求的全部状态。
type exchange struct {
	g     *Gateway
	w     http.ResponseWriter
	r     *http.Request
	ctx   context.Context
	ct    int16 // enum.CallChat / CallMessages
	st    style
	path  string
	reqID string
	start time.Time
	ip    string

	c        *caller
	sn       *snapshot
	model    *Model
	modelRaw string
	// 模型名后缀（:cheap / :fast / :stable）给出的本次请求排序方式；空 = 用账号 / Key 级偏好
	sortOverride string
	body         map[string]json.RawMessage
	rawSize      int
	stream       bool
	wantUse      bool // chat 流式：买家自己要了 include_usage
	giftMode     bool
	avail        int64 // 本次可用余额（微元）
	inCount      int64
	inSkip       bool
	inUncal      bool // 输入侧计数没有校准：交叉校验对输入侧只记录
	capped       *int64
	reqMax       int64 // 买家请求里的输出上限（0 = 没给）
	reserved     int64 // 本次已为 Key 额度预留的微元（keyres）
	// tpmRelease 退回准入时计入本分钟 TPM 的输入 token：转发前被拒（无候选、余额、并发等）时退回，开始转发后置空不再退
	tpmRelease func()
	releases   []func() // 换方案时追加预留的释放函数

	pinned        *Listing
	fallbackSmart bool
	officialOnly  bool

	committed bool // 已向买家写出状态行

	clean respCleaner // 响应体清理：model 改写成统一模型名、删非标准字段

	rsp *rspState // /v1/responses 的转换状态（responses.go）；其他接口为 nil

	cs       *csReq // 内容安全状态（safety.go）；nil = 这次不查
	safetyIn bool   // 输入未通过内容安全检查：拒绝时计量 safety_blocked = 1

	// 请求用到的能力（按能力路由）、缓存亲和（affinity.go）、跨模型回退链（modelfallback.go）
	caps       needCaps
	affKey     string // 亲和键；"" = 不做亲和
	affinity   string // 响应头 X-ST-Affinity：hit / miss；"" 不写
	affListing int64
	fbModels   []string // 这把 Key 为请求模型配置的备用模型
	fbIdx      int
	fbFrom     string // 已换到备用模型时为原模型（响应头 X-ST-Model-Fallback 写实际模型）
	fbReason   string // 记录离开原模型的原因，不随后续备用模型重试改变
}

func (g *Gateway) inferenceHandler(ct int16) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x := &exchange{g: g, w: w, r: r, ctx: r.Context(), ct: ct, reqID: httpx.RequestID(r.Context()), start: g.now(),
			ip: httpx.MetaFrom(r.Context()).ClientIP}
		if x.reqID == "" {
			x.reqID = ids.NewRequestID()
			w.Header().Set("X-ST-Request-Id", x.reqID)
		}
		x.st, x.path = styleOpenAI, "/v1/chat/completions"
		if ct == enum.CallMessages {
			x.st, x.path = styleAnthropic, "/v1/messages"
		}
		if ct == enum.CallResponses {
			x.path = pathResponses // 每次尝试按直通 / 转换改（rspPrepAttempt）
		}
		if p := embedPath(ct); p != "" {
			x.path = p // /v1/embeddings、/v1/rerank（embed.go）
		}
		countLiteLLMHeaders(r.Header)
		x.run()
	})
}

// reject 写错误；Key 预检通过之后的拒绝同时写一条用量记录（没有内容产出，入账侧记「未计费（拦截）」）。
func (x *exchange) reject(e *apiErr) {
	countRejected(e)
	writeErr(x.w, x.st, e, x.reqID)
	if x.c != nil {
		m := x.baseMeter(x.reqID, 0)
		m.StatusCode, m.ErrorCode, m.EndedAt = e.Status, string(e.Code), x.g.now()
		x.g.meters.Publish(context.WithoutCancel(x.ctx), m)
	}
}

func (x *exchange) baseMeter(callID string, attempt int) *Meter {
	m := &Meter{RequestID: callID, BaseRequestID: x.reqID, Attempt: attempt, ClientIP: x.ip, ModelCode: x.modelRaw,
		CallType: x.ct, IsStream: x.stream, StartedAt: x.start, Pinned: x.pinned != nil, MaxTokensCapped: x.capped}
	m.ClientRequestID, m.UsageTag = buyerTrack(x.r, x.body) // 买家追踪号与用量标签（不转发上游）
	if x.c != nil {
		m.UserID, m.APIKeyID = x.c.UserID, x.c.KeyID
		m.ProjectID = x.c.projectMeterID() // 请求时 Key 所属项目
	}
	if x.model != nil {
		m.ModelCode = x.model.Code
		m.CountMethod = x.model.CountMethod
	}
	if x.pinned != nil {
		allowed := x.fallbackSmart
		m.RouteReceipt = &routeReceipt{RequestedModel: x.pinned.ModelCode, RequestedListing: x.pinned.ShortCode, FallbackAllowed: &allowed}
	} else if x.fbFrom != "" {
		m.RouteReceipt = &routeReceipt{RequestedModel: x.fbFrom, FallbackReason: x.fbReason}
	}
	if m.ModelCode == "" {
		m.ModelCode = "-"
	}
	if x.safetyIn {
		m.SafetyBlocked = SafetyInput // 输入命中（不转发、不计费）
	}
	return m
}

func (x *exchange) run() {
	g := x.g
	// 1. Key 鉴权（哈希、状态、过期、账号、拦截名单）
	c, e, who := g.authKey(x.ctx, extractKey(x.r, x.ct == enum.CallMessages))
	if e != nil {
		countRejected(e)
		writeErr(x.w, x.st, e, x.reqID)
		if who != nil { // 已认出 Key：写拒绝日志（异步）
			g.rejs.note(rejectionRow{RequestID: x.reqID, UserID: who.UserID, KeyID: who.KeyID, CallType: x.ct,
				Status: e.Status, Code: string(e.Code), Message: e.Message, ClientIP: x.ip})
		}
		return
	}
	x.c = c
	g.touchKey(c.KeyID)
	g.recordCallIP(c.UserID, x.ip)

	// 2. 默认限速（Key、IP 两层）
	// Key 自定义 RPM 与平台默认共用同一个分钟计数，取更小；Retry-After 写到下一分钟的秒数
	if rpm, rpmErr := g.keyRPM(x.ctx, c); !g.rateOK(x.ctx, "key:"+ids.Encode(c.KeyID), rpm) {
		x.setRetryAfter()
		x.reject(rpmErr)
		return
	}
	if x.ip != "" && !g.rateOK(x.ctx, "ip:"+x.ip, g.setInt(x.ctx, "gateway_ip_rpm", defaultIPRPM)) {
		x.reject(errRateIP)
		return
	}

	// 2b. 单 Key 并发上限：与下面账号级的余额并发同时生效，取更严；Redis 在途计数，不查库
	if c.MaxConcurrency != nil {
		ok, releaseKeyConc := g.acquireSlot(x.ctx, "keyconc:"+ids.Encode(c.KeyID), int64(*c.MaxConcurrency))
		if !ok {
			x.reject(errKeyConcurrency)
			return
		}
		defer releaseKeyConc()
	}

	// 3. 请求体：大小、JSON 顶层对象
	if e := x.readBody(); e != nil {
		x.reject(e)
		return
	}

	x.fallbackSmart = strings.EqualFold(strings.TrimSpace(x.r.Header.Get("X-ST-Fallback")), "smart")
	if e := x.prepareModel(); e != nil {
		x.reject(e)
		return
	}
	if e := x.checkKind(); e != nil {
		x.reject(e)
		return
	}
	projectRemaining, projectReset, e := x.checkAllowance()
	if e != nil {
		x.reject(e)
		return
	}

	if e := x.checkExpectedPrice(); e != nil {
		x.reject(e)
		return
	}

	// 7. 输出上限校验（400）
	reqMax, e := x.requestedMaxTokens()
	if e != nil {
		x.reject(e)
		return
	}
	x.reqMax = reqMax // 提前记下，换备用模型时要比它的输出上限

	// 7b. 内容安全输入检查（词库 + 按护栏模式送护栏）：在 TPM、并发、额度预占之前，命中不转发、不计费
	if e := x.checkInput(); e != nil {
		x.reject(e)
		return
	}

	// 9.（提前）平台计数（输入）：候选集要用它判断 buyer 挂牌「输入 + 附加量」是否超出上下文（M4），计数只依赖请求体
	x.countInput()
	// Key 自定义 TPM 准入（输入 token 计入本分钟；输出在每次尝试结束后计入）
	if e := x.admitTPM(); e != nil {
		x.setRetryAfter()
		x.reject(e)
		return
	}
	defer func() { // 没走到转发就被拒的请求不占本分钟 TPM
		if x.tpmRelease != nil {
			x.tpmRelease()
		}
	}()
	// 按能力路由要看请求用到的能力；缓存亲和键；跨模型回退链（只对没指定挂牌的请求）
	x.caps = detectCaps(x.ct, x.body)
	x.affKey = x.affinityKey()
	if rt := c.Routes[x.model.Code]; rt != nil && x.pinned == nil {
		x.fbModels = rt.FallbackModels
	}

	// 8. 候选集（排除本人、拦截名单、只用官方直连、附加提示词偏好、协议匹配、赠金限定）
	x.officialOnly = c.officialOnly() || strings.EqualFold(strings.TrimSpace(x.r.Header.Get("X-ST-Route")), "official-only")
	var pl *plan
	if x.pinned != nil {
		if e := x.checkPinned(); e != nil {
			x.reject(e)
			return
		}
		pl = &plan{pinned: x.pinned, restricted: true, prices: []*Listing{x.pinned}}
	} else {
		// 这把 Key 为该模型配置了自定义路由时按它选，否则平台智能路由
		pl, e = x.defaultPlan(nil)
		if e != nil {
			// 本模型没有可用候选时按跨模型回退链换备用模型（同样受全部约束）；都不行按本模型的错误返回
			np, ok := x.nextModelPlan("model_unavailable", nil)
			if !ok {
				x.reject(e)
				return
			}
			pl = np
		}
		x.applyAffinity(pl) // 缓存亲和
	}
	// 10. 余额预检第二步：低余额压输出上限、预估输入成本、余额并发（按方案算；中途换方案时 rebudget 重算，审查修正）
	x.reqMax = reqMax
	b, e := x.budgetFor(pl)
	if e != nil {
		x.reject(e)
		return
	}
	x.applyBudget(b)
	ok, releaseConc := g.acquireSlot(x.ctx, "inflight:"+ids.Encode(c.UserID), b.concLimit)
	if !ok {
		x.reject(errRateBalance)
		return
	}
	defer releaseConc()
	if c.reservesQuota() { // 设了周期额度的 Key 同样预留在途
		_, releaseQuota := g.acquire(x.ctx, "keyres:"+ids.Encode(c.KeyID), b.reserve, 0)
		x.reserved = b.reserve
		defer releaseQuota()
	}
	if c.projectBudgetActive() { // 项目预算同额预留在途
		ok, releaseProject := x.reserveProject(b.reserve, projectRemaining)
		if !ok {
			x.reject(projectBudgetErr(c.Project.Name, c.Project.Period, projectReset))
			return
		}
		defer releaseProject()
		x.reserved = b.reserve
	}
	defer func() {
		for _, f := range x.releases {
			f()
		}
	}()

	// 11. 买家的引擎 Key
	if g.keys == nil {
		x.reject(errUnavailable)
		return
	}
	engineKey, err := g.keys.Get(x.ctx, c.UserID)
	if err != nil {
		if errors.Is(err, engine.ErrUserKeyNotReady) {
			engineKeyNotReady.Inc()
			g.log.Error("gateway: alert: buyer engine key not ready", "request_id", x.reqID, "user_id", ids.Format(ids.User, c.UserID))
			x.reject(errEngineKeyPending)
			return
		}
		g.log.Error("gateway: engine key unavailable", "request_id", x.reqID, "err", err)
		x.reject(errUnavailable)
		return
	}

	// 12. 转发（含网关层重试）；转发前仍可能因挂牌刚刚暂停而拒绝。
	x.forwardLoop(pl, engineKey)
}

// prepareModel 供真实调用和控制台预检共用。余额不足或仅有赠金时，两条路径必须一致。
func (x *exchange) prepareModel() *apiErr {
	c := x.c
	minBal := x.g.setInt(x.ctx, settings.MinBalance, 10_000)
	switch {
	case c.Cash < 0:
		return errBalanceDebt
	case c.Cash >= minBal:
		x.avail = c.Cash
	case c.Gift > 0 && c.Cash+c.Gift >= minBal:
		x.giftMode, x.avail = true, c.Cash+c.Gift
	default:
		return errBalance
	}
	sn, e := x.g.snapshot(x.ctx)
	if e != nil {
		return e
	}
	x.sn = sn
	if e := x.resolveModel(); e != nil {
		return e
	}
	return x.prepareQuotes()
}

// checkAllowance 只读已入账和在途额度，不预占。预占仍在真实请求的预算确定后执行。
func (x *exchange) checkAllowance() (int64, time.Time, *apiErr) {
	c := x.c
	if !c.allows(x.model.Code) {
		return 0, time.Time{}, c.modelErr(x.model.Code)
	}
	if c.QuotaLimit != nil && c.QuotaUsed+x.g.peek(x.ctx, "keyres:"+ids.Encode(c.KeyID)) >= *c.QuotaLimit {
		return 0, time.Time{}, errQuota
	}
	if e := x.checkPeriodQuota(); e != nil {
		return 0, time.Time{}, e
	}
	return x.checkProjectBudget()
}

// countInput 按当前模型的计数口径数输入（换备用模型时重数：不同模型的分词器、系数不同）。
func (x *exchange) countInput() {
	cnt := newInputCounter(x.model.Coef)
	if x.ct == enum.CallMessages {
		countMessagesInput(cnt, x.body)
	} else if x.ct == enum.CallResponses {
		x.countResponsesInput(cnt)
	} else if enum.IsEmbedLike(x.ct) {
		countEmbedInput(cnt, x.ct, x.body) // 向量、重排只数输入
	} else {
		countChatInput(cnt, x.body)
	}
	x.inCount, x.inSkip = cnt.Tokens(), cnt.Skipped()
	x.inUncal = !cnt.Calibrated(0) || x.rspStateful() // 转不了的 Responses 请求，平台看不到上游存的历史
}

// budget 是按某个方案算出的余额预检结果。
type budget struct {
	avail     int64  // 可用余额：方案里全是自营挂牌时现金 + 赠送，否则只算现金（赠送余额只用于自营）
	capped    *int64 // 低余额时压到的输出上限
	estIn     int64
	concLimit int64 // 余额并发上限（0 = 不限）
	reserve   int64 // Key 额度在途预留
}

// budgetFor 按方案 pl 做余额预检第二步：可用余额、低余额压输出上限、预估输入成本、余额并发、Key 额度预留。
// 不改 exchange；首次选路与中途换方案（rebudget）共用同一套口径。
func (x *exchange) budgetFor(pl *plan) (*budget, *apiErr) {
	c := x.c
	b := &budget{avail: c.Cash}
	if x.giftMode || pl.allSelfOperated() {
		b.avail = c.Cash + c.Gift
	}
	maxIn, maxOut := pl.maxPrices()
	threshold := x.model.LowBalance
	if threshold <= 0 {
		threshold = ceilDiv(defaultMaxOutput*maxOut, 1_000_000)
	}
	if x.reqMax == 0 && b.avail < threshold && maxOut > 0 && (x.ct == enum.CallChat || x.ct == enum.CallResponses) {
		capTok := b.avail * 1_000_000 / maxOut
		limit := x.model.MaxOutput
		if limit <= 0 {
			limit = defaultMaxOutput
		}
		capTok = max(1, min(capTok, limit))
		b.capped = &capTok
	}
	// 预估输入成本另加候选里 buyer 挂牌最大的每次固定成本（附加量 × 输入单价；指定挂牌同样适用）
	b.estIn = ceilDiv(x.rspHoldInCount()*maxIn, 1_000_000) + pl.maxOverheadCost() // 转不了的 Responses 请求按下限预估
	if b.estIn > b.avail {
		return nil, errBalanceInput
	}
	outTok := x.reqMax
	if b.capped != nil {
		outTok = *b.capped
	}
	if outTok <= 0 {
		outTok = defaultMaxOutput
		if x.model.MaxOutput > 0 {
			outTok = min(outTok, x.model.MaxOutput)
		}
	}
	maxCost := ceilDiv(defaultMaxOutput*maxOut, 1_000_000)
	if x.model.LowBalance > 0 {
		maxCost = x.model.LowBalance
	}
	if maxCost > 0 {
		b.concLimit = max(1, b.avail/maxCost)
	}
	b.reserve = max(b.estIn+ceilDiv(outTok*maxOut, 1_000_000), 1)
	return b, nil
}

func (x *exchange) applyBudget(b *budget) {
	x.avail, x.capped = b.avail, b.capped
}

// rebudget 在中途换方案（指定挂牌 → 默认选路、自定义路由 → 智能路由）时用新方案重做余额预检（审查修正）：
// 可用余额按新方案重算（新方案含第三方挂牌时赠送余额不再计入），预估输入成本超出、或在途数已超新方案的余额并发时不换；
// Key 额度预留比原来多时补足差额。返回 false 表示不能换，调用方按原失败返回。
func (x *exchange) rebudget(np *plan) bool {
	b, e := x.budgetFor(np)
	if e != nil {
		return false
	}
	g, c := x.g, x.c
	if b.concLimit > 0 && g.peekSlots(x.ctx, "inflight:"+ids.Encode(c.UserID)) > b.concLimit {
		return false
	}
	if (c.reservesQuota() || c.projectBudgetActive()) && b.reserve > x.reserved {
		delta := b.reserve - x.reserved
		if c.reservesQuota() {
			_, rel := g.acquire(x.ctx, "keyres:"+ids.Encode(c.KeyID), delta, 0)
			x.releases = append(x.releases, rel)
		}
		_, releaseProject := x.reserveProject(delta, 0)
		x.releases = append(x.releases, releaseProject)
		x.reserved = b.reserve
	}
	x.applyBudget(b)
	return true
}

// switchPlan 尝试换到新方案：先按新方案预检；不过且原预检计入了赠送余额时，退一步只在新方案的自营挂牌里选（赠送余额只用于自营）。
func (x *exchange) switchPlan(mk func() (*plan, *apiErr)) (*plan, bool) {
	np, e := mk()
	if e == nil && x.rebudget(np) {
		return np, true
	}
	if x.giftMode || x.avail <= x.c.Cash {
		return nil, false
	}
	x.giftMode = true
	np, e = mk()
	if e == nil && x.rebudget(np) {
		return np, true
	}
	x.giftMode = false
	return nil, false
}

// readBody 读请求体：超过上限 413；不是 JSON 对象 400；流式标记与 include_usage。
func (x *exchange) readBody() *apiErr {
	if x.r.Body == nil {
		return errBodyInvalid
	}
	b, err := io.ReadAll(io.LimitReader(x.r.Body, x.g.maxBody+1))
	if err != nil {
		return errBodyInvalid
	}
	if int64(len(b)) > x.g.maxBody {
		return newErr(httpx.CodeRequestTooLarge, fmt.Sprintf("请求体超过 %d MB 上限", x.g.maxBody>>20))
	}
	x.rawSize = len(b)
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' {
		return errBodyInvalid
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return errBodyInvalid
	}
	x.body = m
	if raw, ok := m["stream"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &x.stream); err != nil {
			return newErr(httpx.CodeInvalidRequest, "stream 必须是布尔值")
		}
	}
	if x.ct == enum.CallChat && x.stream {
		var so struct {
			IncludeUsage bool `json:"include_usage"`
		}
		_ = json.Unmarshal(m["stream_options"], &so)
		x.wantUse = so.IncludeUsage
	}
	if x.ct == enum.CallResponses {
		return x.prepResponses()
	}
	return nil
}

// resolveModel：只接受目录里的统一模型名、别名和「模型名@已上架短码」；拒绝 __ 开头、裸挂牌 ID。
func (x *exchange) resolveModel() *apiErr {
	raw, ok := x.body["model"]
	if !ok {
		return errModelMissing
	}
	var name string
	if json.Unmarshal(raw, &name) != nil || strings.TrimSpace(name) == "" {
		return errModelMissing
	}
	name = strings.TrimSpace(name)
	x.modelRaw = truncate(name, 200)
	if strings.HasPrefix(name, "__") || strings.HasPrefix(name, string(ids.Listing)+"_") || strings.HasPrefix(name, "v_") {
		return errModelNotFound
	}
	short := ""
	if i := strings.LastIndexByte(name, '@'); i >= 0 {
		name, short = name[:i], name[i+1:]
		if !isShortCode(short) {
			return errListingNotFound
		}
	}
	m, ok := x.sn.resolveModel(name)
	if !ok {
		// 整个名字（含别名，别名里可以有冒号）解析不到时，才把最后一个冒号后面当作路由后缀
		base, sortMode, has := splitSortSuffix(name)
		if !has {
			return errModelNotFound
		}
		if m, ok = x.sn.resolveModel(base); !ok {
			return errModelNotFound
		}
		if short != "" {
			return errSuffixWithPinned
		}
		x.sortOverride = sortMode
	}
	x.model = m
	x.clean = newRespCleaner(m.Code)
	if short != "" {
		l := x.sn.byShort[short]
		if l == nil || l.ModelCode != m.Code {
			return errListingNotFound
		}
		x.pinned = l
	}
	return nil
}

// 模型名后缀 → 排序方式：只对本次请求生效，不改账号 / Key 级偏好；只影响平台智能路由
// （Key 级自定义路由、「模型@短码」指定都是买家明确选的挂牌，不受后缀影响，两者同用时 400）。
var sortSuffixes = map[string]string{"cheap": apikey.SortPrice, "fast": apikey.SortTTFT, "stable": apikey.SortStable}

// splitSortSuffix 拆出「模型名:后缀」；后缀不在 sortSuffixes 里时 has = false。
func splitSortSuffix(name string) (base, sortMode string, has bool) {
	i := strings.LastIndexByte(name, ':')
	if i <= 0 {
		return name, "", false
	}
	mode, ok := sortSuffixes[strings.ToLower(name[i+1:])]
	if !ok {
		return name, "", false
	}
	return name[:i], mode, true
}

// effectiveSort 是本次请求的排序方式：模型名后缀优先于账号 / Key 级偏好。
func (x *exchange) effectiveSort() string {
	if x.sortOverride != "" {
		return x.sortOverride
	}
	return x.c.Prefs.Sort
}

func isShortCode(s string) bool {
	if len(s) != 6 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// requestedMaxTokens 读买家传的输出上限；超过模型输出上限 400；/v1/messages 必填。
func (x *exchange) requestedMaxTokens() (int64, *apiErr) {
	if x.ct == enum.CallResponses {
		return x.responsesMaxTokens() // Responses 用 max_output_tokens
	}
	var v int64
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		raw, ok := x.body[k]
		if !ok || string(bytes.TrimSpace(raw)) == "null" {
			continue
		}
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
			return 0, newErr(httpx.CodeInvalidRequest, k+" 必须是正整数")
		}
		if x.model.MaxOutput > 0 && n > x.model.MaxOutput {
			return 0, newErr(httpx.CodeInvalidRequest, fmt.Sprintf("%s 超过该模型的输出上限 %d", k, x.model.MaxOutput))
		}
		v = max(v, n)
	}
	if v == 0 && x.ct == enum.CallMessages {
		return 0, newErr(httpx.CodeInvalidRequest, "缺少 max_tokens（Anthropic 格式必填）")
	}
	return v, nil
}

// checkPinned 校验「模型@短码」指定的挂牌。
func (x *exchange) checkPinned() *apiErr {
	l := x.pinned
	switch {
	case l.OwnedBy(x.c.UserID):
		return errSelfListing
	case x.officialOnly && l.SourceTag != enum.SourceOfficial:
		return x.c.prefConflictErr()
	case x.c.SelfOnly && !l.SelfOperated:
		return x.c.prefSelfConflictErr()
	case l.Blocked:
		return errListingBlocked
	case x.giftMode && !l.SelfOperated:
		return errGiftPinnedThird
	case x.ct == enum.CallMessages && l.Protocol != enum.ProtocolAnthropic && !x.g.ProtocolFallback:
		return errNoNative
	case x.ct == enum.CallResponses && !x.rspNativeOK(l):
		return x.rsp.convErr // 请求转不了 chat，指定的挂牌又不原生支持 Responses
	}
	// 指定的挂牌声明的上下文长度 / 最大输出装不下本次请求时 400，不转发
	return pinnedLimitErr(l, x.ct, x.inCount, x.reqMax)
}

// plan 是选路方案：group（候选集等于全组，交给引擎组内选路与重试）、pick（网关在候选集里加权随机，以挂牌 ID 调用）、pinned。
type plan struct {
	pinned     *Listing
	group      bool
	restricted bool
	cands      []*Listing
	prices     []*Listing // 用来估算成本的挂牌
	tried      map[int64]bool
	deferred   bool // 首选协议或能力筛掉了其他候选，耗尽后可在原约束内重算

	// Key 级自定义路由：custom 为真时 pick / primary 用买家设的优先级与权重（prio、wt），不用 route_tier 与平台权重；
	// fallbackSmart 为真时自定义挂牌都试过仍失败，改走一次平台智能路由（排除已试过的）。
	custom        bool
	fallbackSmart bool
	prio          map[int64]int
	wt            map[int64]int

	// sorted = 候选已按买家的排序方式排好（price / ttft / throughput），pick 按顺序取第一个没试过的；
	// sticky = 缓存亲和命中的挂牌，pick 先取它（失败后照常）。
	sorted bool
	sticky *Listing

	// 带工具的请求里，工具调用正确率明显偏低的挂牌（weakTools）排到最后一层——其余挂牌都试过才用
	demote map[int64]bool
}

// tierOf 是挂牌在本方案里的层级（数字小的先用）：自定义路由用买家设的优先级，否则 route_tier。
func (p *plan) tierOf(l *Listing) int {
	if p.custom {
		return p.prio[l.ID]
	}
	if p.demote[l.ID] {
		return int(l.Tier) + demoteTier
	}
	return int(l.Tier)
}

// demoteTier 加在 route_tier 上，保证被降位的挂牌排在所有正常层之后（route_tier 是个位数）。
const demoteTier = 1000

// weakTools 找出工具调用正确率偏低的候选：近 7 天工具调用数 ≥ minCalls 且正确率 < minPPM。
// 全部候选都偏低（或都没偏低）时返回 nil——没有更好的可选，就不改顺序。
func weakTools(c []*Listing, minCalls, minPPM int64) map[int64]bool {
	var weak map[int64]bool
	for _, l := range c {
		n, bad := int64(l.ToolN), int64(l.ToolBad)
		if n >= minCalls && n > 0 && (n-bad)*1_000_000 < minPPM*n {
			if weak == nil {
				weak = map[int64]bool{}
			}
			weak[l.ID] = true
		}
	}
	if len(weak) == 0 || len(weak) == len(c) {
		return nil
	}
	return weak
}

// weightOf 是挂牌在本方案里的权重（≥ 1）：自定义路由用买家设的权重，否则平台路由权重（已含卖家等级「观察」降权）。
func (p *plan) weightOf(l *Listing) int {
	if p.custom {
		return max(p.wt[l.ID], 1)
	}
	return max(l.Weight, 1)
}

func (p *plan) allSelfOperated() bool {
	if len(p.prices) == 0 {
		return false
	}
	for _, l := range p.prices {
		if !l.SelfOperated {
			return false
		}
	}
	return true
}

func (p *plan) maxPrices() (in, out int64) {
	for _, l := range p.prices {
		in = max(in, l.PriceIn, l.PriceCR, l.PriceCW)
		out = max(out, l.PriceOut)
	}
	return in, out
}

// maxOverheadCost 是候选里 buyer 挂牌（附加提示词计入）的最大每次固定成本：附加量 × 输入单价（微元，向上取整）。
// seller 挂牌计费时扣除附加量，不计入。这里的附加量是分布上限 max、按非缓存输入全价算（保守，防透支），
// 不用展示与比价的期望值（中位数 × 缓存折算价）。
func (p *plan) maxOverheadCost() int64 {
	var c int64
	for _, l := range p.prices {
		if l.OverheadBearer == enum.OverheadBuyer {
			c = max(c, overhead.PerRequestMicros(l.OverheadIn, l.PriceIn))
		}
	}
	return c
}

// primary 是候选里的首选挂牌：route_tier 最小的一层里 weight 最大的（同权重取 ID 最小，结果确定）。
// 只用于智能路由整组失败、引擎回调也拿不到归因时的兜底；网关自己选路仍按 pick 加权随机。
func (p *plan) primary() *Listing {
	if p.sorted && len(p.cands) > 0 {
		return p.cands[0]
	}
	var best *Listing
	for _, l := range p.cands {
		switch {
		case best == nil, p.tierOf(l) < p.tierOf(best):
			best = l
		case p.tierOf(l) == p.tierOf(best) && (p.weightOf(l) > p.weightOf(best) || p.weightOf(l) == p.weightOf(best) && l.ID < best.ID):
			best = l
		}
	}
	return best
}

// pick 在没试过的候选里取 route_tier 最小的一层，按 weight 加权随机（兜底层只排在末位）。
func (p *plan) pick() *Listing {
	if p.sticky != nil && !p.tried[p.sticky.ID] {
		return p.sticky
	}
	if p.sorted {
		for _, l := range p.cands {
			if !p.tried[l.ID] {
				return l
			}
		}
		return nil
	}
	minTier, found := 0, false
	for _, l := range p.cands {
		if p.tried[l.ID] {
			continue
		}
		if t := p.tierOf(l); !found || t < minTier {
			minTier, found = t, true
		}
	}
	if !found {
		return nil
	}
	var pool []*Listing
	total := 0
	for _, l := range p.cands {
		if !p.tried[l.ID] && p.tierOf(l) == minTier {
			pool = append(pool, l)
			total += p.weightOf(l)
		}
	}
	n := rand.IntN(total)
	for _, l := range pool {
		n -= p.weightOf(l)
		if n < 0 {
			return l
		}
	}
	return pool[len(pool)-1]
}

// smartPlan 算智能路由的候选集。exclude 不为空时把它排除（指定挂牌失败后的 smart 回退）。
func (x *exchange) smartPlan(exclude *Listing) (*plan, *apiErr) {
	if exclude == nil {
		return x.smartPlanEx(nil)
	}
	return x.smartPlanEx(map[int64]bool{exclude.ID: true})
}

// smartPlanEx 同 smartPlan，排除一组挂牌（自定义路由都失败后回落智能路由时排除已试过的）。
func (x *exchange) smartPlanEx(exclude map[int64]bool) (*plan, *apiErr) {
	if allow := x.c.Prefs.AllowSellers; allow != nil && len(allow) == 0 {
		return nil, errPrefAllowEmpty
	}
	all := x.sn.byModel[x.model.Code]
	if len(all) == 0 {
		return nil, errNoListing
	}
	keep := func(in []*Listing, f func(*Listing) bool) []*Listing {
		var out []*Listing
		for _, l := range in {
			if f(l) {
				out = append(out, l)
			}
		}
		return out
	}
	c := keep(all, func(l *Listing) bool { return !l.Blocked })
	if len(c) == 0 {
		return nil, errAllBlocked
	}
	uid := x.c.UserID
	c = keep(c, func(l *Listing) bool { return !l.OwnedBy(uid) })
	if len(c) == 0 {
		return nil, errOnlySelf
	}
	if x.officialOnly {
		c = keep(c, func(l *Listing) bool { return l.SourceTag == enum.SourceOfficial })
		if len(c) == 0 {
			return nil, x.c.noOfficialErr()
		}
	}
	if x.c.SelfOnly {
		// 只用自营挂牌：原厂货源与集中采购来的挂牌都是自营；同一套路由权重，不置顶不加权
		c = keep(c, func(l *Listing) bool { return l.SelfOperated })
		if len(c) == 0 {
			return nil, x.c.noSelfErr()
		}
	}
	// 路由偏好（放行和排除卖家、单价上限、只用不留存 / 不训练）；筛空时写明是哪一项
	var pe *apiErr
	if c, pe = x.prefFilter(c); pe != nil {
		return nil, pe
	}
	// 附加提示词：没开偏好时去掉 buyer 挂牌；开了偏好时去掉「输入 + 附加量」超出上下文长度的 buyer 挂牌（M4）。
	// 被这一道清空时返回 no_clean_listing，不悄悄放宽；指定挂牌（checkPinned）不经过这里。
	c = keep(c, func(l *Listing) bool { return x.overheadOK(l) })
	if len(c) == 0 {
		if x.c.AllowOverhead {
			return nil, errNoCleanContext
		}
		return nil, errNoClean
	}
	if x.giftMode {
		c = keep(c, func(l *Listing) bool { return l.SelfOperated })
		if len(c) == 0 {
			return nil, errGiftNoSelf
		}
	}
	// 先剔除已失败的挂牌，再优先原生协议和已声明的能力。否则唯一原生挂牌
	// 已失败时会把允许转换的备选一起筛掉。
	if len(exclude) > 0 {
		c = keep(c, func(l *Listing) bool { return !exclude[l.ID] })
		if len(c) == 0 {
			return nil, errNoListing
		}
	}
	// 无法转换的请求必须走原生协议。可转换时，只在能承接本次请求的挂牌里择优。
	if x.ct == enum.CallMessages && !x.g.ProtocolFallback {
		c = keep(c, func(l *Listing) bool { return l.Protocol == enum.ProtocolAnthropic })
		if len(c) == 0 {
			return nil, errNoNative
		}
	}
	if x.ct == enum.CallResponses && x.rsp != nil && x.rsp.convErr != nil {
		c = keep(c, x.rspNativeOK)
		if len(c) == 0 {
			return nil, x.rsp.convErr
		}
	}
	beforeFit := len(c)
	if c, pe = x.fitRequest(c, true); pe != nil {
		return nil, pe
	}
	if x.ct == enum.CallResponses {
		if native := keep(c, func(l *Listing) bool { return l.ResponsesNative }); len(native) > 0 {
			c = native
		}
	}
	p := &plan{cands: c, prices: c, tried: map[int64]bool{}, deferred: len(c) < beforeFit}
	// /v1/responses 直通时由网关按挂牌 ID 定向（不交给引擎组内选路），每次都确知用的是哪个挂牌
	// 放行名单开启后始终定向，避免引擎按组选择快照以外的新卖家。
	p.restricted = x.c.Prefs.AllowSellers != nil || len(c) != len(all) || x.ct == enum.CallResponses && c[0].ResponsesNative
	// 买家选了排序方式时由网关按顺序定向（Key 级自定义路由不经过这里，优先级与权重优先于排序）
	wIn, wOut := int64(3), int64(1)
	sortMode := x.effectiveSort() // 模型名后缀可以覆盖本次请求的排序方式
	if sortMode == apikey.SortPrice {
		wIn, wOut = x.g.compositeWeights(x.ctx)
	}
	if sortCands(c, sortMode, wIn, wOut) {
		p.sorted, p.restricted = true, true
	}
	// 带工具的请求，把工具调用正确率明显偏低的挂牌排到最后（由网关定向，不交给引擎组内选）
	if x.caps.tools {
		if weak := weakTools(c, x.g.setInt(x.ctx, "tool_ok_min_calls", 50), x.g.setInt(x.ctx, "tool_ok_demote_ppm", 970_000)); weak != nil {
			p.demote, p.restricted = weak, true
			if p.sorted {
				sort.SliceStable(c, func(i, j int) bool { return !weak[c[i].ID] && weak[c[j].ID] })
			}
		}
	}
	p.group = !p.restricted
	return p, nil
}

// fitRequest 先按卖家声明的长度筛选，再考虑协议、已核实能力等偏好。
// 自定义路由保留买家设定的协议间优先级。
func (x *exchange) fitRequest(c []*Listing, smart bool) ([]*Listing, *apiErr) {
	c, e := limitFilter(c, x.ct, x.inCount, x.reqMax)
	if e != nil {
		return nil, e
	}
	if smart && x.ct == enum.CallMessages && x.g.ProtocolFallback {
		native := keepL(c, func(l *Listing) bool {
			return l.Protocol == enum.ProtocolAnthropic && x.caps.unsupported(l) == nil
		})
		if len(native) > 0 {
			c = native
		}
	}
	return capFilter(c, x.caps)
}

// defaultPlan 是这把 Key 对该模型的默认选路：配置了自定义路由用 customPlan，否则平台智能路由。exclude 是要排除的挂牌
// （「模型@短码」指定失败后 X-ST-Fallback: smart 回落时排除指定的那个）。
func (x *exchange) defaultPlan(exclude map[int64]bool) (*plan, *apiErr) {
	if rt := x.c.Routes[x.model.Code]; rt != nil {
		return x.customPlan(rt, exclude)
	}
	return x.smartPlanEx(exclude)
}

// customPlan 按 Key 级自定义路由算候选：只在买家选的挂牌里，按优先级、权重选（「Key 级自定义路由」）。
// 硬约束照样生效、冲突的挂牌直接跳过：网关快照里没有（已下架、暂停、引擎未生效、模型停用）、拦截名单、本人的挂牌（含平台采购挂牌的供应商本人）、
// 只用官方直连、只用自营、赠送余额只用于自营、/v1/messages 不回落时只用 Anthropic 协议、buyer 挂牌输入 + 附加量超出上下文。
// 附加提示词偏好 allow_overhead 不限制自定义路由（与「模型@短码」相同，买家明确选的）。卖家等级「观察」不改买家设的权重。
// 一个都不剩时：fallback = smart 走平台智能路由（同一个 exclude），none 返回 503。
func (x *exchange) customPlan(rt *apikey.RouteModel, exclude map[int64]bool) (*plan, *apiErr) {
	if allow := x.c.Prefs.AllowSellers; allow != nil && len(allow) == 0 {
		return nil, errPrefAllowEmpty
	}
	if len(rt.Targets) == 0 {
		return x.smartPlanEx(exclude) // 只配了跨模型回退链，本模型照常智能路由
	}
	p := &plan{custom: true, restricted: true, fallbackSmart: rt.FallbackSmart(), tried: map[int64]bool{},
		prio: map[int64]int{}, wt: map[int64]int{}}
	uid := x.c.UserID
	blockedByAllow := false
	for _, t := range rt.Targets {
		l := x.sn.byID[t.ListingID]
		switch {
		case l == nil, l.ModelCode != x.model.Code, exclude[t.ListingID], p.prio[t.ListingID] != 0:
		case l.Blocked, l.OwnedBy(uid):
		case x.officialOnly && l.SourceTag != enum.SourceOfficial:
		case x.c.SelfOnly && !l.SelfOperated, x.giftMode && !l.SelfOperated:
		case x.ct == enum.CallMessages && l.Protocol != enum.ProtocolAnthropic && !x.g.ProtocolFallback:
		case x.ct == enum.CallResponses && !x.rspNativeOK(l):
		case l.OverheadBearer == enum.OverheadBuyer && x.model.ContextLength > 0 && x.inCount+l.OverheadIn > x.model.ContextLength:
		case !x.prefOK(l): // 与路由偏好（放行和排除卖家、单价上限、不留存 / 不训练）冲突
			if allow := x.c.Prefs.AllowSellers; allow != nil && !allow[l.RouteSellerID] {
				blockedByAllow = true
			}
		default:
			p.cands = append(p.cands, l)
			p.prio[l.ID], p.wt[l.ID] = max(t.Priority, 1), max(t.Weight, 1)
		}
	}
	var capErr *apiErr
	if len(p.cands) > 0 {
		beforeFit := len(p.cands)
		p.cands, capErr = x.fitRequest(p.cands, false)
		p.deferred = len(p.cands) < beforeFit
	}
	if len(p.cands) == 0 {
		if rt.FallbackSmart() {
			return x.smartPlanEx(exclude)
		}
		if capErr != nil {
			return nil, capErr
		}
		if blockedByAllow {
			return nil, errPrefAllowUnavailable
		}
		return nil, errCustomNone
	}
	p.prices = p.cands
	return p, nil
}

// overheadOK 判断智能路由能否选这个挂牌（附加提示词那一道）：seller 挂牌总能选；buyer 挂牌要买家开了账号级偏好，
// 且模型声明了上下文长度时平台计数 + 附加量不超过它（平台计数被跳过时 inCount 是已计入的下限）。
func (x *exchange) overheadOK(l *Listing) bool {
	if l.OverheadBearer != enum.OverheadBuyer {
		return true
	}
	if !x.c.AllowOverhead {
		return false
	}
	return x.model.ContextLength <= 0 || x.inCount+l.OverheadIn <= x.model.ContextLength
}

// ---- 转发 ----

// target 是一次尝试的去向：listing 为空表示用统一模型名（引擎组内选路）。
type target struct {
	listing    *Listing
	pinned     bool
	generation uint64
	trial      bool
	shared     *lineSnapshot
}

func (x *exchange) replayWindowOpen() bool {
	return x.ctx.Err() == nil && x.g.now().Sub(x.start) < replayBudget
}

func (x *exchange) forwardLoop(pl *plan, engineKey string) {
	var previous *apiErr
	smartUsed := false // 已经换过一次方案（指定挂牌 → 默认选路，或自定义路由 → 智能路由）；只换一次
	cur := pl
	modelAttempt := 0 // 当前模型上的尝试次数（换备用模型后重新计，网关层重试上限按模型算）
	for attempt := 0; ; {
		if e := x.checkLiveListings(cur); e != nil {
			// 尚未向引擎发请求，替换失效方案不消耗重试次数，也不生成额外账单。
			if e == errAllBlocked {
				// 自定义转智能后，若智能首选在发出前失效，仍可在智能范围内重选。
				if x.pinned == nil && cur.canReplan() {
					if np, ok := x.switchPlan(func() (*plan, *apiErr) { return x.remainingPlan(cur) }); ok {
						smartUsed, cur = smartUsed || cur.custom && !np.custom, np
						continue
					}
				}
				if np, ok := x.nextModelPlan("model_unavailable", x.rebudget); ok {
					cur, smartUsed, modelAttempt = np, false, 0
					continue
				}
			}
			if attempt == 0 {
				x.reject(e)
			} else {
				writeErr(x.w, x.st, e, x.reqID)
			}
			return
		}
		callID := x.reqID
		if attempt > 0 {
			// 重算价格和实时复核也耗时，发出下一次尝试前再次检查累计等待时间。
			if !x.replayWindowOpen() {
				if x.ctx.Err() == nil {
					writeErr(x.w, x.st, previous, x.reqID)
				}
				return
			}
			callID = x.reqID + "." + strconv.Itoa(attempt)
		}
		t := x.selectLine(cur, nil)
		if !cur.group && t.listing == nil {
			x.reject(errNoListing)
			return
		}
		x.tpmRelease = nil
		fail := x.attempt(t, cur, callID, attempt, engineKey)
		if fail == nil {
			return
		}
		previous = fail.err
		attempt++
		modelAttempt++
		// 只在还没向买家写出任何字节时切换；请求体 ≤ replay_max_bytes；首字节前累计 ≤ 20 秒
		replayOK := !x.committed && fail.retryable && int64(x.rawSize) <= x.g.setInt(x.ctx, "replay_max_bytes", 1<<20) &&
			x.replayWindowOpen()
		canReplay := replayOK && modelAttempt < maxGatewayAttempts
		switch {
		case !canReplay:
		case cur.pinned != nil && x.fallbackSmart && !smartUsed:
			// 指定挂牌失败 + X-ST-Fallback: smart：改走这把 Key 的默认选路一次（配置了自定义路由用它，否则智能路由；排除失败的挂牌）
			np, ok := x.switchPlan(func() (*plan, *apiErr) { return x.defaultPlan(map[int64]bool{cur.pinned.ID: true}) })
			if ok {
				smartUsed, cur = true, np
				cur.pinned = nil
				continue
			}
		case cur.pinned == nil && !cur.group && (cur.custom || !smartUsed):
			// 在当前层里先换挂牌，再排除已试项，重算同一模型的下一批候选。
			if cur.pick() != nil {
				continue
			}
			if !smartUsed && cur.canReplan() {
				if np, ok := x.switchPlan(func() (*plan, *apiErr) { return x.remainingPlan(cur) }); ok {
					smartUsed, cur = cur.custom && !np.custom, np
					continue
				}
			}
		}
		// 本模型都试过仍是可重试的失败：按跨模型回退链换备用模型（重新预检余额；同样受全部约束）
		if replayOK && cur.pinned == nil {
			if np, ok := x.nextModelPlan("model_failed", x.rebudget); ok {
				cur, smartUsed, modelAttempt = np, false, 0
				continue
			}
		}
		if !x.committed {
			writeErr(x.w, x.st, fail.err, x.reqID)
		}
		return
	}
}

// attemptFail 是一次尝试失败（还没有向买家写出字节，或已经写出但中途出错）。
type attemptFail struct {
	err       *apiErr
	retryable bool
}

func (x *exchange) buildBody(t target, p *plan) ([]byte, error) {
	if x.ct == enum.CallResponses {
		return x.buildResponsesBody(t)
	}
	out := make(map[string]json.RawMessage, len(x.body)+2)
	for k, v := range x.body {
		if !stripKey(k) {
			out[k] = v
		}
	}
	model := x.model.Code
	if t.listing != nil {
		model = t.listing.Ext // 方案 A：model 写挂牌 ID，引擎定向到该 deployment（V18）
		out["num_retries"] = json.RawMessage("0")
	}
	mb, _ := json.Marshal(model)
	out["model"] = mb
	if x.ct == enum.CallChat && x.stream {
		so := map[string]json.RawMessage{}
		if raw, ok := x.body["stream_options"]; ok {
			_ = json.Unmarshal(raw, &so)
		}
		so["include_usage"] = json.RawMessage("true")
		b, _ := json.Marshal(so)
		out["stream_options"] = b
	}
	if x.capped != nil {
		out[x.model.MaxTokensKey] = json.RawMessage(strconv.FormatInt(*x.capped, 10))
	}
	_ = p
	return json.Marshal(out)
}

// attempt 发一次请求并把结果写给买家。返回 nil 表示已经处理完（成功或已写出错误）；返回 attemptFail 表示还没写出任何字节。
func (x *exchange) attempt(t target, p *plan, callID string, attempt int, engineKey string) *attemptFail {
	g := x.g
	m := x.baseMeter(callID, attempt)
	if x.pinned != nil && !t.pinned {
		m.RouteReceipt.FallbackReason = "pinned_failure"
	}
	m.Restricted = t.listing != nil && !t.pinned
	inC := x.inCount
	m.InCount, m.CountSkipped = &inC, x.inSkip
	m.InUncalibrated = x.inUncal
	result := "" // 指标结果标签（在出错处判定的；空 = 按 m 的终态归类）
	defer func() {
		m.EndedAt = g.now()
		g.observeLine(t, m)
		if attempt == 0 {
			// 路由份额（只记首次尝试；指定挂牌没有候选集，不记）；异步一次 Redis 管道，不拖慢请求
			if len(p.cands) > 0 && g.rdb != nil && x.ctx.Value(noStatsKey{}) == nil {
				go g.recordRoute(context.WithoutCancel(x.ctx), x.start, p.cands, m.ListingID)
			}
		}
		if m.StatusCode == http.StatusOK && m.ErrorCode == "" && !m.ClientDisconnect && m.ListingID != 0 {
			x.rememberAffinity(m.ListingID) // 缓存亲和记实际用的挂牌
		}
		g.meters.Publish(context.WithoutCancel(x.ctx), m)
		x.noteTPMOutput(m)
		attemptsByResult.Inc(attemptResult(m, result))
		if m.TTFTMs != nil {
			observeTTFT(x.ct, *m.TTFTMs)
		}
	}()

	if x.ct == enum.CallResponses {
		x.rspPrepAttempt(t, p) // 定下这次直通还是转换（引擎路径跟着改）
	}
	body, err := x.buildBody(t, p)
	if err != nil {
		m.StatusCode, m.ErrorCode = 500, string(httpx.CodeUpstreamError)
		return &attemptFail{err: errUpstream}
	}
	actx, cancel := context.WithTimeout(x.ctx, g.tMax)
	defer cancel()
	req, err := http.NewRequestWithContext(actx, http.MethodPost, g.engine+x.path, bytes.NewReader(body))
	if err != nil {
		m.StatusCode, m.ErrorCode = 500, string(httpx.CodeUpstreamError)
		return &attemptFail{err: errUpstream}
	}
	// 请求头只保留白名单；丢弃客户端全部 x-litellm-*，注入网关生成的 call id
	req.Header.Set("Authorization", "Bearer "+engineKey)
	req.Header.Set("Content-Type", "application/json")
	if a := x.r.Header.Get("Accept"); a != "" {
		req.Header.Set("Accept", a)
	}
	if x.ct == enum.CallMessages {
		for _, h := range []string{"anthropic-version", "anthropic-beta"} {
			if v := x.r.Header.Get(h); v != "" {
				req.Header.Set(h, v)
			}
		}
	}
	req.Header.Set(engine.HeaderCallID, callID)

	resp, err := g.hc.Do(req)
	if err != nil {
		if x.r.Context().Err() != nil {
			m.ClientDisconnect, m.StatusCode, m.ErrorCode = true, 499, "client_disconnected"
			x.committed = true // 客户端已断开，不再写任何东西
			return nil
		}
		g.log.Warn("gateway: engine request failed", "request_id", callID, "err", err)
		result = dialErrorResult(err)
		m.StatusCode, m.ErrorCode = 502, string(httpx.CodeUpstreamError)
		return &attemptFail{err: errUpstream, retryable: true}
	}
	defer resp.Body.Close()
	ttfb := g.now().Sub(x.start).Milliseconds()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		ge := engine.TranslateError(resp.StatusCode, raw)
		x.logEngineError(callID, ge)
		e := fromGateway(ge)
		m.StatusCode, m.ErrorCode = e.Status, string(e.Code)
		result = engineErrorResult(resp.StatusCode, ge)
		// O1：失败也记到挂牌上（引擎回了 x-litellm-model-id 用它，否则用指定 / 受限选路的挂牌），否则 listing_stats_5m 只有成功、
		// 成功率降权与 low_success 暂停对「上游挂了」「卖家代理挂了」都不生效。引擎侧的预算熔断、引擎 Key 不同步不是挂牌的问题，不记。
		if !ge.BudgetExceeded && !ge.Alert {
			if lst := failedListing(x, resp.Header.Get(engine.HeaderModelID), t); lst != nil {
				m.ListingID = lst.ID
				snapOverhead(m, lst)
			} else if t.listing == nil && p.group && (resp.StatusCode == http.StatusTooManyRequests || e.Status >= 500) {
				// 智能路由整组失败：引擎没说试了哪个挂牌。入账时按引擎失败回调归因，拿不到再归到首选挂牌；
				// 买家侧错误（4xx）不反映挂牌质量，不归因。
				m.GroupFailed = true
				if l := p.primary(); l != nil {
					m.FallbackListingID = l.ID
				}
			}
		}
		// 按翻译后的错误判断能否换挂牌：上游 401 / 403、超时 408 已翻成上游故障（502），与 5xx 一样换下一个挂牌
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusNotFound || resp.StatusCode >= 500 || e.Status >= 500
		return &attemptFail{err: e, retryable: retry}
	}

	if attempt == 0 {
		// 引擎开销只取首次尝试：重试时「网关总耗时」里含前几次失败尝试的上游时间
		observeEngineOverhead(resp.Header, time.Duration(ttfb)*time.Millisecond)
	}

	// 选中的挂牌（响应头 x-litellm-model-id）
	lst := x.listingFromHeader(resp.Header.Get(engine.HeaderModelID))
	if lst == nil && t.listing != nil {
		lst = t.listing
	}
	if lst != nil {
		m.ListingID = lst.ID
		m.ProtocolConverted = x.ct == enum.CallMessages && lst.Protocol != enum.ProtocolAnthropic ||
			x.ct == enum.CallResponses && !x.rsp.native
		snapOverhead(m, lst)
	}
	m.EngineCostRaw = truncate(resp.Header.Get(engine.HeaderResponseCost), 64)

	if x.ct == enum.CallResponses {
		return x.relayResponses(resp, lst, m, ttfb)
	}
	if x.stream && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return x.relayStream(resp, lst, m, ttfb)
	}
	return x.relayBody(resp, lst, m, ttfb)
}

// failedListing 是失败尝试要记到哪个挂牌：引擎响应头 x-litellm-model-id 优先（组内选路时引擎选中的 deployment），
// 其次是这次尝试定向的挂牌（指定挂牌、受限选路）；都没有返回 nil（组内选路且引擎没回挂牌，无法归因）。
func failedListing(x *exchange, header string, t target) *Listing {
	if l := x.listingFromHeader(header); l != nil {
		return l
	}
	return t.listing
}

func (x *exchange) logEngineError(callID string, ge engine.GatewayError) {
	g := x.g
	attrs := []any{"request_id", callID, "engine_status", ge.EngineStatus, "engine_type", ge.EngineType, "code", ge.Code}
	attrs = append(attrs, g.engineMessageAttrs(ge.Internal)...)
	switch {
	case ge.BudgetExceeded:
		// 业务库显示余额充足却被引擎熔断：max_budget 与账本脱节（错误翻译表）
		if x.c.Cash >= g.setInt(x.ctx, settings.MinBalance, 10_000) {
			g.log.Error("gateway: alert: engine budget exceeded while ledger has balance", append(attrs, "user_id", ids.Format(ids.User, x.c.UserID))...)
			return
		}
	case ge.Alert:
		g.log.Error("gateway: alert: engine rejected buyer engine key", append(attrs, "user_id", ids.Format(ids.User, x.c.UserID))...)
		if inv, ok := g.keys.(invalidator); ok {
			inv.Invalidate(x.c.UserID)
		}
		return
	}
	g.log.Warn("gateway: engine error", attrs...)
}

// engineMessageKinds 是引擎 / 上游错误原文的分类（按出现顺序匹配小写原文，取第一个）。
var engineMessageKinds = []struct{ kind, sub string }{
	{"rate_limit", "rate limit"}, {"rate_limit", "ratelimit"}, {"rate_limit", "too many requests"},
	{"budget", "budget"}, {"auth", "api key"}, {"auth", "authentication"}, {"auth", "unauthorized"}, {"auth", "permission"},
	{"context_length", "context length"}, {"context_length", "context_length"}, {"context_length", "maximum context"},
	{"content_policy", "content policy"}, {"content_policy", "content_filter"}, {"content_policy", "content management"},
	{"content_policy", "safety"}, {"content_policy", "inappropriate"},
	{"timeout", "timeout"}, {"timeout", "timed out"}, {"connection", "connection"}, {"connection", "connect"},
	{"not_found", "not found"}, {"not_found", "does not exist"}, {"bad_request", "invalid"}, {"bad_request", "validation"},
	{"overloaded", "overloaded"}, {"overloaded", "unavailable"}, {"internal", "internal"},
}

// engineMessageAttrs 是引擎错误原文的日志字段：只记分类、长度与 HMAC（便于同类错误对上号），不记原文——
// LiteLLM 与上游的报错常常引用请求内容（参数校验、上游自己的内容审核），禁止将原文写入日志。
func (g *Gateway) engineMessageAttrs(msg string) []any {
	if msg == "" {
		return nil
	}
	low := strings.ToLower(msg)
	kind := "other"
	for _, k := range engineMessageKinds {
		if strings.Contains(low, k.sub) {
			kind = k.kind
			break
		}
	}
	attrs := []any{"engine_message_kind", kind, "engine_message_len", len(msg)}
	if k := g.keyer(); k != nil {
		attrs = append(attrs, "engine_message_mac", k.MAC("engine_message", []byte(msg))[:16])
	}
	return attrs
}

func (x *exchange) listingFromHeader(v string) *Listing {
	if v == "" {
		return nil
	}
	id, err := ids.Parse(ids.Listing, v)
	if err != nil {
		return nil
	}
	if l := x.sn.byID[id]; l != nil {
		return l
	}
	// 快照里没有（刚被暂停等）：直接查一次，仍然要给出短码与来源
	var l Listing
	err = x.g.db.QueryRow(x.ctx, `SELECT id, short_code, model_code, seller_id, protocol, source_tag, overhead_bearer, COALESCE(overhead_in_tokens, 0),
		COALESCE(overhead_min_tokens, overhead_in_tokens, 0)
		FROM listings WHERE id = $1`, id).
		Scan(&l.ID, &l.ShortCode, &l.ModelCode, &l.SellerID, &l.Protocol, &l.SourceTag, &l.OverheadBearer, &l.OverheadIn, &l.OverheadMin)
	if err != nil {
		return nil
	}
	l.Ext = v
	return &l
}

// writeHeaders 写响应头白名单：上游与引擎自带的头全部丢弃。
func (x *exchange) writeHeaders(contentType string, lst *Listing, status int) {
	h := x.w.Header()
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	if lst != nil {
		h.Set("X-ST-Listing", lst.ShortCode)
		if lst.PriceID > 0 {
			h.Set("X-ST-Price-Id", ids.Format(ids.ListingPrice, lst.PriceID))
		}
		h.Set("X-ST-Source", enum.SourceTag(lst.SourceTag).Code())
		if x.ct == enum.CallMessages && lst.Protocol != enum.ProtocolAnthropic {
			h.Set("X-ST-Protocol-Converted", "1")
		}
	}
	if x.ct == enum.CallResponses && x.rsp != nil && !x.rsp.native {
		h.Set("X-ST-Protocol-Converted", "1") // /v1/responses 由网关转成 chat/completions
	}
	if x.capped != nil {
		h.Set("X-ST-Max-Tokens-Capped", strconv.FormatInt(*x.capped, 10))
	}
	if x.affinity != "" {
		// 亲和挂牌失败后换了别的挂牌，对买家就是没命中
		v := x.affinity
		if v == "hit" && (lst == nil || lst.ID != x.affListing) {
			v = "miss"
		}
		h.Set("X-ST-Affinity", v)
	}
	if x.fbFrom != "" {
		h.Set("X-ST-Model-Fallback", x.model.Code) // 实际用的备用模型
	}
	x.w.WriteHeader(status)
	x.committed = true
}

// relayBody 处理非流式响应：上限 max_response_mb，读 usage、数输出。
func (x *exchange) relayBody(resp *http.Response, lst *Listing, m *Meter, ttfb int64) *attemptFail {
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
	if enum.IsEmbedLike(x.ct) {
		return x.relayEmbed(resp, lst, m, ttfb, b) // 只读输入用量、输出记 0（embed.go）
	}
	if u, ok := engine.ReadBodyUsage(b); ok {
		fillUsage(m, u)
	}
	cnt := newOutCounter(x.model.Coef)
	cnt.tc, cnt.jc = x.newToolCheck(), x.newJSONCheck()
	if x.ct == enum.CallMessages {
		countMessagesOutput(cnt, b)
	} else {
		countChatOutput(cnt, b)
	}
	setOutCount(m, cnt)
	m.TTFTMs = &ttfb
	// 非流式输出整段查完再返回；命中扣下响应（400，不可重试，按实际用量计费）
	if x.cs != nil {
		texts := chatBodyTexts(b)
		if x.ct == enum.CallMessages {
			texts = []csDelta{{text: messagesBodyText(b)}}
		}
		if f := x.checkOutputBody(texts, lst, m); f != nil {
			return f
		}
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	b = x.clean.cleanBody(b, x.ct == enum.CallMessages)
	if nb, ch := usageAdjustOf(m, lst).adjustJSON(b, x.ct == enum.CallMessages); ch { // 卖家承担的附加量不出现在买家看到的 usage 里
		b = nb
	}
	x.writeHeaders(ct, lst, http.StatusOK)
	if _, err := x.w.Write(b); err != nil {
		m.ClientDisconnect = true
	}
	m.StatusCode, m.ContentForwarded = http.StatusOK, len(b) > 0
	return nil
}

// setOutCount 写输出侧平台计数：可见输出合计、其中的可见推理、是否计数不全、是否校准。
func setOutCount(m *Meter, cnt *outCounter) {
	out := cnt.Tokens()
	m.OutCount = &out
	if r := cnt.Reasoning(); r > 0 {
		m.OutReasoning = &r
	}
	m.CountSkipped = m.CountSkipped || cnt.Skipped()
	m.OutUncalibrated = !cnt.Calibrated()
	setToolCounts(m, cnt.tc)
	m.JSONOut = cnt.jc.result()
}

func fillUsage(m *Meter, u engine.Usage) {
	m.UsageSeen = true
	m.UpstreamIn, m.UpstreamOut = i64(u.InputTokens), i64(u.OutputTokens)
	m.UpstreamCacheRead, m.UpstreamCacheWrt, m.UpstreamReasoning = i64(u.CacheReadTokens), i64(u.CacheWriteTokens), i64(u.ReasoningTokens)
}

// ---- 流式 ----

// sseReader 按 SSE 规则切事件，保留原始字节以便原样转发；单个事件超过 maxEvent 字节返回 errChunkTooLarge。
type sseReader struct {
	br       *bufio.Reader
	maxEvent int
}

var errChunkTooLarge = errors.New("gateway: stream chunk too large")

type sseEvent struct {
	raw   []byte
	event string
	data  []byte
}

// SSE 注释和心跳不构成首帧，仍允许按原路由约束重试。
func (ev *sseEvent) heartbeat() bool {
	return ev.event == "ping" || (ev.event == "" && len(bytes.TrimSpace(ev.data)) == 0)
}

func (s *sseReader) next() (*sseEvent, error) {
	ev := &sseEvent{}
	var data [][]byte
	for {
		line, err := s.br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, errChunkTooLarge
		}
		if len(line) > 0 {
			ev.raw = append(ev.raw, line...)
			if len(ev.raw) > s.maxEvent {
				return nil, errChunkTooLarge
			}
			t := bytes.TrimRight(line, "\r\n")
			switch {
			case len(t) == 0:
				if len(ev.raw) > len(line) { // 事件结束
					ev.data = bytes.Join(data, []byte("\n"))
					return ev, nil
				}
				ev.raw = ev.raw[:0] // 多余的空行
			case bytes.HasPrefix(t, []byte("data:")):
				data = append(data, bytes.TrimPrefix(bytes.TrimPrefix(t, []byte("data:")), []byte(" ")))
			case bytes.HasPrefix(t, []byte("event:")):
				ev.event = strings.TrimSpace(string(t[len("event:"):]))
			}
		}
		if err != nil {
			if len(bytes.TrimSpace(ev.raw)) > 0 {
				ev.data = bytes.Join(data, []byte("\n"))
				if !bytes.HasSuffix(ev.raw, []byte("\n\n")) {
					ev.raw = append(bytes.TrimRight(ev.raw, "\r\n"), '\n', '\n')
				}
				return ev, nil
			}
			return nil, err
		}
	}
}

// relayStream 逐片转发：
//   - 首个事件到达前不写状态行：首个事件就是错误分片时还能按受限选路重试。
//   - 错误分片（chat 的 data: {"error":…}、messages 的 event: error）替换为平台统一错误体，原文只进日志，然后结束。
//   - chat：买家没要 include_usage 时吞掉末尾只有 usage 的分片。
//   - 单个分片 ≤ max_chunk_kb、总量 ≤ max_stream_mb，超限断开；空闲超时断开；客户端断开取消上游。
func (x *exchange) relayStream(resp *http.Response, lst *Listing, m *Meter, ttfb int64) *attemptFail {
	uadj := usageAdjustOf(m, lst) // 卖家承担的附加量不出现在买家看到的 usage 里（2026-11-24）
	g := x.g
	maxChunk := int(g.setInt(x.ctx, "max_chunk_kb", 1024) << 10)
	maxTotal := g.setInt(x.ctx, "max_stream_mb", 64) << 20
	rd := &sseReader{br: bufio.NewReaderSize(resp.Body, maxChunk+16), maxEvent: maxChunk}
	su := engine.NewStreamUsage(x.ct)
	cnt := newOutCounter(x.model.Coef)
	if raw := x.body["n"]; x.ct == enum.CallChat && len(raw) > 0 {
		_ = json.Unmarshal(raw, &cnt.expected)
	}
	cnt.tc, cnt.jc = x.newToolCheck(), x.newJSONCheck()
	rc := http.NewResponseController(x.w)
	activeStreams.Inc()
	defer activeStreams.Dec()
	og := x.newOutGuard(m, lst) // 流式输出检查（词库逐增量同步、护栏异步分段）；nil = 不查
	defer og.close()

	// 空闲超时：两个事件之间超过 idleTimeout 即断开上游
	idle := time.AfterFunc(g.idleTimeout, func() { resp.Body.Close() })
	defer idle.Stop()
	resetIdle := func() { idle.Reset(g.idleTimeout) }

	var total int64
	first := true
	finish := func(status int, code string) {
		setOutCount(m, cnt)
		if u, ok := su.Result(); ok {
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
		h.Set("X-Accel-Buffering", "no") // 关 Nginx 缓冲
		x.writeHeaders("text/event-stream; charset=utf-8", lst, http.StatusOK)
		_ = rc.Flush()
	}
	// safetyStop 是内容安全中断：还没写出状态行时返回 JSON 错误（不可重试），否则写错误分片后结束、断开上游。
	safetyStop := func(o *csOutcome, first bool) *attemptFail {
		og.apply(o, !first)
		if first {
			finish(o.err.Status, string(o.err.Code))
			return &attemptFail{err: o.err}
		}
		_, _ = x.w.Write(streamErrorEvent(x.st, o.err, x.reqID))
		_ = rc.Flush()
		finish(http.StatusOK, string(o.err.Code))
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
				if o := og.Finish(); o != nil { // 上游没发 [DONE] / message_stop 就结束：同样先查最后一段
					return safetyStop(o, first)
				}
				if !first && cnt.streamFinished() {
					finish(http.StatusOK, "")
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
			_, _ = x.w.Write(streamErrorEvent(x.st, errUpstream, x.reqID))
			_ = rc.Flush()
			finish(http.StatusOK, string(httpx.CodeUpstreamError))
			return nil
		}
		resetIdle()
		total += int64(len(ev.raw))
		if total > maxTotal {
			m.responseLimit = true
			g.log.Warn("gateway: stream too large", "request_id", m.RequestID)
			if first {
				finish(502, string(httpx.CodeUpstreamError))
				return &attemptFail{err: errUpstream}
			}
			_, _ = x.w.Write(streamErrorEvent(x.st, errUpstream, x.reqID))
			_ = rc.Flush()
			finish(http.StatusOK, string(httpx.CodeUpstreamError))
			return nil
		}
		sev := engine.SSEEvent{Event: ev.event, Data: ev.data}
		if ge, isErr := engine.TranslateStreamError(sev); isErr || ev.event == "error" {
			if !isErr {
				ge = engine.TranslateError(http.StatusInternalServerError, ev.data)
			}
			x.logEngineError(m.RequestID, ge)
			e := fromGateway(ge)
			if first {
				finish(e.Status, string(e.Code))
				return &attemptFail{err: e, retryable: e.Status == http.StatusTooManyRequests || e.Status >= 500}
			}
			_, _ = x.w.Write(streamErrorEvent(x.st, e, x.reqID))
			_ = rc.Flush()
			finish(http.StatusOK, string(e.Code))
			return nil
		}
		if first && ev.heartbeat() {
			continue
		}
		terminal := bytes.Equal(bytes.TrimSpace(ev.data), []byte("[DONE]")) || ev.event == "message_stop"
		if terminal && (first || len(cnt.choices) < cnt.expected) {
			if first {
				finish(502, string(httpx.CodeUpstreamError))
				return &attemptFail{err: errUpstream, retryable: true}
			}
			_, _ = x.w.Write(streamErrorEvent(x.st, errUpstream, x.reqID))
			_ = rc.Flush()
			finish(http.StatusOK, string(httpx.CodeUpstreamError))
			return nil
		}
		su.Feed(sev)
		forward := true
		hasContent := false
		if x.ct == enum.CallMessages {
			hasContent = countMessagesEvent(cnt, ev.data)
			if d := bytes.TrimSpace(ev.data); len(d) > 0 && d[0] == '{' {
				nd, changed := x.clean.cleanMessagesEvent(d)
				if ad, ch := uadj.adjustJSON(nd, true); ch {
					nd, changed = ad, true
				}
				if changed {
					ev.raw = sseFrame(ev.event, nd)
				}
			}
		} else if d := bytes.TrimSpace(ev.data); len(d) > 0 && d[0] == '{' {
			hasContent = countChatChunk(cnt, d)
			if nd, keep, changed := x.clean.cleanChatChunk(d, x.wantUse); !keep {
				forward = false
			} else {
				if ad, ch := uadj.adjustJSON(nd, false); ch {
					nd, changed = ad, true
				}
				if changed {
					ev.raw = sseFrame("", nd)
				}
			}
		}
		// 写出这个事件之前——文本增量先过词库（命中则这个事件不写），取回护栏结论；结束事件前做结束前检查
		if og != nil {
			var o *csOutcome
			if d := bytes.TrimSpace(ev.data); len(d) > 0 && d[0] == '{' {
				if x.ct == enum.CallMessages {
					o = og.Feed(0, messagesEventDelta(d))
				} else {
					for _, cd := range chatChunkDeltas(d) {
						if o = og.Feed(cd.idx, cd.text); o != nil {
							break
						}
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
				return safetyStop(o, first)
			}
		}
		if !forward {
			continue
		}
		if first {
			commit()
			first = false
		}
		if hasContent && !m.ContentForwarded {
			m.ContentForwarded = true
			t := x.g.now().Sub(x.start).Milliseconds()
			m.TTFTMs = &t
		}
		if _, err := x.w.Write(ev.raw); err != nil {
			m.ClientDisconnect = true
			finish(499, "client_disconnected")
			return nil
		}
		if err := rc.Flush(); err != nil {
			m.ClientDisconnect = true
			finish(499, "client_disconnected")
			return nil
		}
		if terminal {
			finish(http.StatusOK, "")
			return nil
		}
	}
}

// sseFrame 重新拼一个 SSE 事件（改写过 data 时用；只保留 event 行与 data 行）。
func sseFrame(event string, data []byte) []byte {
	var b []byte
	if event != "" {
		b = append(append(append(b, "event: "...), event...), '\n')
	}
	b = append(append(b, "data: "...), data...)
	return append(b, '\n', '\n')
}

func dropKey(obj json.RawMessage, key string) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(obj, &m) != nil {
		return obj, false
	}
	if _, ok := m[key]; !ok {
		return obj, false
	}
	delete(m, key)
	b, _ := json.Marshal(m)
	return b, true
}

func ceilDiv(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	return (a + b - 1) / b
}
