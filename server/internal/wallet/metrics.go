package wallet

import "github.com/prometheus/client_golang/prometheus"

// 引擎预算熔断器的核对结果（CheckEngineSpend，wallet.invariants 每日一次，worker 进程）。
// 不带用户标签：明细在日志里（按用户），这里只给总数与最大偏差。
var (
	engineUnbounded = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "st_engine_users_unbounded",
		Help: "LiteLLM 里 max_budget 为空或带 budget_duration 的买家数（上次核对）；> 0 说明熔断器失效。",
	})
	engineBudgetDrift = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "st_engine_budget_drift_micros",
		Help: "引擎 user.spend 与业务侧「累计消费 + D」之差的最大绝对值（微元，上次核对），即业务侧推算剩余额与 LiteLLM 剩余额之差。",
	})
)

// Collectors 返回本包的指标（worker 注册）。
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{engineUnbounded, engineBudgetDrift}
}
