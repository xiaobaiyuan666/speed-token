package httpx

import (
	"errors"
	"fmt"
	"net/http"
)

// Code 是对外错误码。推理接口的错误码由网关统一管理，
// 控制台另有 kyc_required、seller_agreement_required、individual_settlement_disabled。
// 「通用」一组是文档没有列出、底座补的控制台 / 管理端通用错误码，新增时在 README 登记。
type Code string

// 推理接口错误码。/v1/chat/completions 用 OpenAI 风格错误体，/v1/messages 用 Anthropic 风格错误体，code 相同。
const (
	CodeInvalidRequest          Code = "invalid_request"           // 400 请求体无法解析、max_tokens 超过模型输出上限等
	CodeInvalidAPIKey           Code = "invalid_api_key"           // 401 Key 不存在、已禁用、已过期，含账号被禁用后其 Key
	CodeInsufficientBalance     Code = "insufficient_balance"      // 402
	CodeGiftNotApplicable       Code = "gift_not_applicable"       // 402 只剩赠送余额而请求的不是自营挂牌
	CodeKeyQuotaExceeded        Code = "key_quota_exceeded"        // 403
	CodeModelNotAllowed         Code = "model_not_allowed"         // 403 模型不在 Key 范围内
	CodeSelfListingNotAllowed   Code = "self_listing_not_allowed"  // 403
	CodeRoutePreferenceConflict Code = "route_preference_conflict" // 403
	CodeModelNotFound           Code = "model_not_found"           // 404
	CodeRequestTooLarge         Code = "request_too_large"         // 413 超过 max_body_mb
	CodeRateLimitExceeded       Code = "rate_limit_exceeded"       // 429 Key 默认限速、上游限速、余额并发限制共用，message 写明哪一种
	CodeUpstreamError           Code = "upstream_error"            // 502
	CodeNoOfficialListing       Code = "no_official_listing"       // 503
	CodeNoNativeListing         Code = "no_native_listing"         // 503
	CodeNoCleanListing          Code = "no_clean_listing"          // 503 该模型可命中的挂牌都是附加提示词计入（buyer）且未开偏好
	CodeNoAvailableChannel      Code = "no_available_channel"      // 503 所有部署都失败或候选集为空，message 写明哪条限制
	CodeIPNotAllowed            Code = "ip_not_allowed"            // 403 调用 IP 不在该 API Key 的 IP 白名单内
	// 内容安全：输入或生成内容未通过检查。400 不计入卖家挂牌失败（billing addStats 跳过 400）；
	// message 固定「请求或生成内容未通过内容安全检查，已中断」，不透出审核服务的标签和原文。
	CodeContentBlocked Code = "content_blocked" // 400
	// 内容安全检查服务不可用（输入失败即拦）：不转发、不计费，可重试。
	CodeContentCheckUnavailable Code = "content_check_unavailable" // 503
)

// 控制台专有错误码。
const (
	CodeKYCRequired                  Code = "kyc_required"                   // 403
	CodeSellerAgreementRequired      Code = "seller_agreement_required"      // 403
	CodeIndividualSettlementDisabled Code = "individual_settlement_disabled" // 403
	CodeOverheadNotMeasured          Code = "overhead_not_measured"          // 409 改为「附加提示词由买家承担」需要平台已实测出附加量（> 0）
	CodeSensitiveConsentRequired     Code = "sensitive_consent_required"     // 403 实名、收款账户提交前没有有效的敏感个人信息单独同意（next = sensitive_consent）
)

// 通用错误码（底座补充，文档未列出）。
const (
	CodeUnauthorized Code = "unauthorized" // 401 未登录或会话失效（控制台、管理端）
	CodeForbidden    Code = "forbidden"    // 403 已登录但无权限（角色不符等）
	CodeCSRFFailed   Code = "csrf_failed"  // 403 CSRF 令牌缺失或不一致
	// CodePasswordChangeRequired 403：后台账号仍是系统签发的初始密码，须先改密
	CodePasswordChangeRequired Code = "password_change_required"
	CodeNotFound               Code = "not_found"            // 404 资源或路径不存在
	CodeMethodNotAllowed       Code = "method_not_allowed"   // 405
	CodeQuoteChanged           Code = "quote_changed"        // 409 指定挂牌当前的价格版本已不匹配
	CodeConflict               Code = "conflict"             // 409 状态冲突（如有进行中的结算申请时停用收款账户）
	CodeIdempotencyConflict    Code = "idempotency_conflict" // 409 同一 Idempotency-Key 的请求体不同
	CodeTooManyRequests        Code = "too_many_requests"    // 429 控制台接口限频（如验证码发送过于频繁）
	CodeInternal               Code = "internal_error"       // 500
	CodeNotImplemented         Code = "not_implemented"      // 501 接口已登记、尚未实现
	CodeUnavailable            Code = "service_unavailable"  // 503 依赖不可用
	// CodeSMSUnavailable 503：生产没有接入短信（精简上线，ST_SMS_PROVIDER 未设），发不了验证码：
	// 注册、验证码登录、找回密码暂时用不了；后台账号密码 + TOTP 登录不受影响
	CodeSMSUnavailable Code = "sms_unavailable"
)

var defaultStatus = map[Code]int{
	CodeInvalidRequest: 400, CodeInvalidAPIKey: 401, CodeInsufficientBalance: 402, CodeGiftNotApplicable: 402,
	CodeKeyQuotaExceeded: 403, CodeModelNotAllowed: 403, CodeSelfListingNotAllowed: 403, CodeRoutePreferenceConflict: 403,
	CodeModelNotFound: 404, CodeRequestTooLarge: 413, CodeRateLimitExceeded: 429, CodeUpstreamError: 502,
	CodeNoOfficialListing: 503, CodeNoNativeListing: 503, CodeNoCleanListing: 503, CodeNoAvailableChannel: 503,
	CodeKYCRequired: 403, CodeSellerAgreementRequired: 403, CodeIndividualSettlementDisabled: 403, CodeOverheadNotMeasured: 409,
	CodeSensitiveConsentRequired: 403, CodeUnauthorized: 401, CodeForbidden: 403, CodeCSRFFailed: 403, CodeNotFound: 404, CodeMethodNotAllowed: 405,
	CodeQuoteChanged: 409, CodeConflict: 409, CodeIdempotencyConflict: 409, CodeTooManyRequests: 429, CodeInternal: 500,
	CodeNotImplemented: 501, CodeUnavailable: 503, CodeIPNotAllowed: 403, CodePasswordChangeRequired: 403,
	CodeContentBlocked: 400, CodeContentCheckUnavailable: 503, CodeSMSUnavailable: 503,
}

// Status 返回错误码的默认 HTTP 状态。
func (c Code) Status() int {
	if s, ok := defaultStatus[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// Error 是业务错误。处理函数返回它，由 WriteError 写成统一错误体：
//
//	{"error":{"code":"...","message":"...","request_id":"...","next":"..."}}
type Error struct {
	Status  int // 0 表示用 Code 的默认状态
	Code    Code
	Message string // 给用户看的说明；不放上游原文、内部地址
	Next    string // 可选：下一步该去的页面标识（如 kyc_required 时为 "kyc"）
	Cause   error  // 内部原因，只进日志
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Cause }

// HTTPStatus 返回最终状态码。
func (e *Error) HTTPStatus() int {
	if e.Status != 0 {
		return e.Status
	}
	return e.Code.Status()
}

// E 构造业务错误。
func E(code Code, msg string) *Error { return &Error{Code: code, Message: msg} }

// Wrap 构造带内部原因的业务错误。
func Wrap(code Code, msg string, cause error) *Error {
	return &Error{Code: code, Message: msg, Cause: cause}
}

// WithNext 设置下一步页面标识。
func (e *Error) WithNext(next string) *Error { e.Next = next; return e }

// BadRequest 是 400 invalid_request 的简写。
func BadRequest(msg string) *Error { return E(CodeInvalidRequest, msg) }

// BadParam 是枚举、格式类参数错误：对外只说「参数错误」，字段与取值细节只进服务端日志。
func BadParam(detail string) *Error {
	return Wrap(CodeInvalidRequest, "参数错误，请刷新页面后重试", errors.New(detail))
}

// NotFound 是 404 not_found 的简写。
func NotFound(msg string) *Error { return E(CodeNotFound, msg) }

// Conflict 是 409 conflict 的简写。
func Conflict(msg string) *Error { return E(CodeConflict, msg) }

// AsError 把任意错误转成 *Error；不是业务错误的一律当 500，原因只进日志。
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: "服务内部错误", Cause: err}
}
