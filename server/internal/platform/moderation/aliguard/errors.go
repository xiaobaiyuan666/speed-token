package aliguard

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"

	"speedtoken/server/internal/platform/moderation"
)

// Class 是错误分类（「错误分类」同口径），也是 st_moderation_requests_total 的 result 取值。
type Class string

const (
	ClassRetryable Class = "retryable" // 网络错误、5xx、Code 500、ServiceUnavailable、InternalError
	ClassThrottled Class = "throttled" // Code 588（EXCEED_QUOTA）、HTTP 429、Throttling*
	ClassDenied    Class = "denied"    // Code 408（PERMISSION_DENY）、Forbidden*、NoPermission、InvalidAccessKeyId*、签名不对、401/403
	ClassNotFound  Class = "not_found" // *NotFound（接口、服务名、地域没开通）、HTTP 404
	ClassInvalid   Class = "invalid"   // Code 400（BAD_REQUEST）、其余 4xx、证书错误、应答无法解析
	ClassTimeout   Class = "timeout"   // Code 581、单次超时、调用方 ctx 到期
	ClassCanceled  Class = "canceled"  // 调用方 ctx 取消（如买家断开、流已结束）
)

// 各分类对应的哨兵。全部包装 moderation.ErrUnavailable（调用方按 content_safety_fail_mode 处理）；
// 超时、限流直接用 moderation 的 ErrTimeout / ErrRateLimited。
var (
	ErrRetryable = fmt.Errorf("%w：阿里云 AI 安全护栏暂时出错", moderation.ErrUnavailable)
	ErrDenied    = fmt.Errorf("%w：阿里云 AI 安全护栏拒绝访问（AccessKey、RAM 权限或未开通，需要人处理）", moderation.ErrUnavailable)
	ErrNotFound  = fmt.Errorf("%w：阿里云 AI 安全护栏接口或服务名不存在（检查 ST_MODERATION_SERVICE_*、地域）", moderation.ErrUnavailable)
	ErrInvalid   = fmt.Errorf("%w：阿里云 AI 安全护栏请求被拒或应答无法解析", moderation.ErrUnavailable)
	ErrCanceled  = fmt.Errorf("%w：检查被取消", moderation.ErrUnavailable)
)

func (c Class) kind() error {
	switch c {
	case ClassTimeout:
		return moderation.ErrTimeout
	case ClassThrottled:
		return moderation.ErrRateLimited
	case ClassDenied:
		return ErrDenied
	case ClassNotFound:
		return ErrNotFound
	case ClassInvalid:
		return ErrInvalid
	case ClassCanceled:
		return ErrCanceled
	}
	return ErrRetryable
}

// Error 是一次检查失败的结构化描述。只有分类、Code、HTTP 状态和 RequestId：
// 不保留 SDK 原始错误与服务商 Message（可能回显请求内容），更没有待审正文。
type Error struct {
	Class      Class
	Code       string // 服务商 Code（如 588、InvalidAccessKeyId.NotFound）；本地错误 local.*，网络错误 net.*
	HTTPStatus int    // 没有响应为 0
	RequestID  string // 服务商 RequestId（工单排查）
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Class.kind().Error())
	if e.Code != "" {
		b.WriteString(" code=" + e.Code)
	}
	if e.HTTPStatus != 0 {
		fmt.Fprintf(&b, " http_status=%d", e.HTTPStatus)
	}
	if e.RequestID != "" {
		b.WriteString(" request_id=" + e.RequestID)
	}
	return b.String()
}

// Unwrap 给出分类哨兵（errors.Is(err, moderation.ErrUnavailable) 恒为真）。
func (e *Error) Unwrap() error { return e.Class.kind() }

// apiError 是 SDK（darabonba-openapi）ClientError / ServerError / ThrottlingError 共有的方法。
type apiError interface {
	GetCode() *string
	GetStatusCode() *int
	GetRequestId() *string
}

var codeRe = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// Classify 给 SDK 调用返回的错误分类。parent 是调用方的 ctx（区分「调用方取消」与「超时」）。
func Classify(parent context.Context, err error) Class { return classify(parent, err).Class }

func classify(parent context.Context, err error) *Error {
	var ae apiError
	if errors.As(err, &ae) {
		e := &Error{}
		if s := ae.GetStatusCode(); s != nil {
			e.HTTPStatus = *s
		}
		if c := ae.GetCode(); c != nil && codeRe.MatchString(*c) {
			e.Code = *c
		}
		if r := ae.GetRequestId(); r != nil {
			e.RequestID = sanitizeID(*r)
		}
		if e.HTTPStatus != 0 || e.Code != "" {
			e.Class = classifyCode(e.HTTPStatus, e.Code)
			if e.Code == "" {
				e.Code = fmt.Sprintf("http.%d", e.HTTPStatus)
			}
			return e
		}
	}
	switch {
	case errors.Is(parent.Err(), context.Canceled):
		return &Error{Class: ClassCanceled, Code: "net.canceled"}
	case parent.Err() != nil, errors.Is(err, context.DeadlineExceeded):
		return &Error{Class: ClassTimeout, Code: "net.timeout"}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &Error{Class: ClassTimeout, Code: "net.timeout"}
	}
	var uae x509.UnknownAuthorityError
	var hne x509.HostnameError
	var cve *tls.CertificateVerificationError
	if errors.As(err, &uae) || errors.As(err, &hne) || errors.As(err, &cve) {
		return &Error{Class: ClassInvalid, Code: "net.tls"} // 证书不对，重试也没用
	}
	var syn *json.SyntaxError
	var ute *json.UnmarshalTypeError
	if errors.As(err, &syn) || errors.As(err, &ute) {
		return &Error{Class: ClassInvalid, Code: "net.bad_response"}
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return &Error{Class: ClassRetryable, Code: "net.dial"}
	}
	return &Error{Class: ClassRetryable, Code: "net.error"}
}

// classifyCode 按 HTTP 状态与 SDK 错误码（字符串）分类。
func classifyCode(status int, code string) Class {
	switch {
	case strings.Contains(code, "Throttling") || code == "588" || status == 429 || status == 588:
		return ClassThrottled
	case code == "581" || status == 581:
		return ClassTimeout
	case strings.HasPrefix(code, "Forbidden") || code == "NoPermission" || strings.HasPrefix(code, "InvalidAccessKeyId") ||
		code == "SignatureDoesNotMatch" || code == "IncompleteSignature" || code == "InvalidSecurityToken" ||
		code == "408" || status == 401 || status == 403:
		return ClassDenied
	case strings.HasSuffix(code, "NotFound") || status == 404:
		return ClassNotFound
	case status >= 500 || code == "ServiceUnavailable" || code == "InternalError" || code == "InternalFailure":
		return ClassRetryable
	}
	return ClassInvalid
}

// classifyBodyCode 按应答体里的 Code（HTTP 200 时 MultiModalGuard 用它表示业务结果）分类。
func classifyBodyCode(code int) Class {
	switch {
	case code == 588:
		return ClassThrottled
	case code == 581:
		return ClassTimeout
	case code == 408:
		return ClassDenied
	case code == 404:
		return ClassNotFound
	case code >= 500:
		return ClassRetryable
	}
	return ClassInvalid
}
