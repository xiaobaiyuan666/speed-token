package alisms

import (
	"context"
	"errors"
	"net"
	"strings"

	"speedtoken/server/internal/platform/httpx"
)

// 适配器错误类别。SendCode 返回的错误都是 *SendError，可用 errors.Is 判断类别，
// 也可用 errors.As 取 *httpx.Error（429 / 400 / 503）。
var (
	// ErrRateLimited 是阿里云的号码级流控（同一号码 1 条/分、5 条/时、10 条/天等）。
	ErrRateLimited = errors.New("alisms: 号码发送太频繁")
	// ErrInvalidPhone 是手机号不合法（本地预检或阿里云 isv.MOBILE_NUMBER_ILLEGAL）。
	ErrInvalidPhone = errors.New("alisms: 手机号不合法")
	// ErrConfig 是签名、模板、AccessKey、权限、欠费等需要人处理的问题；会打 Error 日志告警。
	ErrConfig = errors.New("alisms: 短信配置或账号问题")
	// ErrUnavailable 是网络、超时、5xx、API 级限流等暂时性问题。
	ErrUnavailable = errors.New("alisms: 短信服务暂不可用")
)

// SendError 是一次发送失败的结构化描述。不含手机号和验证码，也不保留 SDK 的原始错误（其中可能带完整 URL）。
type SendError struct {
	Kind       error  // ErrRateLimited / ErrInvalidPhone / ErrConfig / ErrUnavailable 之一
	Code       string // 阿里云返回的 Code；本地错误为 local.*，网络错误为 net.*
	HTTPStatus int    // 阿里云响应的 HTTP 状态；没有响应为 0
	RequestID  string // 阿里云 RequestId，便于工单排查
	OutID      string // 我们生成的 OutId
	Message    string // 已脱敏的说明
	// MaybeSent 为 true 表示请求可能已到达阿里云（超时、连接中途断开），短信可能已经发出。
	// 适配器不会重试；由用户手动「重新发送」。
	MaybeSent bool
}

func (e *SendError) Error() string {
	var b strings.Builder
	b.WriteString(e.Kind.Error())
	if e.Code != "" {
		b.WriteString(" code=" + e.Code)
	}
	if e.RequestID != "" {
		b.WriteString(" request_id=" + e.RequestID)
	}
	if e.OutID != "" {
		b.WriteString(" out_id=" + e.OutID)
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

// Unwrap 同时给出类别哨兵和对应的用户可见业务错误。
func (e *SendError) Unwrap() []error { return []error{e.Kind, userError(e.Kind)} }

func userError(kind error) *httpx.Error {
	switch kind {
	case ErrRateLimited:
		return httpx.E(httpx.CodeTooManyRequests, "发送太频繁，请稍后再试")
	case ErrInvalidPhone:
		return httpx.E(httpx.CodeInvalidRequest, "手机号格式不对或无法接收短信")
	default:
		return httpx.E(httpx.CodeUnavailable, "短信发送失败，请稍后再试")
	}
}

// metricResult 是 st_sms_send_total 的 result 标签。
func metricResult(kind error) string {
	switch kind {
	case nil:
		return "ok"
	case ErrRateLimited:
		return "rate_limited"
	case ErrInvalidPhone:
		return "invalid_phone"
	case ErrConfig:
		return "config"
	default:
		return "unavailable"
	}
}

// 业务码映射。键是阿里云 Code。
var codeKinds = map[string]error{
	// 号码级流控
	"isv.BUSINESS_LIMIT_CONTROL": ErrRateLimited,
	"isv.DAY_LIMIT_CONTROL":      ErrRateLimited,
	// 号码问题
	"isv.MOBILE_NUMBER_ILLEGAL":   ErrInvalidPhone,
	"isv.MOBILE_COUNT_OVER_LIMIT": ErrInvalidPhone,
	// 签名、模板、参数（配置或审核）
	"isv.SMS_SIGNATURE_ILLEGAL":       ErrConfig,
	"isv.SMS_SIGN_ILLEGAL":            ErrConfig,
	"isv.SMS_TEMPLATE_ILLEGAL":        ErrConfig,
	"isv.TEMPLATE_MISSING_PARAMETERS": ErrConfig,
	"isv.TEMPLATE_PARAMS_ILLEGAL":     ErrConfig,
	"isv.INVALID_PARAMETERS":          ErrConfig,
	"isv.INVALID_JSON_PARAM":          ErrConfig,
	"isv.PARAM_LENGTH_LIMIT":          ErrConfig,
	"isv.BLACK_KEY_CONTROL_LIMIT":     ErrConfig,
	"isv.SMS_SIGNATURE_SCENE_ILLEGAL": ErrConfig,
	"isv.DENY_IP_RANGE":               ErrConfig,
	// 账号、欠费
	"isv.AMOUNT_NOT_ENOUGH":    ErrConfig,
	"isv.OUT_OF_SERVICE":       ErrConfig,
	"isv.ACCOUNT_NOT_EXISTS":   ErrConfig,
	"isv.ACCOUNT_ABNORMAL":     ErrConfig,
	"isv.PRODUCT_UN_SUBSCRIPT": ErrConfig,
	"isv.PRODUCT_UNSUBSCRIBE":  ErrConfig,
	"isp.RAM_PERMISSION_DENY":  ErrConfig,
	// 鉴权（AccessKey、签名算法、RAM）
	"SignatureDoesNotMatch":       ErrConfig,
	"IncompleteSignature":         ErrConfig,
	"InvalidAccessKeyId.NotFound": ErrConfig,
	"InvalidAccessKeyId.Inactive": ErrConfig,
	"InvalidAccessKeyId":          ErrConfig,
	"Forbidden.RAM":               ErrConfig,
	"Forbidden.NoPermission":      ErrConfig,
	"Forbidden.AccessKeyDisabled": ErrConfig,
	"NoPermission":                ErrConfig,
	"InvalidTimeStamp.Expired":    ErrUnavailable, // 本机时钟偏差，NTP 恢复后自愈；仍告警
	"SignatureNonceUsed":          ErrUnavailable,
	"isp.SYSTEM_ERROR":            ErrUnavailable,
	"ServiceUnavailable":          ErrUnavailable,
	"InternalError":               ErrUnavailable,
	"InternalFailure":             ErrUnavailable,
}

// classifyCode 把阿里云 Code（和 HTTP 状态）映射成错误类别。
func classifyCode(code string, status int) error {
	if k, ok := codeKinds[code]; ok {
		return k
	}
	switch {
	case strings.HasPrefix(code, "Throttling"):
		return ErrUnavailable // API 级 QPS 限流，与号码无关
	case strings.HasSuffix(code, "_LIMIT_CONTROL"):
		return ErrRateLimited
	case strings.HasPrefix(code, "Forbidden"), strings.HasPrefix(code, "InvalidAccessKeyId"):
		return ErrConfig
	case strings.HasPrefix(code, "isv."):
		return ErrConfig // 未列出的 isv.* 基本是调用方/账号问题，需要人看
	case status >= 500, strings.HasPrefix(code, "isp."):
		return ErrUnavailable
	case status == 429:
		return ErrUnavailable
	case status >= 400:
		return ErrConfig
	}
	return ErrUnavailable
}

// netError 把没有拿到响应的错误转成 SendError（不保留原始错误文本以外的任何东西）。
func netError(err error, outID string, redact func(string) string) *SendError {
	e := &SendError{Kind: ErrUnavailable, Code: "net.error", OutID: outID, MaybeSent: true}
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		e.Code, e.Message = "net.timeout", "请求超时，短信可能已发出"
	case errors.Is(err, context.Canceled):
		e.Code, e.Message = "net.canceled", "请求被取消，短信可能已发出"
	default:
		e.Message = redact(innermost(err).Error())
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			e.Code, e.MaybeSent = "net.dial", false // 连接都没建立，肯定没发出
		}
	}
	return e
}

// innermost 剥掉 *url.Error 这类带 URL 的外层，只留最里层原因。
func innermost(err error) error {
	for {
		u := errors.Unwrap(err)
		if u == nil {
			return err
		}
		err = u
	}
}
