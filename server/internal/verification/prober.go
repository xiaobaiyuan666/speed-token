package verification

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 探针通道：验真、抽检、全量复验经引擎验真 deployment（engine.VerifyModelName）发出，用内部验真 Key；
// 探活和自测用正式 deployment（model = 挂牌 ID），同样用内部验真 Key（README 记偏差）。只有 probe 进程有这把 Key。

// Message 是一条对话消息。
type Message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// ProbeRequest 是一次探针调用。
type ProbeRequest struct {
	Check          string
	Model          string // 引擎里的模型名
	Protocol       int16  // enum.ProtocolAnthropic 走 /v1/messages，其余走 /v1/chat/completions
	System         string
	Messages       []Message
	MaxTokens      int
	Stream         bool
	Temperature    *float64
	Tools          json.RawMessage
	ToolChoice     any
	ResponseFormat any
	Timeout        time.Duration
	// 向量、重排模型（embed.go）：Kind 为 enum.ModelEmbedding / ModelRerank 时走 /v1/embeddings、/v1/rerank
	Kind      int16
	Input     []string // embeddings 的 input（为空时取最后一条消息的文本）
	Query     string   // rerank 的 query（为空时取最后一条消息的文本）
	Documents []string // rerank 的 documents（为空时用固定的 3 篇）
	TopN      int      // rerank 的 top_n（0 = 不传）
	// Responses：走 /v1/responses（只对 OpenAI 协议有效），测上游是否原生支持 Responses API
	Responses bool
}

// ProbeResult 是一次探针调用的结果。Text 只在内存里用于判定（题集、口令、完整性），不落库。
type ProbeResult struct {
	CallID       string
	Status       int
	OK           bool
	Reason       string // 失败时的原因类别
	EngineType   string
	Internal     string // 引擎原文，只进内部日志
	RespID       string
	Object       string
	ModelField   string
	FinishReason string
	Text         string
	ToolCalls    int
	ToolArgs     []string
	Usage        engine.Usage
	HasUsage     bool
	TTFT         time.Duration
	Duration     time.Duration
	Chunks       int
	Done         bool // 流式见到结束标记（[DONE] / message_stop）
	EngineCost   money.Micros
	HasCost      bool
	// 向量、重排：解出的向量；重排结果的 index 与 relevance_score（按响应顺序）
	Vectors   [][]float64
	RankIndex []int
	RankScore []float64
}

// Prober 发出探针调用。engineProber 是生产实现，单元测试换成假实现。
type Prober interface {
	Call(ctx context.Context, req ProbeRequest) ProbeResult
}

// EngineProber 经 LiteLLM 发探针，Authorization 用内部验真 Key。
type EngineProber struct {
	Base   string
	Key    string
	Client *http.Client
}

// NewEngineProber 创建引擎探针。
func NewEngineProber(base, key string) *EngineProber {
	return &EngineProber{Base: strings.TrimRight(base, "/"), Key: key, Client: &http.Client{}}
}

const maxProbeBody = 8 << 20

// Call 实现 Prober。
func (p *EngineProber) Call(ctx context.Context, req ProbeRequest) ProbeResult {
	res := ProbeResult{CallID: ids.NewRequestID()}
	if p.Key == "" {
		res.Reason = ReasonChannel
		res.Internal = "内部验真 Key 未配置"
		return res
	}
	if embedKind(req.Kind) {
		return p.callEmbed(ctx, req, res) // 向量、重排（embed.go）
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	messages := req.Protocol == enum.ProtocolAnthropic
	if req.Responses && !messages {
		return p.callResponses(ctx, req, res)
	}
	body := map[string]any{"model": req.Model}
	if messages {
		body["messages"] = req.Messages
		mt := req.MaxTokens
		if mt <= 0 {
			mt = 64
		}
		body["max_tokens"] = mt
		if req.System != "" {
			body["system"] = req.System
		}
	} else {
		msgs := req.Messages
		if req.System != "" {
			msgs = append([]Message{{Role: "system", Content: req.System}}, msgs...)
		}
		body["messages"] = msgs
		if req.MaxTokens > 0 {
			body["max_tokens"] = req.MaxTokens
		}
		if req.Stream {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
		if req.ResponseFormat != nil {
			body["response_format"] = req.ResponseFormat
		}
	}
	if req.Stream {
		body["stream"] = true
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
		if req.ToolChoice != nil {
			body["tool_choice"] = req.ToolChoice
		}
	}
	b, _ := json.Marshal(body)
	path := "/v1/chat/completions"
	if messages {
		path = "/v1/messages"
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Base+path, bytes.NewReader(b))
	if err != nil {
		res.Reason, res.Internal = ReasonChannel, err.Error()
		return res
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", "Bearer "+p.Key)
	hr.Header.Set(engine.HeaderCallID, res.CallID)
	if messages {
		hr.Header.Set("anthropic-version", "2023-06-01")
	}
	start := time.Now()
	resp, err := p.Client.Do(hr)
	if err != nil {
		res.Duration = time.Since(start)
		res.Internal = err.Error()
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			res.Reason = ReasonTimeout
		} else {
			res.Reason = ReasonChannel // 连不上引擎：平台侧
		}
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	if c := resp.Header.Get(engine.HeaderResponseCost); c != "" {
		if f, err := strconv.ParseFloat(c, 64); err == nil {
			if m, err := money.FromEngine(f); err == nil {
				res.EngineCost, res.HasCost = m, true
			}
		}
	}
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		res.Duration = time.Since(start)
		ae := engine.ParseError(resp.StatusCode, raw)
		res.EngineType, res.Internal = ae.Type, ae.Message
		res.Reason = classify(resp.StatusCode, ae.Type, ae.Message)
		return res
	}
	if req.Stream {
		readStream(resp.Body, messages, start, &res)
	} else {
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
		parseBody(raw, messages, &res)
	}
	return res
}

// classify 把引擎的错误归到给卖家看的原因类别。识别看状态码与 error.type；message 只在内部用于区分
// 「验真 deployment 不存在」（平台侧）和连接、证书、超时类上游错误，不回显。
func classify(status int, typ, msg string) string {
	lm := strings.ToLower(msg)
	switch {
	case status == http.StatusUnprocessableEntity && typ == "budget_exceeded":
		return ReasonChannel // 内部验真账号的引擎预算耗尽：平台侧
	case status == http.StatusBadRequest && (strings.Contains(lm, "invalid model name") || strings.Contains(lm, "no deployments") ||
		strings.Contains(lm, "model_name") && strings.Contains(lm, "not found")):
		return ReasonChannel
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ReasonAuth
	case status == http.StatusPaymentRequired:
		return ReasonPayment
	case status == http.StatusNotFound:
		return ReasonModelNotFound
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return ReasonTimeout
	case status == http.StatusTooManyRequests:
		return ReasonRateLimited
	case status >= 500:
		// 配了卖家出站代理的资产：egress 反代失败时回 502，正文 "egress: <原因>"，引擎原样带在错误信息里（不含代理地址）
		switch {
		case strings.Contains(lm, "egress: proxy_auth_failed"):
			return ReasonProxyAuth
		case strings.Contains(lm, "egress: proxy_unreachable") || strings.Contains(lm, "egress: proxy_unavailable"):
			return ReasonProxyUnreachable
		case strings.Contains(lm, "egress: proxy_refused"):
			return ReasonProxyRefused
		case strings.Contains(lm, "egress: upstream_tls_failed"):
			return ReasonTLS
		}
		switch {
		case strings.Contains(lm, "timeout") || strings.Contains(lm, "timed out"):
			return ReasonTimeout
		case strings.Contains(lm, "certificate") || strings.Contains(lm, "ssl") || strings.Contains(lm, "tls"):
			return ReasonTLS
		case strings.Contains(lm, "connection") || strings.Contains(lm, "connect"):
			return ReasonUnreachable
		}
		return ReasonUpstream
	}
	return ReasonBadResponse
}

func parseBody(raw []byte, messages bool, res *ProbeResult) {
	if messages {
		var m struct {
			ID         string `json:"id"`
			Type       string `json:"type"`
			Model      string `json:"model"`
			StopReason string `json:"stop_reason"`
			Content    []struct {
				Type  string          `json:"type"`
				Text  string          `json:"text"`
				Input json.RawMessage `json:"input"`
			} `json:"content"`
		}
		if json.Unmarshal(raw, &m) != nil {
			res.Reason = ReasonBadResponse
			return
		}
		res.RespID, res.Object, res.ModelField, res.FinishReason = m.ID, m.Type, m.Model, m.StopReason
		var sb strings.Builder
		for _, c := range m.Content {
			switch c.Type {
			case "text":
				sb.WriteString(c.Text)
			case "tool_use":
				res.ToolCalls++
				res.ToolArgs = append(res.ToolArgs, string(c.Input))
			}
		}
		res.Text = sb.String()
	} else {
		var c struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Model   string `json:"model"`
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Message      struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if json.Unmarshal(raw, &c) != nil || len(c.Choices) == 0 {
			res.Reason = ReasonBadResponse
			return
		}
		res.RespID, res.Object, res.ModelField = c.ID, c.Object, c.Model
		ch := c.Choices[0]
		res.FinishReason = ch.FinishReason
		if ch.Message.Content != nil {
			res.Text = *ch.Message.Content
		}
		for _, tc := range ch.Message.ToolCalls {
			res.ToolCalls++
			res.ToolArgs = append(res.ToolArgs, tc.Function.Arguments)
		}
	}
	res.Usage, res.HasUsage = engine.ReadBodyUsage(raw)
	res.OK = true
}

// readStream 逐事件读 SSE：记录首字时间、分片数、结束标记、文本与 usage（与网关同一个规范化：engine.StreamUsage）。
func readStream(r io.Reader, messages bool, start time.Time, res *ProbeResult) {
	ct := enum.CallChat
	if messages {
		ct = enum.CallMessages
	}
	su := engine.NewStreamUsage(ct)
	sc := bufio.NewScanner(io.LimitReader(r, 64<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var ev engine.SSEEvent
	var data bytes.Buffer
	var text strings.Builder
	failed := false
	flush := func() {
		if data.Len() == 0 && ev.Event == "" {
			return
		}
		ev.Data = append([]byte(nil), data.Bytes()...)
		data.Reset()
		e := ev
		ev = engine.SSEEvent{}
		d := bytes.TrimSpace(e.Data)
		if bytes.Equal(d, []byte("[DONE]")) {
			res.Done = true
			return
		}
		if ge, isErr := engine.TranslateStreamError(e); isErr {
			failed = true
			res.Internal = ge.Internal
			res.Reason = ReasonUpstream
			return
		}
		su.Feed(e)
		res.Chunks++
		if messages {
			var m struct {
				Type    string `json:"type"`
				Message *struct {
					ID    string `json:"id"`
					Type  string `json:"type"`
					Model string `json:"model"`
				} `json:"message"`
				Delta *struct {
					Type       string `json:"type"`
					Text       string `json:"text"`
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
			}
			if json.Unmarshal(d, &m) != nil {
				return
			}
			typ := m.Type
			if typ == "" {
				typ = e.Event
			}
			switch typ {
			case "message_start":
				if m.Message != nil {
					res.RespID, res.Object, res.ModelField = m.Message.ID, m.Message.Type, m.Message.Model
				}
			case "content_block_delta":
				if m.Delta != nil && m.Delta.Text != "" {
					if res.TTFT == 0 {
						res.TTFT = time.Since(start)
					}
					text.WriteString(m.Delta.Text)
				}
			case "message_delta":
				if m.Delta != nil && m.Delta.StopReason != "" {
					res.FinishReason = m.Delta.StopReason
				}
			case "message_stop":
				res.Done = true
			}
			return
		}
		var c struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Model   string `json:"model"`
			Choices []struct {
				FinishReason *string `json:"finish_reason"`
				Delta        struct {
					Content   *string           `json:"content"`
					ToolCalls []json.RawMessage `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(d, &c) != nil {
			return
		}
		if res.RespID == "" {
			res.RespID, res.Object, res.ModelField = c.ID, c.Object, c.Model
		}
		for _, ch := range c.Choices {
			if ch.Delta.Content != nil && *ch.Delta.Content != "" {
				if res.TTFT == 0 {
					res.TTFT = time.Since(start)
				}
				text.WriteString(*ch.Delta.Content)
			}
			if len(ch.Delta.ToolCalls) > 0 && res.TTFT == 0 {
				res.TTFT = time.Since(start)
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				res.FinishReason = *ch.FinishReason
			}
		}
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, "event:"):
			ev.Event = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	res.Duration = time.Since(start)
	res.Text = text.String()
	res.Usage, res.HasUsage = su.Result()
	if sc.Err() != nil && !failed {
		failed = true
		res.Reason = ReasonUpstream
		res.Internal = sc.Err().Error()
	}
	res.OK = !failed
}
