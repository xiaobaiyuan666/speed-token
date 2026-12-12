package alipay

import "github.com/prometheus/client_golang/prometheus"

// 指标。三个指标名与 wechatpay 共用，channel 标签用常量标签写死为 alipay；
// 同名指标注册到同一个 Registry 时，Help 文本与标签名集合必须完全一致（client_golang 的一致性检查），
// 各支付渠道的 Help 文本必须一致。
const (
	helpRequests       = "支付渠道出站调用次数（按渠道、操作、结果）。"
	helpCallbacks      = "支付渠道回调处理次数（按渠道、类型、结果）。"
	helpVerifyFailures = "支付渠道回调验签失败次数（按渠道、类型、原因）；大于 0 就该看一眼。"
)

var (
	constLabels = prometheus.Labels{"channel": Name}

	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_payment_requests_total", Help: helpRequests, ConstLabels: constLabels,
	}, []string{"op", "result"})

	callbackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_payment_callback_total", Help: helpCallbacks, ConstLabels: constLabels,
	}, []string{"kind", "result"})

	verifyFailedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_payment_callback_verify_failed_total", Help: helpVerifyFailures, ConstLabels: constLabels,
	}, []string{"kind", "reason"})
)

// 回调验签失败原因（verify_failed 的 reason 标签）。
const (
	reasonMalformed        = "malformed"
	reasonSignature        = "signature"
	reasonMerchantMismatch = "merchant_mismatch"
)

// 预先建好已知（kind, reason）组合的 0 值子指标：Prometheus 没开 created-timestamp 零值注入，
// 第一次出现就是 1 的序列 increase() 算不出这一跳，「第一次验签失败」的告警会漏。支付宝只有支付回调（kind = pay）。
var verifyFailReasons = []string{reasonMalformed, reasonSignature, reasonMerchantMismatch}

func init() {
	for _, r := range verifyFailReasons {
		verifyFailedTotal.WithLabelValues("pay", r)
	}
}

// Collectors 返回本包的指标，接入阶段注册到 /internal/metrics。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{requestsTotal, callbackTotal, verifyFailedTotal}
}
