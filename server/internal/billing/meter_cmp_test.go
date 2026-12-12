package billing

import (
	"testing"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

// 交叉校验把上游可比量（输入扣 adj、输出推理不可见时去掉推理）带出来，入账抄进 usage_records.meter_cmp_*。
func TestCrossCheckCmpValues(t *testing.T) {
	tol := DefaultTolerance
	// 推理不可见：输出可比量 = 600 − 100；附加量 adj = 上游输入 1300 − 平台 1000 = 300（快照上限 400）
	up := engine.Usage{InputTokens: 1200, CacheReadTokens: 100, OutputTokens: 600, ReasoningTokens: 100}
	r := CrossCheckCal(up, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{Snapshot: 400, Bearer: enum.OverheadSeller}, Calibration{})
	if !r.Compared || r.CmpIn != 1300-r.Overhead || r.CmpOut != 500 {
		t.Fatalf("cmp: %+v overhead=%d", r, r.Overhead)
	}
	// 推理可见：输出可比量含推理
	r = CrossCheckCal(up, false, i64(1300), i64(600), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{OutReasoning: 100})
	if !r.Compared || r.CmpIn != 1300 || r.CmpOut != 600 {
		t.Fatalf("visible reasoning cmp: %+v", r)
	}
	// 不可校验（跳过计数、平台计数缺失）：不给可比量
	for _, rr := range []CheckResult{
		CrossCheckCal(up, false, i64(1000), i64(500), enum.CountTokenizer, true, true, tol, Overhead{}, Calibration{}),
		CrossCheckCal(up, false, nil, i64(500), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{}),
	} {
		if rr.Compared {
			t.Fatalf("unverifiable must not carry cmp: %+v", rr)
		}
	}
}

// 入账把可比量抄进 usage_records.meter_cmp_*：输出侧可比量是上游原值 2,000，与 meter_out 678 一起算偏差均值。
func TestIngestWritesMeterCmp(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	m := f.meter(f.listing)
	m.Usage.OutputTokens = 2_000
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	var cmpIn, cmpOut, mIn, mOut *int64
	if err := f.pool.QueryRow(f.ctx, `SELECT meter_cmp_in, meter_cmp_out, meter_in, meter_out FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&cmpIn, &cmpOut, &mIn, &mOut); err != nil {
		t.Fatal(err)
	}
	if cmpIn == nil || cmpOut == nil || mIn == nil || *cmpOut != 2_000 || *cmpIn != m.Usage.InputTotal() {
		t.Fatalf("meter_cmp in=%v out=%v meter_in=%v", cmpIn, cmpOut, mIn)
	}
}
