package wiring

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"speedtoken/server/internal/admin"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/gateway"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/auth/alisms"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/metrics"
	"speedtoken/server/internal/platform/moderation/aliguard"
	"speedtoken/server/internal/platform/paychan/alipay"
	"speedtoken/server/internal/platform/paychan/wechatpay"
	"speedtoken/server/internal/platform/storage/alioss"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

// MetricsRegistry 按进程建 Prometheus Registry：每个进程只注册自己会产出的指标。
//
//	api     HTTP（st_http_*）、网关（st_gateway_*）、后台登录失败、支付渠道（回调验签失败等）、短信、对象存储、
//	        阿里云 AI 安全护栏（st_moderation_*，没配护栏时没有样本）
//	worker  计量校验（st_meter_checks_total）、引擎预算核对、引擎核对（st_engine_reconcile_*）、结算不变量、任务新鲜度、支付渠道（查单、关单、查退款）
//	probe   任务新鲜度、对象存储（写验真证据包）
//
// 三个进程都有 st_kms_decrypt_total（信封层计数）与 st_kms_requests_total / st_kms_request_seconds（云 KMS 实际请求，
// 开发环境的本地 KMS 没有样本），注册时加 proc 常量标签。worker 不用对象存储（生产不给 OSS 凭证），不注册 st_oss_*。
// egress 不构造 Deps，在 egress.Run 里用 egress.Collectors() 自建。
func MetricsRegistry(proc app.Process) *prometheus.Registry {
	var cs []prometheus.Collector
	switch proc {
	case app.ProcAPI:
		cs = append(cs, metrics.HTTPCollectors()...)
		cs = append(cs, gateway.Collectors()...)
		cs = append(cs, admin.Collectors()...)
		cs = append(cs, alipay.Collectors()...)
		cs = append(cs, wechatpay.Collectors()...)
		cs = append(cs, alisms.Collectors()...)
		cs = append(cs, auth.CodeCollectors()...) // 验证码短信全平台日预算
		cs = append(cs, alioss.Collectors()...)
		cs = append(cs, aliguard.Collectors()...) // 内容安全第二层（护栏）请求次数与耗时
	case app.ProcWorker:
		cs = append(cs, metrics.JobCollectors()...)
		cs = append(cs, billing.Collectors()...)
		cs = append(cs, wallet.Collectors()...)
		cs = append(cs, settlement.Collectors()...)
		cs = append(cs, admin.WorkerCollectors()...) // 每小时引擎核对
		cs = append(cs, alipay.Collectors()...)
		cs = append(cs, wechatpay.Collectors()...)
	case app.ProcProbe:
		cs = append(cs, metrics.JobCollectors()...)
		cs = append(cs, alioss.Collectors()...)
	}
	reg := metrics.NewRegistry(cs...)
	prometheus.WrapRegistererWith(prometheus.Labels{"proc": string(proc)}, reg).MustRegister(append(crypto.Collectors(), kmsRequestsTotal, kmsRequestSeconds)...)
	return reg
}

// 云 KMS（alikms）每次真正发出的请求（含重试）：alikms.Hooks.OnRequest 接 KMSRequestHook。
// st_kms_decrypt_total 由信封层（crypto 包）统一计，alikms.Hooks.OnDecrypt 不接，否则重复计数。
var (
	kmsRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_kms_requests_total",
		Help: "云 KMS 实际发出的请求次数（按操作 encrypt/decrypt、结果 ok/throttled/denied/error，含重试）。",
	}, []string{"op", "result"})
	kmsRequestSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "st_kms_request_seconds",
		Help:    "云 KMS 单次请求耗时（秒，含失败的尝试）。",
		Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	}, []string{"op"})
)

// KMSRequestHook 是 alikms.Hooks.OnRequest：在调用方 goroutine 里同步执行，只做计数。
func KMSRequestHook(op, result string, d time.Duration) {
	kmsRequestsTotal.WithLabelValues(op, result).Inc()
	kmsRequestSeconds.WithLabelValues(op).Observe(d.Seconds())
}
