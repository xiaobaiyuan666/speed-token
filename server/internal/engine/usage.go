package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// 用量解析。
//
// 三个来源共用同一个规范化函数 normalizeUsage，保证网关、回调补录、SpendLogs 补录的 token 口径一致：
//   - InputTokens 不含缓存（OpenAI 格式的 prompt_tokens 含缓存读写，要减去；Anthropic 的 input_tokens 本身不含）。
//   - OutputTokens 含推理 token；ReasoningTokens 单列只作展示。
//   - CacheReadTokens、CacheWriteTokens 各自计价。
//
// LiteLLM 1.108.5 把 Anthropic 上游转成 OpenAI 格式时：prompt_tokens = input_tokens + cache_creation + cache_read，
// prompt_tokens_details.cached_tokens = 缓存读，prompt_tokens_details.cache_creation_tokens = 缓存写，
// 顶层另有 cache_read_input_tokens、cache_creation_input_tokens（容器内源码 llms/anthropic/chat/transformation.py 核对）。
// OpenAI 格式上游的缓存字段在锁定版本上未实测。

// Usage 是规范化后的 token 数。
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`       // 不含缓存的输入
	OutputTokens     int64 `json:"output_tokens"`      // 含推理
	CacheReadTokens  int64 `json:"cache_read_tokens"`  // 缓存读取
	CacheWriteTokens int64 `json:"cache_write_tokens"` // 缓存写入
	ReasoningTokens  int64 `json:"reasoning_tokens"`   // 已含在 OutputTokens 里
}

// Tokens 转成计费用的 money.Tokens。
func (u Usage) Tokens() money.Tokens {
	return money.Tokens{In: u.InputTokens, Out: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens}
}

// InputTotal 是输入总量（非缓存 + 缓存读 + 缓存写），计量交叉校验比对用。
func (u Usage) InputTotal() int64 { return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens }

// UsageEvent 是业务侧自有的用量事件格式（9.7 隔离原则 1）。网关、回调、SpendLogs 三个来源都转成它。
// 只有数字和 ID，没有正文。可直接存 usage_events_raw.payload。
type UsageEvent struct {
	Source        string     `json:"source"`                    // response（网关读响应）| callback | spendlogs
	CallID        string     `json:"call_id"`                   // litellm_call_id = 网关请求 ID（req_…），入账幂等键
	ResponseID    string     `json:"response_id,omitempty"`     // 上游响应 ID（SpendLogs 主键，V12）
	ListingID     string     `json:"listing_id,omitempty"`      // model_id = 挂牌对外 ID（lst_…）
	ModelGroup    string     `json:"model_group,omitempty"`     // 统一模型名
	EngineUserID  string     `json:"engine_user_id,omitempty"`  // 引擎 user_id = usr_…
	EngineKeyHash string     `json:"engine_key_hash,omitempty"` // 引擎侧 Key 哈希
	CallType      int16      `json:"call_type"`                 // enum.CallChat / enum.CallMessages；0 未知
	Stream        bool       `json:"stream"`
	Success       bool       `json:"success"`
	HasUsage      bool       `json:"has_usage"` // 是否读到了 usage；false 时 Usage 全 0
	Usage         Usage      `json:"usage"`
	EngineCost    string     `json:"engine_cost,omitempty"` // 引擎算的成本（元，原文）：只比对 drift，不入账
	StartTime     *time.Time `json:"start_time,omitempty"`  // UTC
	EndTime       *time.Time `json:"end_time,omitempty"`
	FirstTokenAt  *time.Time `json:"first_token_at,omitempty"`
}

// rawUsage 同时容纳 OpenAI 和 Anthropic 两种 usage 外形。数字一律用 *float64 接，兼容 null 和 1.0 这类写法。
type rawUsage struct {
	// OpenAI
	PromptTokens        *float64 `json:"prompt_tokens"`
	CompletionTokens    *float64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens        *float64 `json:"cached_tokens"`
		CacheCreationTokens *float64 `json:"cache_creation_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *float64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	// Anthropic（LiteLLM 的 OpenAI 格式里顶层也会带这两个缓存字段）
	InputTokens              *float64 `json:"input_tokens"`
	OutputTokens             *float64 `json:"output_tokens"`
	CacheReadInputTokens     *float64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *float64 `json:"cache_creation_input_tokens"`
}

func tok(p *float64) int64 {
	if p == nil || *p < 0 || math.IsNaN(*p) || math.IsInf(*p, 0) {
		return 0
	}
	return int64(*p)
}

func (r *rawUsage) empty() bool {
	return r.PromptTokens == nil && r.CompletionTokens == nil && r.InputTokens == nil && r.OutputTokens == nil
}

// normalizeUsage 把一个 usage 对象规范化。返回 false 表示里面没有任何 token 字段。
func normalizeUsage(b []byte) (Usage, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return Usage{}, false
	}
	var r rawUsage
	if json.Unmarshal(b, &r) != nil || r.empty() {
		return Usage{}, false
	}
	return r.normalize(), true
}

func (r *rawUsage) normalize() Usage {
	var u Usage
	if r.PromptTokens == nil && r.CompletionTokens == nil {
		// Anthropic 外形：input_tokens 不含缓存
		u.InputTokens = tok(r.InputTokens)
		u.OutputTokens = tok(r.OutputTokens)
		u.CacheReadTokens = tok(r.CacheReadInputTokens)
		u.CacheWriteTokens = tok(r.CacheCreationInputTokens)
		return u
	}
	// OpenAI 外形：prompt_tokens 含缓存读写
	prompt := tok(r.PromptTokens)
	u.OutputTokens = tok(r.CompletionTokens)
	var cr, cw int64
	if d := r.PromptTokensDetails; d != nil {
		cr, cw = tok(d.CachedTokens), tok(d.CacheCreationTokens)
	}
	cr = max(cr, tok(r.CacheReadInputTokens))
	cw = max(cw, tok(r.CacheCreationInputTokens))
	if cr+cw > prompt { // 不可能的组合：不让输入变负，按上报的缓存数记、输入记 0
		u.InputTokens = 0
	} else {
		u.InputTokens = prompt - cr - cw
	}
	u.CacheReadTokens, u.CacheWriteTokens = cr, cw
	if d := r.CompletionTokensDetails; d != nil {
		u.ReasoningTokens = tok(d.ReasoningTokens)
	}
	return u
}

// ---- 网关：在响应路径上读 usage（入账权威）----

// SSEEvent 是一个 SSE 事件：event 行（可为空）和拼好的 data。
type SSEEvent struct {
	Event string
	Data  []byte
}

// ReadBodyUsage 从非流式响应体读 usage（chat 与 messages 都是顶层 usage）。
func ReadBodyUsage(body []byte) (Usage, bool) {
	var env struct {
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(body, &env) != nil {
		return Usage{}, false
	}
	return normalizeUsage(env.Usage)
}

// StreamUsage 在流式转发时逐个事件喂入，结束时取 usage。不缓存正文，只记最后的 usage。
//
//	chat：取最后一个 usage 非空的分片（网关已强制 stream_options.include_usage）。
//	messages：message_start.message.usage 给输入与缓存读写，message_delta.usage 给输出（累计值，非空字段覆盖）。
type StreamUsage struct {
	callType int16
	chat     *Usage
	start    *rawUsage
	delta    *rawUsage
}

// NewStreamUsage 创建流式 usage 读取器。callType 取 enum.CallChat 或 enum.CallMessages。
func NewStreamUsage(callType int16) *StreamUsage { return &StreamUsage{callType: callType} }

// Feed 喂入一个事件。非 JSON 的 data（如 [DONE]）忽略。
func (s *StreamUsage) Feed(ev SSEEvent) {
	data := bytes.TrimSpace(ev.Data)
	if len(data) == 0 || data[0] != '{' {
		return
	}
	if s.callType == enum.CallMessages {
		var m struct {
			Type    string `json:"type"`
			Message *struct {
				Usage *rawUsage `json:"usage"`
			} `json:"message"`
			Usage *rawUsage `json:"usage"`
		}
		if json.Unmarshal(data, &m) != nil {
			return
		}
		typ := m.Type
		if typ == "" {
			typ = ev.Event
		}
		switch typ {
		case "message_start":
			if m.Message != nil && m.Message.Usage != nil {
				s.start = m.Message.Usage
			}
		case "message_delta":
			if m.Usage != nil {
				s.delta = m.Usage
			}
		}
		return
	}
	var c struct {
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(data, &c) != nil {
		return
	}
	if u, ok := normalizeUsage(c.Usage); ok {
		s.chat = &u
	}
}

// Result 返回读到的 usage。messages 流必须见到 message_delta 才算拿到（只有 message_start 说明流没正常结束）。
func (s *StreamUsage) Result() (Usage, bool) {
	if s.callType != enum.CallMessages {
		if s.chat == nil {
			return Usage{}, false
		}
		return *s.chat, true
	}
	if s.delta == nil {
		return Usage{}, false
	}
	merged := rawUsage{}
	if s.start != nil {
		merged = *s.start
	}
	d := s.delta
	if d.InputTokens != nil {
		merged.InputTokens = d.InputTokens
	}
	if d.OutputTokens != nil {
		merged.OutputTokens = d.OutputTokens
	}
	if d.CacheReadInputTokens != nil {
		merged.CacheReadInputTokens = d.CacheReadInputTokens
	}
	if d.CacheCreationInputTokens != nil {
		merged.CacheCreationInputTokens = d.CacheCreationInputTokens
	}
	if merged.empty() {
		return Usage{}, false
	}
	return merged.normalize(), true
}

// 引擎响应头。
const (
	HeaderCallID       = "x-litellm-call-id"       // 网关注入，回显
	HeaderModelID      = "x-litellm-model-id"      // 选中的 deployment = 挂牌 ID
	HeaderResponseCost = "x-litellm-response-cost" // 引擎成本（元）
)

// CallIDHeader 返回网关注入请求 ID 用的请求头（9.7）。网关必须先剥离客户端传入的同名头。
func (c *Client) CallIDHeader() string { return HeaderCallID }

// ResolveListing 从响应头取选中的挂牌 ID（9.7）。
func ResolveListing(h http.Header) string { return h.Get(HeaderModelID) }

// ReadResponseUsage 是网关在响应路径上读 usage 的入口（9.7）。非流式传 body、events 为 nil；
// 流式传已喂完的 StreamUsage（stream 不为 nil 时忽略 body）。响应头给出挂牌 ID、call id、引擎成本。
func (c *Client) ReadResponseUsage(h http.Header, callType int16, body []byte, stream *StreamUsage) (UsageEvent, bool) {
	ev := UsageEvent{
		Source: "response", CallID: h.Get(HeaderCallID), ListingID: h.Get(HeaderModelID),
		CallType: callType, Stream: stream != nil, Success: true, EngineCost: h.Get(HeaderResponseCost),
	}
	var u Usage
	var ok bool
	if stream != nil {
		u, ok = stream.Result()
	} else {
		u, ok = ReadBodyUsage(body)
	}
	ev.Usage, ev.HasUsage = u, ok
	return ev, ok
}

// ---- 回调：generic_api json_array----

// MaxUsagePushBytes 是回调请求体的上限（一批 json_array；正文在载荷里，所以比白名单字段大得多）。
const MaxUsagePushBytes = 32 << 20

// pushItem 是 StandardLoggingPayload 的白名单字段。messages、response、proxy_server_request、hidden_params、
// model_map_information 等没有对应字段，解码时直接丢弃，不会进内存里的结构。
type pushItem struct {
	ID                  string   `json:"id"`
	CallID              string   `json:"litellm_call_id"`
	CallType            string   `json:"call_type"`
	Status              string   `json:"status"`
	Stream              *bool    `json:"stream"`
	StartTime           *float64 `json:"startTime"`
	EndTime             *float64 `json:"endTime"`
	CompletionStartTime *float64 `json:"completionStartTime"`
	ResponseCost        *float64 `json:"response_cost"`
	PromptTokens        *float64 `json:"prompt_tokens"`
	CompletionTokens    *float64 `json:"completion_tokens"`
	ModelGroup          string   `json:"model_group"`
	ModelID             string   `json:"model_id"`
	ModelParameters     *struct {
		Stream *bool `json:"stream"`
	} `json:"model_parameters"`
	Metadata *struct {
		UserAPIKeyHash   string          `json:"user_api_key_hash"`
		UserAPIKeyUserID string          `json:"user_api_key_user_id"`
		UsageObject      json.RawMessage `json:"usage_object"`
	} `json:"metadata"`
}

// ParseUsagePush 解析 LiteLLM generic_api 回调载荷（log_format: json_array，也兼容单个对象和 ndjson），
// 只取白名单字段，丢弃 messages / response 正文。call id 为空的条目跳过。
func ParseUsagePush(body []byte) ([]UsageEvent, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, nil
	}
	var items []pushItem
	switch body[0] {
	case '[':
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, fmt.Errorf("engine: 回调载荷不是合法的 JSON 数组: %w", err)
		}
	case '{':
		dec := json.NewDecoder(bytes.NewReader(body))
		for dec.More() {
			var it pushItem
			if err := dec.Decode(&it); err != nil {
				return nil, fmt.Errorf("engine: 回调载荷解析失败: %w", err)
			}
			items = append(items, it)
		}
	default:
		return nil, errors.New("engine: 回调载荷格式不对")
	}
	out := make([]UsageEvent, 0, len(items))
	for _, it := range items {
		if it.CallID == "" {
			continue
		}
		ev := UsageEvent{
			Source: "callback", CallID: it.CallID, ResponseID: it.ID, ListingID: it.ModelID, ModelGroup: it.ModelGroup,
			CallType: callTypeOf(it.CallType), Success: it.Status == "success",
			StartTime: unixPtr(it.StartTime), EndTime: unixPtr(it.EndTime), FirstTokenAt: unixPtr(it.CompletionStartTime),
		}
		if it.Stream != nil {
			ev.Stream = *it.Stream
		} else if it.ModelParameters != nil && it.ModelParameters.Stream != nil {
			ev.Stream = *it.ModelParameters.Stream
		}
		if it.ResponseCost != nil {
			ev.EngineCost = formatYuan(*it.ResponseCost)
		}
		var usageObj json.RawMessage
		if it.Metadata != nil {
			ev.EngineKeyHash = it.Metadata.UserAPIKeyHash
			ev.EngineUserID = it.Metadata.UserAPIKeyUserID
			usageObj = it.Metadata.UsageObject
		}
		if u, ok := normalizeUsage(usageObj); ok {
			ev.Usage, ev.HasUsage = u, true
		} else if it.PromptTokens != nil || it.CompletionTokens != nil {
			r := rawUsage{PromptTokens: it.PromptTokens, CompletionTokens: it.CompletionTokens}
			ev.Usage, ev.HasUsage = r.normalize(), true
		}
		out = append(out, ev)
	}
	return out, nil
}

func callTypeOf(s string) int16 {
	switch s {
	case "acompletion", "completion":
		return enum.CallChat
	case "anthropic_messages", "aanthropic_messages":
		return enum.CallMessages
	case "responses", "aresponses":
		return enum.CallResponses // /v1/responses 原生直通
	case "embedding", "aembedding": // 向量
		return enum.CallEmbeddings
	case "rerank", "arerank": // 重排
		return enum.CallRerank
	}
	if strings.Contains(s, "messages") {
		return enum.CallMessages
	}
	return 0
}

func unixPtr(f *float64) *time.Time {
	if f == nil || *f <= 0 {
		return nil
	}
	sec, frac := math.Modf(*f)
	t := time.Unix(int64(sec), int64(frac*1e9)).UTC()
	return &t
}

func formatYuan(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return ""
	}
	return fmt.Sprintf("%.10g", f)
}

// ---- SpendLogs：按时间窗拉取（核对与补录）----

// PullUsage 按开始时间扫描 [from, to) 窗口（9.7），每页最多 limit 条。cursor 为空从窗口起点开始；
// 返回的 next 为空表示窗口已读完。cursor 是不透明串，调用方原样保存（对账水位）。
func (s *SpendLogs) PullUsage(ctx context.Context, from, to time.Time, cursor string, limit int) ([]UsageEvent, string, error) {
	var after Cursor
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &after); err != nil {
			return nil, "", fmt.Errorf("engine: 游标格式不对: %w", err)
		}
	}
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	rows, err := s.Range(ctx, from, to, after, limit)
	if err != nil {
		return nil, "", err
	}
	out := make([]UsageEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Event())
	}
	if len(rows) < limit {
		return out, "", nil
	}
	last := rows[len(rows)-1]
	b, _ := json.Marshal(Cursor{StartTime: last.StartTime, RequestID: last.RequestID})
	return out, string(b), nil
}

// Event 把一行 SpendLogs 转成 UsageEvent（token 口径与网关、回调相同）。
func (l SpendLog) Event() UsageEvent {
	st, et := l.StartTime, l.EndTime
	ev := UsageEvent{
		Source: "spendlogs", CallID: l.CallID, ResponseID: l.RequestID, ListingID: l.ModelID, ModelGroup: l.ModelGroup,
		EngineUserID: l.User, EngineKeyHash: l.APIKeyHash, CallType: callTypeOf(l.CallType), Success: l.Status == "success",
		EngineCost: formatYuan(l.Spend), StartTime: &st, EndTime: &et, FirstTokenAt: l.CompletionStartTime,
	}
	if u, ok := normalizeUsage(l.UsageObject); ok {
		ev.Usage, ev.HasUsage = u, true
	} else if l.PromptTokens > 0 || l.CompletionTokens > 0 {
		p, c := float64(l.PromptTokens), float64(l.CompletionTokens)
		r := rawUsage{PromptTokens: &p, CompletionTokens: &c}
		ev.Usage, ev.HasUsage = r.normalize(), true
	}
	return ev
}
