package playground

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/redisx"
)

// 发一轮：POST /api/console/playground/chat
//
//	请求 {model, expected_price_id?, system?, messages:[{role:user|assistant, content}], temperature?, top_p?, max_tokens?, ref?}
//	  model 可以是统一模型名，也可以是「模型名@短码」指定挂牌（与外部调用同一写法）；ref 是前端起的追踪号（写进 X-Request-Id）。
//	校验失败、没开通、限频在发出前直接返回 JSON 错误；之后一律 200 + text/event-stream，事件：
//	  start  {request_id, listing, source, model, max_tokens_capped}    网关已选好挂牌、开始出字
//	  delta  {c, r}                                                     正文增量 c；思考内容增量 r（有的模型有）
//	  done   {request_id, listing, source, status, ttft_ms, total_ms, usage, finish_reason, est_cost_micros}
//	  error  {status, code, message, fix, help, request_id, total_ms, partial}   网关拒绝或中途出错（partial = 已经出过字）
//	est_cost_micros 是按本次命中的价格版本 × 本轮 usage 的预估（不含 buyer 承担挂牌的每次固定成本），以用量明细为准；
//	前端随后用 GET /api/console/playground/charges 换成实际入账金额。

const (
	usageTag       = "playground" // 用量标签（X-ST-Tag），买家在用量明细按它筛选
	maxMessages    = 100
	maxTotalRunes  = 200_000
	maxSystemRunes = 20_000
	innerTimeout   = 5 * time.Minute
)

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatReq struct {
	ExpectedPriceID string    `json:"expected_price_id"`
	Model           string    `json:"model"`
	System          string    `json:"system"`
	Messages        []chatMsg `json:"messages"`
	Temperature     *float64  `json:"temperature"`
	TopP            *float64  `json:"top_p"`
	MaxTokens       *int64    `json:"max_tokens"`
	Ref             string    `json:"ref"`
}

// buildBody 校验并生成发给 /v1/chat/completions 的请求体（流式、要 usage）。
func buildBody(in *chatReq) ([]byte, error) {
	in.Model = strings.TrimSpace(in.Model)
	if in.Model == "" || len(in.Model) > 200 {
		return nil, httpx.BadRequest("请选择模型")
	}
	if in.ExpectedPriceID != "" {
		_, short := baseModel(in.Model)
		if id, err := ids.Parse(ids.ListingPrice, in.ExpectedPriceID); short == "" || err != nil || id <= 0 {
			return nil, httpx.BadRequest("请指定挂牌和有效的价格版本")
		}
	}
	if len(in.Messages) == 0 {
		return nil, httpx.BadRequest("请输入要发送的内容")
	}
	if len(in.Messages) > maxMessages {
		return nil, httpx.BadRequest(fmt.Sprintf("对话太长：最多 %d 条消息，请清空对话后再试", maxMessages))
	}
	if utf8.RuneCountInString(in.System) > maxSystemRunes {
		return nil, httpx.BadRequest(fmt.Sprintf("系统提示最长 %d 字", maxSystemRunes))
	}
	total := utf8.RuneCountInString(in.System)
	msgs := make([]chatMsg, 0, len(in.Messages)+1)
	if strings.TrimSpace(in.System) != "" {
		msgs = append(msgs, chatMsg{Role: "system", Content: in.System})
	}
	for i, m := range in.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return nil, httpx.BadRequest("消息角色只能是 user 或 assistant")
		}
		if m.Role == "user" && strings.TrimSpace(m.Content) == "" {
			return nil, httpx.BadRequest("消息内容不能为空")
		}
		if i == len(in.Messages)-1 && m.Role != "user" {
			return nil, httpx.BadRequest("最后一条消息应是你要发送的内容")
		}
		total += utf8.RuneCountInString(m.Content)
		msgs = append(msgs, m)
	}
	if total > maxTotalRunes {
		return nil, httpx.BadRequest(fmt.Sprintf("对话内容太长（超过 %d 字），请清空部分对话后再试", maxTotalRunes))
	}
	body := map[string]any{
		"model":          in.Model,
		"messages":       msgs,
		"stream":         true,
		"stream_options": map[string]bool{"include_usage": true},
	}
	if t := in.Temperature; t != nil {
		if math.IsNaN(*t) || *t < 0 || *t > 2 {
			return nil, httpx.BadRequest("temperature 取值 0～2")
		}
		body["temperature"] = *t
	}
	if p := in.TopP; p != nil {
		if math.IsNaN(*p) || *p <= 0 || *p > 1 {
			return nil, httpx.BadRequest("top_p 取值大于 0、不超过 1")
		}
		body["top_p"] = *p
	}
	if m := in.MaxTokens; m != nil {
		if *m < 1 || *m > maxTokensLimit {
			return nil, httpx.BadRequest(fmt.Sprintf("max_tokens 取值 1～%d", maxTokensLimit))
		}
		body["max_tokens"] = *m
	}
	return json.Marshal(body)
}

// baseModel 去掉「@短码」，返回统一模型名与短码。
func baseModel(model string) (string, string) {
	if i := strings.LastIndex(model, "@"); i > 0 {
		return model[:i], model[i+1:]
	}
	return model, ""
}

// checkKind 向量 / 重排模型不进 Playground。查不到的模型交给网关报 model_not_found。
func (s *Service) checkKind(ctx context.Context, model string) error {
	code, _ := baseModel(model)
	var kind int16
	err := s.DB.QueryRow(ctx, `SELECT kind FROM models_catalog WHERE model_code = $1 OR $1 = ANY(aliases) LIMIT 1`, code).Scan(&kind)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if kind != 1 {
		return httpx.BadRequest("向量、重排模型不支持 Playground，请用调用示例里的 /v1/embeddings、/v1/rerank 在自己的程序里试")
	}
	return nil
}

// limit 做控制台侧限频：同时进行中最多 maxParallel 个、每人每小时 playground_hourly_limit 次。返回释放函数。
//
// 并发计数用有序集合 pg:conc:{uid}，每次调用一个随机成员、分值是开始时间（毫秒）；每次先清掉
// 开始超过 innerTimeout + 1 分钟的成员（进程重启、崩溃没来得及释放的那一格到点自动失效，不会因为用户一直重试而永远卡住），
// 再加入、计数。先占到并发格再计每小时次数：因并发被拒的尝试不占小时额度。
func (s *Service) limit(ctx context.Context, uid int64) (func(), error) {
	if s.Redis == nil {
		return func() {}, nil
	}
	u := ids.Encode(uid)
	key := redisx.Key("pg", "concz", u) // 有序集合（旧版 pg:conc 是计数器，换键名避免类型冲突）
	member := ids.RandomToken(12)
	now := s.now()
	stale := now.Add(-(innerTimeout + time.Minute)).UnixMilli()
	pipe := s.Redis.TxPipeline()
	pipe.ZRemRangeByScore(ctx, key, "-inf", "("+strconv.FormatInt(stale, 10))
	pipe.ZAdd(ctx, key, redis.Z{Score: float64(now.UnixMilli()), Member: member})
	card := pipe.ZCard(ctx, key)
	pipe.Expire(ctx, key, innerTimeout+2*time.Minute)
	if _, err := pipe.Exec(ctx); err != nil {
		return func() {}, nil // Redis 不可用时不挡（网关自己的限速、并发仍然生效）
	}
	release := func() { s.Redis.ZRem(context.WithoutCancel(ctx), key, member) }
	if card.Val() > maxParallel {
		release()
		return nil, httpx.E(httpx.CodeTooManyRequests, fmt.Sprintf("同时进行中的 Playground 调用最多 %d 个，请等上一轮结束", maxParallel))
	}
	if lim := s.settingInt(ctx, "playground_hourly_limit", 200); lim > 0 {
		slot := strconv.FormatInt(now.Unix()/3600, 10)
		n, err := redisx.CountWindow(ctx, s.Redis, redisx.Key("pg", "hour", u, slot), 2*time.Hour)
		if err == nil && n > lim {
			release()
			return nil, httpx.E(httpx.CodeTooManyRequests, "Playground 调用太频繁：每小时最多 "+strconv.FormatInt(lim, 10)+" 次（对比模式每栏算一次），稍后再试")
		}
	}
	return release, nil
}

func (s *Service) handleChat(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var in chatReq
	if err := httpx.ReadJSON(w, r, &in, 1<<20); err != nil {
		return err
	}
	body, err := buildBody(&in)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if err := s.checkKind(ctx, in.Model); err != nil {
		return err
	}
	k, err := s.loadKey(ctx, s.DB, uid, false)
	if err != nil {
		return err
	}
	if k == nil {
		return httpx.Conflict("还没有开通 Playground：开通后平台会为你建一把 Playground 专用 Key").WithNext("playground_enable")
	}
	switch blockReason(k.Key, s.now()) {
	case "disabled":
		return httpx.Conflict("Playground 专用 Key 已停用：到 API Key 页启用后再试").WithNext("api_keys")
	case "expired":
		return httpx.Conflict("Playground 专用 Key 已过期：到 API Key 页修改过期时间，或删除后重新开通").WithNext("api_keys")
	case "ip_limited":
		// 同：调用来自平台自己，必然被白名单拦下，不发请求
		return httpx.Conflict("Playground 专用 Key 设了 IP 白名单，平台发不出调用：到 API Key 页去掉白名单").WithNext("api_keys")
	}
	release, err := s.limit(ctx, uid)
	if err != nil {
		return err
	}
	defer release()

	s.stream(w, r, k.secret, in, body)
	return nil
}

// ---- 进程内调用与 SSE 转写 ----

// relay 收下网关的响应：SSE 按行切出 data:，其他响应（错误体）缓存下来。
type relay struct {
	h       http.Header
	status  int
	decided bool
	sse     bool
	line    []byte
	raw     bytes.Buffer
	onData  func([]byte)
}

func (x *relay) Header() http.Header { return x.h }

func (x *relay) WriteHeader(code int) {
	if x.decided {
		return
	}
	x.decided, x.status = true, code
	x.sse = code == http.StatusOK && strings.HasPrefix(x.h.Get("Content-Type"), "text/event-stream")
}

func (x *relay) Write(b []byte) (int, error) {
	if !x.decided {
		x.WriteHeader(http.StatusOK)
	}
	if !x.sse {
		if x.raw.Len() < 1<<20 {
			x.raw.Write(b)
		}
		return len(b), nil
	}
	x.line = append(x.line, b...)
	for {
		i := bytes.IndexByte(x.line, '\n')
		if i < 0 {
			break
		}
		ln := bytes.TrimRight(x.line[:i], "\r")
		if bytes.HasPrefix(ln, []byte("data:")) && x.onData != nil {
			x.onData(bytes.TrimSpace(ln[5:]))
		}
		x.line = x.line[i+1:]
	}
	if len(x.line) > 8<<20 { // 单行异常大：丢掉（网关本身限制了单分片大小）
		x.line = x.line[:0]
	}
	return len(b), nil
}

// Flush 让网关的 http.NewResponseController(w).Flush() 成功；转写是同步的，不需要缓冲。
func (x *relay) Flush() {}

// Usage 是一轮的 token 用量（OpenAI 口径：prompt_tokens 含缓存命中部分）。
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
}

// startEvent.Model / doneEvent.Model 是实际调用的模型：网关按 Key 的备用模型（fallback_models）换了模型时
// 取响应头 X-ST-Model-Fallback，FallbackFrom 是原来选的模型（前端据此标「已换用备用模型」）。
type startEvent struct {
	RequestID       string `json:"request_id"`
	Listing         string `json:"listing"`
	Source          string `json:"source"`
	Model           string `json:"model"`
	FallbackFrom    string `json:"fallback_from,omitempty"`
	MaxTokensCapped *int64 `json:"max_tokens_capped"`
}

type doneEvent struct {
	RequestID     string `json:"request_id"`
	Listing       string `json:"listing"`
	Source        string `json:"source"`
	Status        int    `json:"status"`
	Model         string `json:"model"`
	FallbackFrom  string `json:"fallback_from,omitempty"`
	TTFTMs        *int64 `json:"ttft_ms"`
	TotalMs       int64  `json:"total_ms"`
	Usage         *Usage `json:"usage"`
	FinishReason  string `json:"finish_reason"`
	EstCostMicros *int64 `json:"est_cost_micros"`
}

type errorEvent struct {
	Status    int    `json:"status"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Fix       string `json:"fix,omitempty"`
	Help      string `json:"help,omitempty"`
	RequestID string `json:"request_id"`
	TotalMs   int64  `json:"total_ms"`
	Partial   bool   `json:"partial"`
}

// turn 是一轮转写的状态。
type turn struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	model   string
	start   time.Time
	ttft    *int64
	started bool
	failed  bool
	usage   *Usage
	finish  string
	rel     *relay
}

func writeEvent(w http.ResponseWriter, rc *http.ResponseController, name string, v any) {
	b, _ := json.Marshal(v)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
	_ = rc.Flush()
}

func (t *turn) since() int64 { return time.Since(t.start).Milliseconds() }

// actualModel 返回实际调用的模型与（换过时）原模型。
func (t *turn) actualModel() (model, from string) {
	if fb := strings.TrimSpace(t.rel.h.Get("X-ST-Model-Fallback")); fb != "" {
		return fb, t.model
	}
	return t.model, ""
}

func (t *turn) startEvt() startEvent {
	h := t.rel.h
	ev := startEvent{RequestID: h.Get("X-ST-Request-Id"), Listing: h.Get("X-ST-Listing"), Source: h.Get("X-ST-Source")}
	ev.Model, ev.FallbackFrom = t.actualModel()
	if v, err := strconv.ParseInt(h.Get("X-ST-Max-Tokens-Capped"), 10, 64); err == nil {
		ev.MaxTokensCapped = &v
	}
	return ev
}

// onData 处理网关的一个 data: 分片（OpenAI chat.completion.chunk；错误分片是 {"error":{…}}）。
func (t *turn) onData(d []byte) {
	if t.failed {
		return
	}
	if !t.started {
		t.started = true
		writeEvent(t.w, t.rc, "start", t.startEvt())
	}
	if len(d) == 0 || string(d) == "[DONE]" {
		return
	}
	var ch struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			CompletionTokens    int64 `json:"completion_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Help    string `json:"help"`
		} `json:"error"`
	}
	if json.Unmarshal(d, &ch) != nil {
		return
	}
	if ch.Error != nil {
		t.failed = true
		code := ch.Error.Code
		if code == "" {
			code = string(httpx.CodeUpstreamError)
		}
		// 中途错误按错误码的 HTTP 状态（content_blocked 是 400，不再一律 502）；表里没有的码仍按 502
		status := httpx.Code(code).Status()
		if status == http.StatusInternalServerError && httpx.Code(code) != httpx.CodeInternal {
			status = http.StatusBadGateway
		}
		writeEvent(t.w, t.rc, "error", errorEvent{Status: status, Code: code, Message: ch.Error.Message,
			Fix: httpx.FixHint(httpx.Code(code)), Help: ch.Error.Help, RequestID: t.rel.h.Get("X-ST-Request-Id"), TotalMs: t.since(), Partial: t.ttft != nil})
		return
	}
	for _, c := range ch.Choices {
		r := c.Delta.ReasoningContent
		if r == "" {
			r = c.Delta.Reasoning
		}
		if c.Delta.Content != "" || r != "" {
			if t.ttft == nil {
				v := t.since()
				t.ttft = &v
			}
			writeEvent(t.w, t.rc, "delta", map[string]string{"c": c.Delta.Content, "r": r})
		}
		if c.FinishReason != nil && *c.FinishReason != "" {
			t.finish = *c.FinishReason
		}
	}
	if u := ch.Usage; u != nil {
		t.usage = &Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens}
		if u.PromptTokensDetails != nil {
			t.usage.CachedTokens = u.PromptTokensDetails.CachedTokens
		}
	}
}

// stream 把浏览器响应切成 SSE，进程内调网关并逐片转写。
func (s *Service) stream(w http.ResponseWriter, r *http.Request, secret string, in chatReq, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	// 调用来源是平台自己：去掉浏览器 IP（同）；请求 ID 由网关新起（对比模式各栏各一个）
	meta := *httpx.MetaFrom(r.Context())
	meta.ClientIP, meta.RequestID = "", ""
	ctx, cancel := context.WithTimeout(httpx.WithMeta(r.Context(), &meta), innerTimeout)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-ST-Tag", usageTag)
	if in.ExpectedPriceID != "" {
		req.Header.Set("X-ST-Expected-Price", in.ExpectedPriceID)
	}
	if ref := strings.TrimSpace(in.Ref); ref != "" {
		req.Header.Set("X-Request-Id", ref) // 网关只留可打印 ASCII、最长 128
	}

	t := &turn{w: w, rc: rc, model: in.Model, start: time.Now()}
	t.rel = &relay{h: http.Header{}, onData: t.onData}
	s.Inner.ServeHTTP(t.rel, req)
	if t.failed {
		return
	}
	rid := t.rel.h.Get("X-ST-Request-Id")
	if t.rel.sse {
		if r.Context().Err() != nil {
			return // 浏览器已断开（停止生成）：网关按客户端断开记账，不再写
		}
		if !t.started {
			t.started = true
			writeEvent(w, rc, "start", t.startEvt())
		}
		ev := doneEvent{RequestID: rid, Listing: t.rel.h.Get("X-ST-Listing"), Source: t.rel.h.Get("X-ST-Source"), Status: http.StatusOK,
			TTFTMs: t.ttft, TotalMs: t.since(), Usage: t.usage, FinishReason: t.finish}
		ev.Model, ev.FallbackFrom = t.actualModel()
		if t.usage != nil && ev.Listing != "" {
			ev.EstCostMicros = s.estimate(context.WithoutCancel(r.Context()), ev.Listing, t.rel.h.Get("X-ST-Price-Id"), *t.usage)
		}
		writeEvent(w, rc, "done", ev)
		return
	}
	var fail struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Help    string `json:"help"`
		} `json:"error"`
	}
	_ = json.Unmarshal(t.rel.raw.Bytes(), &fail)
	ev := errorEvent{Status: t.rel.status, Code: fail.Error.Code, Message: fail.Error.Message, Help: fail.Error.Help, RequestID: rid, TotalMs: t.since()}
	if ev.Status == 0 {
		ev.Status = http.StatusBadGateway
	}
	if ev.Code == "" {
		ev.Code, ev.Message = string(httpx.CodeUpstreamError), "调用没有返回可识别的结果"
	}
	ev.Fix = httpx.FixHint(httpx.Code(ev.Code))
	writeEvent(w, rc, "error", ev)
}

// estimate 按网关返回的价格版本 × 本轮 usage 预估费用（微元）：输入不含缓存部分按输入价，缓存命中按缓存读价，输出按输出价。
// 不含 buyer 承担挂牌的每次固定成本、不含平台计数改判，实际以用量入账为准（/charges）。
func (s *Service) estimate(ctx context.Context, short, priceID string, u Usage) *int64 {
	pid, err := ids.Parse(ids.ListingPrice, priceID)
	if err != nil {
		return nil
	}
	var p money.Prices
	var pin, pout, pcr, pcw int64
	err = s.DB.QueryRow(ctx, `SELECT p.price_in, p.price_out, p.price_cache_read, p.price_cache_write
		FROM listings l JOIN listing_prices p ON p.listing_id=l.id WHERE l.short_code=$1 AND p.id=$2 AND p.canceled_at IS NULL`, short, pid).Scan(&pin, &pout, &pcr, &pcw)
	if err != nil {
		return nil
	}
	p.In, p.Out, p.CacheRead, p.CacheWrite = money.UnitPrice(pin), money.UnitPrice(pout), money.UnitPrice(pcr), money.UnitPrice(pcw)
	cached := min(max(u.CachedTokens, 0), max(u.PromptTokens, 0))
	c, err := money.Cost(money.Tokens{In: max(u.PromptTokens-cached, 0), Out: max(u.CompletionTokens, 0), CacheRead: cached}, p)
	if err != nil {
		return nil
	}
	v := int64(c)
	return &v
}
