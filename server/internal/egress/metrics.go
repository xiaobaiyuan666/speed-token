package egress

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// 上游出站代理的指标，在 egress 进程的健康端口 /metrics 输出。
// 标签都是有限集合：mode（connect = 4750 CONNECT 隧道，plain = 4750 明文代理（只有开发白名单），reverse = 4751 卖家代理反代）、
// result、reason（本包的拒绝 / 失败原因常量）、direction。不放主机名、IP、资产 ID（明细在 egress_denied_logs 与访问日志里）。
const (
	modeConnect = "connect"
	modePlain   = "plain"
	modeReverse = "reverse"
)

var (
	egressActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "st_egress_connections_active",
		Help: "上游出站代理正在转发的连接 / 请求数（connect、plain 是隧道与明文请求，reverse 是经卖家代理的请求）。",
	}, []string{"mode"})
	egressRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_egress_requests_total",
		Help: "上游出站代理处理的请求按结果：allowed / ok、denied、failed、busy、dial_failed、not_found、client_canceled、error；reason 是拒绝或失败原因码，没有时为 none。",
	}, []string{"mode", "result", "reason"})
	egressBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_egress_bytes_total",
		Help: "上游出站代理转发的字节数（up = 发往上游，只有 CONNECT 隧道统计；down = 回给调用方）。隧道结束时一次性计入。",
	}, []string{"mode", "direction"})

	activeConnect = egressActive.WithLabelValues(modeConnect)
	activePlain   = egressActive.WithLabelValues(modePlain)
	activeReverse = egressActive.WithLabelValues(modeReverse)

	bytesConnectUp   = egressBytes.WithLabelValues(modeConnect, "up")
	bytesConnectDown = egressBytes.WithLabelValues(modeConnect, "down")
	bytesPlainDown   = egressBytes.WithLabelValues(modePlain, "down")
	bytesReverseDown = egressBytes.WithLabelValues(modeReverse, "down")
)

// 预先建好「并发名额用尽」三种 mode 的 0 值子指标：Prometheus 没开 created-timestamp 零值注入，
// 第一次出现就是 1 的序列 increase() 算不出这一跳，EgressBusy 会漏掉第一次。其余 result × reason 是开放集合，靠告警规则的
// 「新出现的序列按当前值算」兜底（speedtoken-app.yml）。
func init() {
	for _, m := range []string{modeConnect, modePlain, modeReverse} {
		reqCache.LoadOrStore(reqKey{m, "busy", "none"}, egressRequests.WithLabelValues(m, "busy", "none"))
	}
}

// Collectors 返回 egress 进程的指标。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{egressActive, egressRequests, egressBytes}
}

type reqKey struct{ mode, result, reason string }

var reqCache sync.Map // reqKey → prometheus.Counter

func countRequest(mode, result, reason string) {
	if reason == "" {
		reason = "none"
	}
	k := reqKey{mode, result, reason}
	c, ok := reqCache.Load(k)
	if !ok {
		c, _ = reqCache.LoadOrStore(k, egressRequests.WithLabelValues(mode, result, reason))
	}
	c.(prometheus.Counter).Inc()
}

func modeOf(method string) string {
	if method == "CONNECT" {
		return modeConnect
	}
	return modePlain
}

func addBytes(c prometheus.Counter, n int64) {
	if n > 0 {
		c.Add(float64(n))
	}
}
