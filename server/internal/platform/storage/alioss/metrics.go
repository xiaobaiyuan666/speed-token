package alioss

import (
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"speedtoken/server/internal/platform/storage"
)

var (
	requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_oss_requests_total",
		Help: "OSS 对象操作次数（op=put/get/delete；result=ok/not_found/too_large/forbidden/unavailable/error）。",
	}, []string{"op", "result"})
	latency = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "st_oss_request_duration_seconds",
		Help:    "OSS 对象操作耗时（含缓冲与 SDK 重试；get 只计到拿到响应头）。",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
	}, []string{"op"})
	readErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "st_oss_get_integrity_failed_total",
		Help: "下载正文 CRC64 与 OSS 返回值不一致的次数。",
	})
)

// Collectors 返回本包的指标，由装配层注册到 /internal/metrics。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{requests, latency, readErrors}
}

func observe(op string, start time.Time, errp *error) {
	latency.WithLabelValues(op).Observe(time.Since(start).Seconds())
	requests.WithLabelValues(op, resultLabel(*errp)).Inc()
}

func resultLabel(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, storage.ErrNotFound):
		return "not_found"
	case errors.Is(err, storage.ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrForbidden):
		return "forbidden"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}
