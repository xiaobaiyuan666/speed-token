package settlement

import "github.com/prometheus/client_golang/prometheus"

// st_settlement_invariant_violations_total：settlement.invariants（每日，worker）发现的不一致项数。
var invariantViolations = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "st_settlement_invariant_violations_total",
	Help: "结算不变量核对（平台科目借贷平衡、卖出收入台账 = 明细之和）发现的不一致项累计数。",
})

// Collectors 返回本包的指标（worker 注册）。
func Collectors() []prometheus.Collector { return []prometheus.Collector{invariantViolations} }
