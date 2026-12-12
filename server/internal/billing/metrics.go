package billing

import (
	"github.com/prometheus/client_golang/prometheus"

	"speedtoken/server/internal/platform/enum"
)

// st_meter_checks_total{result}：入账时计量交叉校验（CrossCheckCal）的结论，入账事务提交后按条计（worker 进程）。
// 只读判定结果，不改判定逻辑。result：ok（一致）、under_report（上游少报）、deviated（超容差，含已改判与只记录未改判）、
// unverifiable（无法校验）、estimated（平台估算，没有上游 usage 可比）。
var meterChecks = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "st_meter_checks_total",
	Help: "计量交叉校验结论（ok / under_report / deviated / unverifiable / estimated），按入账的用量记录计。",
}, []string{"result"})

var (
	meterOK           = meterChecks.WithLabelValues("ok")
	meterUnder        = meterChecks.WithLabelValues("under_report")
	meterDeviated     = meterChecks.WithLabelValues("deviated")
	meterUnverifiable = meterChecks.WithLabelValues("unverifiable")
	meterEstimated    = meterChecks.WithLabelValues("estimated")
)

// Collectors 返回本包的指标（worker 注册）。
func Collectors() []prometheus.Collector { return []prometheus.Collector{meterChecks} }

func countMeterChecks(rs []*record) {
	for _, r := range rs {
		if c := meterCheckCounter(r); c != nil {
			c.Inc()
		}
	}
}

func meterCheckCounter(r *record) prometheus.Counter {
	if r == nil {
		return nil
	}
	if r.MeterState == nil {
		if r.UsageSource == enum.UsagePlatformEstimated {
			return meterEstimated
		}
		return nil
	}
	switch *r.MeterState {
	case enum.MeterConsistent:
		return meterOK
	case enum.MeterUnderReport:
		return meterUnder
	case enum.MeterRebilled, enum.MeterDeviationRaw:
		return meterDeviated
	case enum.MeterUnverifiable:
		return meterUnverifiable
	}
	return nil
}
