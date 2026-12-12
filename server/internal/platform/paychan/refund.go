package paychan

import (
	"context"
	"errors"
	"net/http"

	"speedtoken/server/internal/platform/money"
)

// 退款相关类型（docs/07 第 2.6 节）。payment 包里的同名类型是这里的别名，
// 所以 payment 对 `ch.(Refunder)` 等的类型断言能直接命中 wechatpay、alipay。

// RefundRequest 是原路退款请求。
type RefundRequest struct {
	OrderNo        string
	ChannelTradeNo string
	RefundNo       string
	Amount         money.Micros
	Total          money.Micros
}

// RefundResult 是退款受理结果。Done 为 false 表示渠道异步处理，结果走退款回调。
type RefundResult struct {
	ChannelRefundNo string
	Done            bool
}

// RefundNotify 是渠道退款结果通知（回调或主动查询）。
type RefundNotify struct {
	RefundNo        string
	ChannelRefundNo string
	Success         bool
	ErrorCategory   string
}

// Refunder 是渠道的退款能力。
type Refunder interface {
	Refund(ctx context.Context, req RefundRequest) (RefundResult, error)
}

// RefundNotifier 是渠道的退款回调验签能力。
type RefundNotifier interface {
	ParseRefundNotify(r *http.Request, body []byte) (RefundNotify, error)
	AckNotify(w http.ResponseWriter)
}

// Closer 是渠道的关单能力。
type Closer interface {
	CloseOrder(ctx context.Context, orderNo string) error
}

// RefundQuerier 是渠道的退款查询能力（对账补结果）。
type RefundQuerier interface {
	QueryRefund(ctx context.Context, refundNo string) (RefundNotify, error)
}

// OrderRefundQuerier 是必须带订单号才能查退款的渠道（支付宝 alipay.trade.fastpay.refund.query 要 out_trade_no）。
// payment.refund_query 先试 RefundQuerier，再试它。
type OrderRefundQuerier interface {
	QueryRefundOf(ctx context.Context, orderNo, refundNo string) (RefundNotify, error)
}

// RefundErrorClassifier 把渠道退款失败的错误归成类别（写 recharge_refunds.channel_error，如 insufficient_funds）。
// 渠道没实现时 payment 记 channel_refund_failed。
// 结果不明（超时、网络错误、5xx、SYSTEM_ERROR、限频、未识别的错误：请求可能已被渠道受理）必须归成
// RefundCategoryUnknown：payment 对这类错误不转人工，退款单留在 PROCESSING，等退款回调或 refund_query 查清。
type RefundErrorClassifier interface {
	RefundErrorCategory(err error) string
}

// RefundCategoryUnknown 是「渠道退款结果不明」的错误类别（微信、支付宝都用 unavailable）。
const RefundCategoryUnknown = "unavailable"

// ErrRefundProcessing 表示查退款时渠道仍在处理（稍后再查或等退款回调）。渠道的同类错误用 errors.Is 能匹配到它。
var ErrRefundProcessing = errors.New("paychan: 退款处理中")

// ErrRefundNotFound 表示渠道侧没有这笔退款（请求没到渠道，或渠道没受理）：payment 转人工，财务用原退款单号重试。
var ErrRefundNotFound = errors.New("paychan: 渠道侧没有这笔退款")
