package engine

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"speedtoken/server/internal/platform/httpx"
)

// GatewayError 是引擎错误翻译后给买家的错误。
// Code 与 Message 是平台固定文案，不含任何引擎或上游原文；原文只在 Internal 里，只能进内部日志。
type GatewayError struct {
	Status  int        // 给买家的 HTTP 状态
	Code    httpx.Code // 平台错误码
	Message string     // 固定中文提示

	// BudgetExceeded 表示引擎熔断（422 + budget_exceeded）。网关还要查业务库：余额充足时告警（max_budget 与账本脱节）。
	BudgetExceeded bool
	// Alert 表示这类错误说明两边状态不一致，需要告警（如网关预检已过、引擎却报 Key 无效）。
	Alert bool

	EngineStatus int    // 引擎原始状态码（日志用）
	EngineType   string // 引擎 error.type（日志用）
	Internal     string `json:"-"` // 引擎原文，绝不写给买家；网关日志也只记它的分类、长度与 HMAC（可能引用请求内容）
}

// 固定文案（不拼接任何引擎或上游文字）。
var gatewayMessages = map[httpx.Code]string{
	httpx.CodeInsufficientBalance: "余额不足，请充值后重试",
	httpx.CodeInvalidAPIKey:       "API Key 无效或已停用",
	httpx.CodeRateLimitExceeded:   "上游限速，请稍后重试",
	httpx.CodeNoAvailableChannel:  "当前没有可用的渠道，请稍后重试",
	httpx.CodeUpstreamError:       "上游服务异常，请稍后重试",
	httpx.CodeInvalidRequest:      "请求被上游拒绝，请检查请求参数",
	httpx.CodeRequestTooLarge:     "请求体过大",
}

func gwErr(code httpx.Code) GatewayError {
	return GatewayError{Status: code.Status(), Code: code, Message: gatewayMessages[code]}
}

// TranslateError 把引擎返回的非 2xx 响应翻译成平台错误。识别只看状态码和 error.type，不解析 message 文案。
func TranslateError(status int, body []byte) GatewayError {
	ae := ParseError(status, body)
	var g GatewayError
	switch {
	case status == http.StatusUnprocessableEntity && ae.Type == "budget_exceeded":
		g = gwErr(httpx.CodeInsufficientBalance)
		g.BudgetExceeded = true
	case (status == http.StatusUnauthorized || status == http.StatusForbidden) && upstreamAuthType(ae.Type):
		// 卖家上游拒绝了卖家的 Key（LiteLLM 原样回 authentication_error / permission_denied_error）：是挂牌的故障，
		// 不是买家 Key 的问题——给买家报上游异常、可换挂牌重试、记到该挂牌上
		g = gwErr(httpx.CodeUpstreamError)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// 引擎自己拒绝（error.type = auth_error 等）：网关预检已过、引擎仍拒绝，引擎侧用户 Key 与业务库不同步
		g = gwErr(httpx.CodeInvalidAPIKey)
		g.Alert = true
	case status == http.StatusRequestTimeout:
		// 引擎等上游超时（litellm.Timeout 回 408）：上游故障，可换挂牌重试；不能报成「请求参数有误」
		g = gwErr(httpx.CodeUpstreamError)
		g.Message = "上游响应超时，请稍后重试"
	case status == http.StatusTooManyRequests:
		g = gwErr(httpx.CodeRateLimitExceeded)
	case status == http.StatusRequestEntityTooLarge:
		g = gwErr(httpx.CodeRequestTooLarge)
	case status == http.StatusNotFound || status == http.StatusServiceUnavailable:
		// 部署不存在、全部冷却（No deployments available）
		g = gwErr(httpx.CodeNoAvailableChannel)
	case status >= 500:
		g = gwErr(httpx.CodeUpstreamError)
	case status >= 400:
		g = gwErr(httpx.CodeInvalidRequest)
	default:
		g = gwErr(httpx.CodeUpstreamError)
	}
	g.EngineStatus, g.EngineType, g.Internal = status, ae.Type, ae.Message
	return g
}

// TranslateError 读取响应体（最多 64KB）后翻译（9.7）。调用方仍负责关闭 resp.Body。
func (c *Client) TranslateError(resp *http.Response) GatewayError {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return TranslateError(resp.StatusCode, b)
}

// TranslateStreamError 识别流式响应里的错误分片（状态已是 200）：chat 的 data: {"error":{…}}，
// messages 的 event: error / {"type":"error","error":{…}}。不是错误分片时返回 false。
// 错误分片里的 error.code（字符串状态码）作为引擎状态参与翻译，取不到按 500。
func TranslateStreamError(ev SSEEvent) (GatewayError, bool) {
	data := bytes.TrimSpace(ev.Data)
	if len(data) == 0 || data[0] != '{' {
		return GatewayError{}, false
	}
	var env struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &env) != nil || len(env.Error) == 0 || bytes.Equal(env.Error, []byte("null")) {
		return GatewayError{}, false
	}
	status := http.StatusInternalServerError
	var inner struct {
		Code any    `json:"code"`
		Type string `json:"type"`
	}
	if json.Unmarshal(env.Error, &inner) == nil {
		if n, err := strconv.Atoi(stringify(inner.Code)); err == nil && n >= 400 && n <= 599 {
			status = n
		} else if inner.Type == "rate_limit_error" {
			status = http.StatusTooManyRequests
		} else if inner.Type == "overloaded_error" {
			status = http.StatusServiceUnavailable
		}
	}
	return TranslateError(status, data), true
}

// Gateway 是网关用到的引擎能力（9.7 的推理与用量部分），*Client 实现它；网关的单元测试可以换成假实现。
type Gateway interface {
	BaseURL() string
	CallIDHeader() string
	ReadResponseUsage(h http.Header, callType int16, body []byte, stream *StreamUsage) (UsageEvent, bool)
	TranslateError(resp *http.Response) GatewayError
}

var _ Gateway = (*Client)(nil)

// upstreamAuthType 判断 401 / 403 是卖家上游的鉴权失败（LiteLLM 透传的 provider 异常类型），而不是引擎自己的鉴权失败（auth_error）。
func upstreamAuthType(t string) bool {
	switch t {
	case "authentication_error", "permission_denied_error", "permission_error":
		return true
	}
	return false
}
