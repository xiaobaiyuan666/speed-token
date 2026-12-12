package wechatpay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"

	"speedtoken/server/internal/platform/paychan"
)

// Class 是错误类别（docs/07 第 2.0 节「错误分类」，与 aliyun.Classify 同口径）。
type Class int

const (
	ClassNone      Class = iota // 不是错误
	ClassRetryable              // 网络错误、超时、5xx、SYSTEM_ERROR
	ClassThrottled              // 429、FREQUENCY_LIMITED
	ClassDenied                 // 签名、权限类（SIGN_ERROR、NO_AUTH、商户号或证书配置错误）
	ClassNotFound               // ORDER_NOT_EXIST、RESOURCE_NOT_EXISTS
	ClassInvalid                // 其余 4xx、应答验签失败、业务状态不允许
)

func (c Class) String() string {
	switch c {
	case ClassNone:
		return "none"
	case ClassRetryable:
		return "retryable"
	case ClassThrottled:
		return "throttled"
	case ClassDenied:
		return "denied"
	case ClassNotFound:
		return "not_found"
	default:
		return "invalid"
	}
}

// 退款错误类别（写 recharge_refunds.channel_error，docs/07 第 2.4 节）。
const (
	CategoryInsufficientFunds = "insufficient_funds" // NOT_ENOUGH：商户号余额不足
	CategoryTradeNotFound     = "trade_not_found"    // RESOURCE_NOT_EXISTS
	CategoryAccountAbnormal   = "account_abnormal"   // USER_ACCOUNT_ABNORMAL / 退款状态 ABNORMAL：需商户平台人工处理
	CategoryRejected          = "rejected"           // INVALID_REQUEST、PARAM_ERROR 等：请求本身不被接受
	CategoryClosed            = "closed"             // 退款状态 CLOSED：退款关闭
	CategoryUnavailable       = "unavailable"        // 重试后仍是网络错误、5xx、限频
)

// Error 是渠道调用失败。Message 是微信返回的说明文字，不含我们的密钥或请求体。
type Error struct {
	Op         string // create/query/close/refund/refund_query
	Class      Class
	HTTPStatus int
	Code       string // 微信错误码，如 NOT_ENOUGH；网络错误为空
	Message    string
	Category   string // 退款错误类别；非退款操作为空
	RequestID  string
	Err        error // 底层错误（网络错误、应答验签失败）
}

func (e *Error) Error() string {
	s := fmt.Sprintf("wechatpay: %s 失败（%s", e.Op, e.Class)
	if e.HTTPStatus != 0 {
		s += fmt.Sprintf(" HTTP %d", e.HTTPStatus)
	}
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Category != "" {
		s += " category=" + e.Category
	}
	if e.RequestID != "" {
		s += " request_id=" + e.RequestID
	}
	s += "）"
	if e.Message != "" {
		s += "：" + e.Message
	} else if e.Err != nil {
		s += "：" + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// ErrOrderPaid 表示关单时发现订单已支付（ORDERPAID），调用方应先查单入账。
var ErrOrderPaid = errors.New("wechatpay: 订单已支付，不能关单")

// ErrRefundProcessing 表示退款仍在处理中（QueryRefund 查到 PROCESSING），稍后再查或等退款回调。
// 包了 paychan.ErrRefundProcessing，payment 不用 import 本包就能判断。
var ErrRefundProcessing = fmt.Errorf("wechatpay: %w", paychan.ErrRefundProcessing)

// ErrRefundNotFound 表示渠道侧没有这笔退款（QueryRefund 查到 RESOURCE_NOT_EXISTS）。
// 包了 paychan.ErrRefundNotFound。
var ErrRefundNotFound = fmt.Errorf("wechatpay: %w", paychan.ErrRefundNotFound)

// Classify 返回错误类别；nil 为 ClassNone。
func Classify(err error) Class {
	if err == nil {
		return ClassNone
	}
	var we *Error
	if errors.As(err, &we) {
		return we.Class
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ClassRetryable
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return ClassRetryable
	}
	return ClassInvalid
}

// RefundErrorCategory 实现 paychan.RefundErrorClassifier（payment 写 channel_error 用），同 RefundCategory。
func (c *Channel) RefundErrorCategory(err error) string { return RefundCategory(err) }

// RefundCategory 返回退款失败的错误类别（写 channel_error）；不是渠道错误时返回 unavailable。
func RefundCategory(err error) string {
	var we *Error
	if errors.As(err, &we) && we.Category != "" {
		return we.Category
	}
	return CategoryUnavailable
}

// classifyAPI 按 HTTP 状态和微信错误码分类。
func classifyAPI(status int, code string) Class {
	switch code {
	case "SYSTEM_ERROR", "BANK_ERROR":
		return ClassRetryable
	case "FREQUENCY_LIMITED", "FREQUENCY_LIMIT_EXCEED", "RATELIMIT_EXCEEDED":
		return ClassThrottled
	case "ORDER_NOT_EXIST", "ORDERNOTEXIST", "RESOURCE_NOT_EXISTS", "NOT_FOUND":
		return ClassNotFound
	case "SIGN_ERROR", "NO_AUTH", "MCH_NOT_EXISTS", "APPID_MCHID_NOT_MATCH", "INVALID_ACCOUNT":
		return ClassDenied
	}
	switch {
	case status == http.StatusTooManyRequests:
		return ClassThrottled
	case status >= 500:
		return ClassRetryable
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ClassDenied
	case status == http.StatusNotFound:
		return ClassNotFound
	}
	return ClassInvalid
}

// refundCategory 把退款接口的错误码映射到退款错误类别。
func refundCategory(class Class, code string) string {
	switch code {
	case "NOT_ENOUGH":
		return CategoryInsufficientFunds
	case "RESOURCE_NOT_EXISTS":
		return CategoryTradeNotFound
	case "USER_ACCOUNT_ABNORMAL":
		return CategoryAccountAbnormal
	}
	if class == ClassRetryable || class == ClassThrottled {
		return CategoryUnavailable
	}
	return CategoryRejected
}
