package alisms

import "github.com/prometheus/client_golang/prometheus"

var (
	sendTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_sms_send_total",
		Help: "阿里云短信验证码发送次数，按用途和结果（ok/rate_limited/invalid_phone/config/unavailable）。",
	}, []string{"purpose", "result"})
	sendSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "st_sms_send_duration_seconds",
		Help:    "阿里云短信 SendSms 调用耗时。",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10},
	}, []string{"result"})
)

// Collectors 返回本包的 Prometheus 指标，由装配层注册到 /internal/metrics。
func Collectors() []prometheus.Collector { return []prometheus.Collector{sendTotal, sendSeconds} }
