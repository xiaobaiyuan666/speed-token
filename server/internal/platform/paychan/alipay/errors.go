package alipay

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	sdk "github.com/smartwalle/alipay/v3"
)

// 退款错误类别（「超时、重试」）。payment 把它写进 recharge_refunds.channel_error，财务据此判断能不能重试。
const (
	CategoryInsufficientFunds = "insufficient_funds" // 商户余额不足，充值后可原单号重试
	CategoryTradeNotFound     = "trade_not_found"    // 支付宝没有这笔交易
	CategoryRejected          = "rejected"           // 业务拒绝（金额不对、交易已结束等），不要原样重试
	CategoryUnavailable       = "unavailable"        // 网络、超时、系统繁忙或未识别的错误，可原单号重试
	CategoryNotFound          = "not_found"          // 查退款：支付宝没有这笔退款（未受理或失败），可原单号重试
)

// ErrTradeStatus 表示关单时交易状态不允许关闭（已支付或已关闭）：调用方应先查单，已付就按回调流程入账。
var ErrTradeStatus = errors.New("alipay: 交易状态不允许关闭（可能已支付或已关闭），请先查单")

// Error 是一次渠道调用的失败。不含金额以外的敏感数据；sub_msg 是支付宝给的说明。
type Error struct {
	Op       string // create / query / close / refund / refund_query
	Code     string // 支付宝网关码，如 40004；网络错误为空
	SubCode  string // 业务码，如 ACQ.TRADE_NOT_EXIST
	SubMsg   string
	Category string
	Cause    error // 网络或解析错误
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("alipay: %s 失败（%s）: %v", e.Op, e.Category, e.Cause)
	}
	return fmt.Sprintf("alipay: %s 失败（%s）: %s %s %s", e.Op, e.Category, e.Code, e.SubCode, e.SubMsg)
}

func (e *Error) Unwrap() error { return e.Cause }

// RefundErrorCategory 实现 paychan.RefundErrorClassifier（payment 写 channel_error 用），同 ErrorCategory。
func (c *Channel) RefundErrorCategory(err error) string { return ErrorCategory(err) }

// ErrorCategory 返回错误的类别；不是本包的错误返回 CategoryUnavailable。
func ErrorCategory(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Category
	}
	return CategoryUnavailable
}

// statusError 是网关返回的非 2xx 状态（SDK 不看状态码，由 statusTransport 转成错误）。
type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("alipay: 网关返回 HTTP %d", e.code) }

// errResponseSign 表示应答验签失败（不重试：要么配置错，要么被篡改）。
var errResponseSign = errors.New("alipay: 应答验签失败")

// 可重试的业务码：系统繁忙、未知错误、限流。
var retryableSubCodes = map[string]bool{
	"ACQ.SYSTEM_ERROR":     true,
	"isp.unknow-error":     true,
	"aop.unknow-error":     true,
	"isp.unknown-error":    true,
	"aop.ACQ.SYSTEM_ERROR": true,
	"isv.app-call-limited": true,
	"ACQ.REQUEST_TOO_FAST": true,
}

// apiError 把 SDK 返回的业务码转成 *Error（code=10000 返回 nil）。
func apiError(op string, e sdk.Error) *Error {
	if e.Code.IsSuccess() {
		return nil
	}
	return &Error{Op: op, Code: string(e.Code), SubCode: e.SubCode, SubMsg: e.SubMsg, Category: categoryOf(op, e.SubCode)}
}

func categoryOf(op, subCode string) string {
	switch subCode {
	case "ACQ.TRADE_NOT_EXIST":
		return CategoryTradeNotFound
	case "ACQ.SELLER_BALANCE_NOT_ENOUGH":
		return CategoryInsufficientFunds
	case "ACQ.REFUND_AMT_NOT_EQUAL_TOTAL", "ACQ.TRADE_HAS_FINISHED", "ACQ.REASON_TRADE_REFUND_FEE_ERR",
		"ACQ.TRADE_STATUS_ERROR", "ACQ.REFUND_FEE_ERROR", "ACQ.REASON_TRADE_BEEN_FREEZEN", "ACQ.TRADE_HAS_CLOSE",
		"ACQ.INVALID_PARAMETER", "ACQ.DISCORDANT_REPEAT_REQUEST", "ACQ.REASON_TRADE_STATUS_INVALID":
		return CategoryRejected
	}
	return CategoryUnavailable
}

// wrapCallError 把 SDK 调用返回的 error 转成 *Error。
func wrapCallError(op string, err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	var se *sdk.Error
	var sv sdk.Error
	switch {
	case errors.As(err, &se) && se != nil:
		sv = *se
	case errors.As(err, &sv):
	default:
		sv.Code = ""
	}
	if sv.Code != "" || sv.SubCode != "" {
		if ae := apiError(op, sv); ae != nil {
			return ae
		}
		// 业务码是成功却走到错误分支：应答缺签名（SDK 只在无签名时把应答当错误返回）。
		return &Error{Op: op, Category: CategoryUnavailable, Cause: fmt.Errorf("%w: 应答缺少签名", errResponseSign)}
	}
	if errors.Is(err, rsa.ErrVerification) || errors.Is(err, sdk.ErrAliPublicKeyNotFound) || errors.Is(err, sdk.ErrSignNotFound) {
		err = fmt.Errorf("%w: %v", errResponseSign, err)
	}
	return &Error{Op: op, Category: CategoryUnavailable, Cause: err}
}

// retryable：网络错误、超时、5xx、应答不是 JSON（多半是中间设备的错误页）、系统繁忙类业务码。
// 调用方保证只对幂等操作重试；parent ctx 已结束时不重试。
func retryable(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	if e.Cause == nil {
		return e.Code == string(sdk.CodeUnknowError) || retryableSubCodes[e.SubCode]
	}
	c := e.Cause
	if errors.Is(c, errResponseSign) {
		return false
	}
	var st *statusError
	if errors.As(c, &st) {
		return st.code >= 500 || st.code == http.StatusTooManyRequests
	}
	if errors.Is(c, context.DeadlineExceeded) || errors.Is(c, sdk.ErrBadResponse) {
		return true
	}
	var ne net.Error
	if errors.As(c, &ne) {
		return true
	}
	var se *json.SyntaxError
	if errors.As(c, &se) {
		return true
	}
	var oe *net.OpError
	return errors.As(c, &oe)
}

func defaultBackoff(attempt int) time.Duration {
	base := 200 * time.Millisecond << (2 * (attempt - 1)) // 200ms、800ms
	return base + rand.N(base/2)
}

// result 是指标的 result 标签。
func resultLabel(err error) string {
	if err == nil {
		return "ok"
	}
	var e *Error
	if errors.As(err, &e) {
		if e.Cause != nil {
			if errors.Is(e.Cause, errResponseSign) {
				return "bad_signature"
			}
			if errors.Is(e.Cause, context.DeadlineExceeded) {
				return "timeout"
			}
			return "error"
		}
		return e.Category
	}
	return "error"
}
