package alikms

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"strings"
	"sync"
	"time"
)

// class 是错误分类（「错误分类」表）。
type class int

const (
	classOK        class = iota
	classRetryable       // 网络错误、单次超时、5xx、ServiceUnavailable、InternalFailure
	classThrottled       // 429、Throttling*
	classDenied          // Forbidden.*、NoPermission、InvalidAccessKeyId*、SignatureDoesNotMatch、403
	classNotFound        // Forbidden.KeyNotFound、*NotFound
	classInvalid         // 其余 4xx、TLS 证书错误、应答无法解析
	classCanceled        // 调用方 ctx 取消或到期
)

func (c class) label() string {
	switch c {
	case classOK:
		return ResultOK
	case classThrottled:
		return ResultThrottled
	case classDenied:
		return ResultDenied
	default:
		return ResultError
	}
}

// apiError 是 SDK（darabonba-openapi）ClientError / ServerError / ThrottlingError 共有的方法。
type apiError interface {
	GetCode() *string
	GetStatusCode() *int
	GetRequestId() *string
}

func apiInfo(err error) (code, requestID string) {
	var ae apiError
	if errors.As(err, &ae) {
		if c := ae.GetCode(); c != nil {
			code = *c
		}
		if r := ae.GetRequestId(); r != nil {
			requestID = *r
		}
	}
	return code, requestID
}

// classify 给一次尝试的结果分类。parent 是调用方的 ctx（区分「调用方取消」与「单次超时」）。
func classify(parent context.Context, err error) class {
	if err == nil {
		return classOK
	}
	var ae apiError
	if errors.As(err, &ae) {
		status := 0
		if s := ae.GetStatusCode(); s != nil {
			status = *s
		}
		code := ""
		if c := ae.GetCode(); c != nil {
			code = *c
		}
		return classifyCode(status, code)
	}
	if parent.Err() != nil {
		return classCanceled
	}
	var uae x509.UnknownAuthorityError
	var hne x509.HostnameError
	var cve *tls.CertificateVerificationError
	if errors.As(err, &uae) || errors.As(err, &hne) || errors.As(err, &cve) {
		return classInvalid // 证书不对，重试也没用
	}
	// 其余都是网络层错误或单次超时（包括 context.DeadlineExceeded）。
	return classRetryable
}

func classifyCode(status int, code string) class {
	switch {
	case strings.Contains(code, "Throttling") || status == 429:
		return classThrottled
	case code == "Forbidden.KeyNotFound" || strings.HasSuffix(code, "NotFound") && !strings.HasPrefix(code, "InvalidAccessKeyId"):
		return classNotFound
	case strings.HasPrefix(code, "Forbidden") || code == "NoPermission" ||
		strings.HasPrefix(code, "InvalidAccessKeyId") || code == "SignatureDoesNotMatch" ||
		code == "IncompleteSignature" || code == "InvalidSecurityToken" || status == 401 || status == 403:
		return classDenied
	case status >= 500 || code == "ServiceUnavailable" || code == "InternalFailure" || code == "InternalError":
		return classRetryable
	case status >= 400:
		return classInvalid
	default:
		// 2xx 却解析失败等：不重试。
		return classInvalid
	}
}

// bucket 是进程内令牌桶（「限频与审计」）：超限立即失败，不排队。
type bucket struct {
	mu     sync.Mutex
	rate   float64 // 每秒补充
	cap    float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newBucket(qps float64, burst int, now func() time.Time) *bucket {
	return &bucket{rate: qps, cap: float64(burst), tokens: float64(burst), last: now(), now: now}
}

func (b *bucket) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.now()
	if el := t.Sub(b.last).Seconds(); el > 0 {
		b.tokens = min(b.cap, b.tokens+el*b.rate)
		b.last = t
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
