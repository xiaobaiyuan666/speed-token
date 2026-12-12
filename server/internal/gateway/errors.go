package gateway

import (
	"encoding/json"
	"net/http"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/httpx"
)

// 错误体风格：/v1/chat/completions、/v1/models 用 OpenAI 风格，/v1/messages、/v1/messages/count_tokens 用 Anthropic 风格，code 相同。
type style int

const (
	styleOpenAI style = iota
	styleAnthropic
)

// apiErr 是给买家的错误：只有平台错误码、固定中文提示（不拼接任何引擎或上游文字）。
type apiErr struct {
	Status  int
	Code    httpx.Code
	Message string
	// Help 改写错误体 help 字段（同一错误码按设置来源指向不同页面）；空 = 按错误码查 httpx 表。
	// NoHelp 为 true 时不带 help（如只由请求头触发、控制台里没有对应开关）。
	Help   string
	NoHelp bool
}

func (e *apiErr) Error() string { return string(e.Code) + ": " + e.Message }

func newErr(code httpx.Code, msg string) *apiErr {
	return &apiErr{Status: code.Status(), Code: code, Message: msg}
}

func fromGateway(g engine.GatewayError) *apiErr {
	st := g.Status
	if st == 0 {
		st = g.Code.Status()
	}
	return &apiErr{Status: st, Code: g.Code, Message: g.Message}
}

// 网关自己的固定文案。
var (
	errKeyMissing     = newErr(httpx.CodeInvalidAPIKey, "缺少 API Key：请用 Authorization: Bearer sk-st-… 传入")
	errKeyInvalid     = newErr(httpx.CodeInvalidAPIKey, "API Key 无效：请确认以 sk-st- 开头、复制完整且前后无空格；重置后旧 Key 立即失效")
	errKeyDisabled    = newErr(httpx.CodeInvalidAPIKey, "API Key 已停用")
	errKeyExpired     = newErr(httpx.CodeInvalidAPIKey, "API Key 已过期")
	errKeyBlocked     = newErr(httpx.CodeInvalidAPIKey, "API Key 已被平台拦截")
	errAccountBlocked = newErr(httpx.CodeInvalidAPIKey, "账号已停用，名下 API Key 不可用")

	errBodyTooLarge = newErr(httpx.CodeRequestTooLarge, "请求体过大")
	errBodyInvalid  = newErr(httpx.CodeInvalidRequest, "请求体不是合法的 JSON 对象")
	errModelMissing = newErr(httpx.CodeInvalidRequest, "缺少 model 字段")

	errModelNotFound    = newErr(httpx.CodeModelNotFound, "模型不存在：请使用模型目录里的模型名，或「模型名@挂牌短码」")
	errListingNotFound  = newErr(httpx.CodeModelNotFound, "挂牌短码不存在或该挂牌当前未上架")
	errSuffixWithPinned = newErr(httpx.CodeInvalidRequest, "路由后缀（:cheap / :fast / :stable）不能和「模型名@挂牌短码」同时使用：指定挂牌时不需要排序")
	errModelNotAllowed  = newErr(httpx.CodeModelNotAllowed, "该模型不在此 API Key 的可用范围内")
	errSelfListing      = newErr(httpx.CodeSelfListingNotAllowed, "不能调用自己的挂牌：请换一个挂牌或使用智能路由")
	errPrefConflict     = newErr(httpx.CodeRoutePreferenceConflict, "已开启「只用官方直连挂牌」，但指定的是中转挂牌")
	errQuota            = newErr(httpx.CodeKeyQuotaExceeded, "该 API Key 的额度已用尽：请调高额度或换一个 Key")

	errBalance          = newErr(httpx.CodeInsufficientBalance, "余额不足，请充值后重试")
	errBalanceDebt      = newErr(httpx.CodeInsufficientBalance, "账户有欠款，请充值补足后再调用")
	errRefundSettling   = newErr(httpx.CodeInsufficientBalance, "有退款申请正在等待在途结算，期间暂停调用；结算完成后自动恢复")
	errBalanceInput     = newErr(httpx.CodeInsufficientBalance, "余额不足以支付本次请求的预估输入成本，请充值后重试")
	errGiftNoSelf       = newErr(httpx.CodeGiftNotApplicable, "充值余额不足；赠送余额只能用于平台自营挂牌，该模型当前没有自营挂牌")
	errGiftPinnedThird  = newErr(httpx.CodeGiftNotApplicable, "充值余额不足；赠送余额只能用于平台自营挂牌，指定的是第三方挂牌")
	errRateKey          = newErr(httpx.CodeRateLimitExceeded, "超过 API Key 默认限速，请降低请求频率")
	errRateIP           = newErr(httpx.CodeRateLimitExceeded, "超过单 IP 限速，请降低请求频率")
	errRateBalance      = newErr(httpx.CodeRateLimitExceeded, "余额偏低，并发请求数受限：请等待在途请求完成或充值")
	errNoSelfOnly       = newErr(httpx.CodeNoAvailableChannel, "已开启「只用自营挂牌」，该模型当前没有可用的自营挂牌；不会改走第三方卖家")
	errPrefSelfConflict = newErr(httpx.CodeRoutePreferenceConflict, "已开启「只用自营挂牌」，但指定的是第三方卖家的挂牌")
	errNoOfficial       = newErr(httpx.CodeNoOfficialListing, "已开启「只用官方直连挂牌」，该模型当前没有可用的官方直连挂牌；不会改走中转")
	errNoNative         = newErr(httpx.CodeNoNativeListing, "该模型当前没有 Anthropic 原生协议挂牌，请改用 /v1/chat/completions")
	errNoListing        = newErr(httpx.CodeNoAvailableChannel, "该模型当前没有在售挂牌")
	errOnlySelf         = newErr(httpx.CodeNoAvailableChannel, "该模型当前只有你本人的挂牌，不能调用自己的挂牌")
	errListingBlocked   = newErr(httpx.CodeNoAvailableChannel, "指定的挂牌当前不可用")
	errAllBlocked       = newErr(httpx.CodeNoAvailableChannel, "该模型的挂牌当前都不可用，请稍后重试")
	errEngineKeyPending = newErr(httpx.CodeNoAvailableChannel, "账号的调用通道正在开通，请稍后重试")
	errUnavailable      = newErr(httpx.CodeNoAvailableChannel, "服务暂时不可用，请稍后重试")
	errUpstream         = newErr(httpx.CodeUpstreamError, "上游服务异常，请稍后重试")
	errIPNotAllowed     = newErr(httpx.CodeIPNotAllowed, "调用 IP 不在该 API Key 的 IP 白名单内")
	errKeyConcurrency   = newErr(httpx.CodeRateLimitExceeded, "超过该 API Key 的并发上限，请等待在途请求完成")
	errCustomNone       = newErr(httpx.CodeNoAvailableChannel, "该 API Key 为此模型配置的自定义路由挂牌当前都不可用（已下架、暂停、被拦截或与路由配置冲突），且设置为不回落智能路由")
	// 内容安全：输入与输出命中同一个码、同一句固定文案，不透出审核服务的标签和原文
	errContentBlocked          = newErr(httpx.CodeContentBlocked, "请求或生成内容未通过内容安全检查，已中断")
	errContentCheckUnavailable = newErr(httpx.CodeContentCheckUnavailable, "内容安全检查服务暂时不可用，请稍后重试")
	errNotFoundPath            = &apiErr{Status: http.StatusNotFound, Code: httpx.CodeNotFound, Message: "接口不存在"}
)

// 附加提示词：未开偏好时智能路由不选 buyer 挂牌，被这一道清空时不悄悄放宽；
// 开了偏好、但本次输入加上附加提示词超出模型上下文长度时同一个 code、另一条文案（M4）。
var (
	errNoClean        = newErr(httpx.CodeNoCleanListing, "该模型当前只有附加提示词计入的挂牌；请在「路由配置」打开「允许附加提示词的挂牌」，或用「模型名@短码」指定挂牌")
	errNoCleanContext = newErr(httpx.CodeNoCleanListing, "该模型当前只有附加提示词计入的挂牌，本次输入加上附加提示词后超出模型上下文长度；请缩短输入")
)

func openAIType(code httpx.Code) string {
	switch code {
	case httpx.CodeInvalidAPIKey:
		return "authentication_error"
	case httpx.CodeInsufficientBalance, httpx.CodeGiftNotApplicable:
		return "insufficient_quota"
	case httpx.CodeKeyQuotaExceeded, httpx.CodeModelNotAllowed, httpx.CodeSelfListingNotAllowed, httpx.CodeRoutePreferenceConflict,
		httpx.CodeIPNotAllowed:
		return "permission_error"
	case httpx.CodeModelNotFound, httpx.CodeNotFound:
		return "not_found_error"
	case httpx.CodeRateLimitExceeded:
		return "rate_limit_error"
	case httpx.CodeInvalidRequest, httpx.CodeRequestTooLarge, httpx.CodeContentBlocked:
		return "invalid_request_error"
	case httpx.CodeContentCheckUnavailable:
		return "api_error"
	default:
		return "api_error"
	}
}

func anthropicType(code httpx.Code) string {
	switch code {
	case httpx.CodeInvalidAPIKey:
		return "authentication_error"
	case httpx.CodeInsufficientBalance, httpx.CodeGiftNotApplicable:
		return "billing_error"
	case httpx.CodeKeyQuotaExceeded, httpx.CodeModelNotAllowed, httpx.CodeSelfListingNotAllowed, httpx.CodeRoutePreferenceConflict,
		httpx.CodeIPNotAllowed:
		return "permission_error"
	case httpx.CodeModelNotFound, httpx.CodeNotFound:
		return "not_found_error"
	case httpx.CodeRequestTooLarge:
		return "request_too_large"
	case httpx.CodeRateLimitExceeded:
		return "rate_limit_error"
	case httpx.CodeInvalidRequest, httpx.CodeContentBlocked:
		return "invalid_request_error"
	case httpx.CodeContentCheckUnavailable:
		return "api_error"
	case httpx.CodeNoAvailableChannel, httpx.CodeNoOfficialListing, httpx.CodeNoNativeListing, httpx.CodeNoCleanListing:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

// helpOf 返回错误体的 help 相对路径：错误自带的优先，其次按错误码查表；NoHelp 时为空。
func helpOf(e *apiErr) string {
	switch {
	case e.NoHelp:
		return ""
	case e.Help != "":
		return e.Help
	}
	return httpx.HelpPath(e.Code)
}

// errorBody 返回错误体 JSON（不含换行）。
func errorBody(st style, e *apiErr, requestID string) []byte {
	var v any
	// help：控制台里去哪改的相对路径，平台扩展字段，与 OpenAI / Anthropic 现有字段不重名；没有对应页面的错误码不带。
	// help_url：同一页面的完整地址（主站 ST_PUBLIC_WEB_BASE + help），终端里可直接打开；没配主站地址时不带。
	help := helpOf(e)
	helpURL := httpx.HelpURL(help)
	addHelp := func(inner map[string]any) {
		if help != "" {
			inner["help"] = help
		}
		if helpURL != "" {
			inner["help_url"] = helpURL
		}
	}
	if st == styleAnthropic {
		inner := map[string]any{"type": anthropicType(e.Code), "code": e.Code, "message": e.Message}
		addHelp(inner)
		v = map[string]any{"type": "error", "error": inner, "request_id": requestID}
	} else {
		inner := map[string]any{"message": e.Message, "type": openAIType(e.Code), "code": e.Code, "param": nil, "request_id": requestID}
		addHelp(inner)
		v = map[string]any{"error": inner}
	}
	b, _ := json.Marshal(v)
	return b
}

// writeErr 写非流式错误响应。X-ST-Request-Id 已由 httpx.RequestMeta 写入。
func writeErr(w http.ResponseWriter, st style, e *apiErr, requestID string) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	if e.Code == httpx.CodeRateLimitExceeded && h.Get("Retry-After") == "" {
		h.Set("Retry-After", "1")
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(errorBody(st, e, requestID))
	_, _ = w.Write([]byte("\n"))
}

// streamErrorEvent 返回流式中途的平台错误分片（已经写出 200 之后）。chat：data: {"error":…}；messages：event: error。
func streamErrorEvent(st style, e *apiErr, requestID string) []byte {
	b := errorBody(st, e, requestID)
	if st == styleAnthropic {
		return append(append([]byte("event: error\ndata: "), b...), '\n', '\n')
	}
	return append(append([]byte("data: "), b...), '\n', '\n')
}
