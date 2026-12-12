package wechatpay

import "github.com/prometheus/client_golang/prometheus"

// 指标（docs/07 第 2.0 节「指标」）。channel 做成常量标签：支付宝包用同名指标、同样的帮助文字和标签名、
// channel="alipay"，两边的 Collectors() 可以注册进同一个 Registry 而不冲突。
// 同名指标的 Help 文本必须逐字一致（client_golang 的一致性检查），与 alipay/metrics.go 保持相同。
const (
	helpRequests       = "支付渠道出站调用次数（按渠道、操作、结果）。"
	helpCallbacks      = "支付渠道回调处理次数（按渠道、类型、结果）。"
	helpVerifyFailures = "支付渠道回调验签失败次数（按渠道、类型、原因）；大于 0 就该看一眼。"
)

var (
	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "st_payment_requests_total",
		Help:        helpRequests,
		ConstLabels: prometheus.Labels{"channel": Name},
	}, []string{"op", "result"})

	callbackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "st_payment_callback_total",
		Help:        helpCallbacks,
		ConstLabels: prometheus.Labels{"channel": Name},
	}, []string{"kind", "result"})

	verifyFailedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "st_payment_callback_verify_failed_total",
		Help:        helpVerifyFailures,
		ConstLabels: prometheus.Labels{"channel": Name},
	}, []string{"kind", "reason"})
)

// 回调验签失败原因（verify_failed 的 reason 标签）。
const (
	ReasonSignature        = "signature"
	ReasonTimestamp        = "timestamp"
	ReasonMerchantMismatch = "merchant_mismatch"
	ReasonDecrypt          = "decrypt"
	ReasonSignTest         = "signtest"
	ReasonUnknownSerial    = "unknown_serial"
)

// 预先建好已知（kind, reason）组合的 0 值子指标：Prometheus 没开 created-timestamp 零值注入，
// 第一次出现就是 1 的序列 increase() 算不出这一跳，「第一次验签失败」的告警会漏。新增原因时同步加到 ReasonSignature 一组常量里。
var verifyFailKinds = []string{"pay", "refund"}

var verifyFailReasons = []string{ReasonSignature, ReasonTimestamp, ReasonMerchantMismatch, ReasonDecrypt, ReasonSignTest, ReasonUnknownSerial}

func init() {
	for _, k := range verifyFailKinds {
		for _, r := range verifyFailReasons {
			verifyFailedTotal.WithLabelValues(k, r)
		}
	}
}

// Collectors 返回本包的指标，接入阶段注册到 /internal/metrics。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{requestsTotal, callbackTotal, verifyFailedTotal}
}

func resultLabel(err error) string {
	if err == nil {
		return "ok"
	}
	return Classify(err).String()
}
