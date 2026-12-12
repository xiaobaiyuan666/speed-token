package billing

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/platform/enum"
)

// st_meter_checks_total 只读入账结论（meter_state / usage_source），映射到有限的结果标签。
func TestMeterCheckCounter(t *testing.T) {
	st := func(v int16) *int16 { return &v }
	cases := []struct {
		r    *record
		want string
	}{
		{&record{MeterState: st(enum.MeterConsistent)}, "ok"},
		{&record{MeterState: st(enum.MeterUnderReport)}, "under_report"},
		{&record{MeterState: st(enum.MeterRebilled)}, "deviated"},
		{&record{MeterState: st(enum.MeterDeviationRaw)}, "deviated"},
		{&record{MeterState: st(enum.MeterUnverifiable)}, "unverifiable"},
		{&record{UsageSource: enum.UsagePlatformEstimated}, "estimated"},
	}
	for _, c := range cases {
		before := testutil.ToFloat64(meterChecks.WithLabelValues(c.want))
		countMeterChecks([]*record{c.r})
		if d := testutil.ToFloat64(meterChecks.WithLabelValues(c.want)) - before; d != 1 {
			t.Errorf("%s: delta %v", c.want, d)
		}
	}
	// 没有结论（没有用量的失败调用等）不计
	if meterCheckCounter(&record{}) != nil || meterCheckCounter(nil) != nil {
		t.Fatal("record without meter state should not count")
	}
}
