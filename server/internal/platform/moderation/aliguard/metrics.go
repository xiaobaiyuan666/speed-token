package aliguard

import "github.com/prometheus/client_golang/prometheus"

// 指标。标签只有方向与结果，没有正文、用户、请求 ID。
var (
	requestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_moderation_requests_total",
		Help: "阿里云 AI 安全护栏实际发出的请求次数，按方向（input/output）和结果（成功为建议 pass/watch/mask/block；" +
			"失败为 timeout/throttled/denied/not_found/invalid/retryable/canceled）。",
	}, []string{"direction", "result"})
	requestSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "st_moderation_request_seconds",
		Help:    "阿里云 AI 安全护栏单次请求耗时（秒，含失败）。",
		Buckets: []float64{0.025, 0.05, 0.1, 0.2, 0.3, 0.5, 1, 1.5, 2, 3, 5},
	}, []string{"direction"})
)

// Collectors 返回本包的 Prometheus 指标，由装配层注册到 api 的 /internal/metrics。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{requestsTotal, requestSeconds}
}
