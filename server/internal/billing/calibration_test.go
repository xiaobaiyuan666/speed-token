package billing

import (
	"testing"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

// 平台计数没有校准的一侧「只记录」——不判超容差、不改判、不算少报；附加量扣减照旧。
func TestCrossCheckCalibration(t *testing.T) {
	tol := DefaultTolerance
	// 实测场景一：GPT 中文平台少数约 16%，正常卖家被判输入超容差并改判
	up := engine.Usage{InputTokens: 1160, OutputTokens: 500}
	if r := CrossCheck(up, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{}); r.MeterState != enum.MeterRebilled {
		t.Fatalf("precondition: uncalibrated chinese would be rebilled: %+v", r)
	}
	r := CrossCheckCal(up, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{InUncalibrated: true})
	if r.Deviation() || r.MeterState != enum.MeterConsistent || r.Billed != up || r.UsageSource != enum.UsageUpstream {
		t.Fatalf("input uncalibrated must not rebill: %+v", r)
	}
	// 输出侧照常判：输出高报仍改判输出
	up2 := engine.Usage{InputTokens: 1160, OutputTokens: 900}
	r = CrossCheckCal(up2, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{InUncalibrated: true})
	if r.DevIn || !r.DevOut || r.MeterState != enum.MeterRebilled || r.Billed.InputTokens != 1160 || r.Billed.OutputTokens != 500 {
		t.Fatalf("output side still judged: %+v", r)
	}
	// 实测场景二：DeepSeek 中文平台多数约 37%，上游比平台少，原来记「少报」；没校准时不下这个结论
	up3 := engine.Usage{InputTokens: 730, OutputTokens: 500}
	r = CrossCheckCal(up3, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{InUncalibrated: true})
	if r.MeterState != enum.MeterConsistent {
		t.Fatalf("uncalibrated under-report is not a finding: %+v", r)
	}
	// 两侧都没校准：无法校验，附加量照常扣（seller 承担）
	upOH := engine.Usage{InputTokens: 5160, OutputTokens: 500}
	r = CrossCheckCal(upOH, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol,
		Overhead{Snapshot: 4000, Bearer: enum.OverheadSeller}, Calibration{InUncalibrated: true, OutUncalibrated: true})
	if r.MeterState != enum.MeterUnverifiable || r.Deviation() || r.Overhead != 4000 || !r.Deducted || r.Billed.InputTokens != 1160 {
		t.Fatalf("both uncalibrated: %+v", r)
	}
	// 零值 Calibration 与 CrossCheck 逐字段相同
	for _, u := range []engine.Usage{up, up2, up3, upOH} {
		a := CrossCheck(u, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{Snapshot: 4000})
		b := CrossCheckCal(u, false, i64(1000), i64(500), enum.CountTokenizer, false, true, tol, Overhead{Snapshot: 4000}, Calibration{})
		if a != b {
			t.Fatalf("zero calibration differs: %+v vs %+v", a, b)
		}
	}
}

// 入账：request_meters 的 in_uncalibrated / out_uncalibrated 读进来、抄进 usage_records；没校准的一侧超出容差也不改判、不记风控事件、不计 meter_dev_n。
func TestPollMetersUncalibrated(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	ins := func(m Meter, inUncal, outUncal bool) {
		f.exec(`INSERT INTO request_meters (request_id, listing_id, model_code, in_count, out_count, count_method, count_skipped, upstream_in, upstream_out,
			created_at, call_type, is_stream, usage_seen, content_forwarded, client_disconnected, status_code, started_at, ended_at, user_id,
			base_request_id, attempt, pinned, in_uncalibrated, out_uncalibrated)
			VALUES ($1, $2, 'deepseek-chat', 1000, 100, 1, false, 1300, 100, $3, 1, false, true, true, false, 200, $3, $4, $5, $1, 0, false, $6, $7)`,
			m.RequestID, f.listing, m.StartedAt, m.EndedAt, f.buyer, inUncal, outUncal)
	}
	uncal := f.meter(f.listing)
	ins(uncal, true, false)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 1 {
		t.Fatalf("poll %d %v", n, err)
	}
	r := f.ohRecord(uncal.RequestID)
	if r.in != 1300 || r.state != enum.MeterConsistent || r.src != enum.UsageUpstream {
		t.Fatalf("uncalibrated input must bill upstream as-is: %+v", r)
	}
	var inU, outU bool
	_ = f.pool.QueryRow(f.ctx, `SELECT in_uncalibrated, out_uncalibrated FROM usage_records WHERE litellm_call_id = $1`, uncal.RequestID).Scan(&inU, &outU)
	if !inU || outU {
		t.Fatalf("flags %v %v", inU, outU)
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = 'metering_mismatch'`); n != 0 {
		t.Fatalf("risk events %d", n)
	}
	if n := f.scalar(`SELECT COALESCE(sum(meter_dev_n), 0) FROM listing_stats_5m WHERE listing_id = $1`, f.listing); n != 0 {
		t.Fatalf("meter_dev_n %d", n)
	}
	// 对照：同样的偏差、计数已校准 → 改判
	cal := f.meter(f.listing)
	ins(cal, false, false)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 1 {
		t.Fatalf("poll %d %v", n, err)
	}
	if r := f.ohRecord(cal.RequestID); r.in != 1000 || r.state != enum.MeterRebilled {
		t.Fatalf("calibrated deviation should rebill: %+v", r)
	}
}

// （审查）：输入侧没校准、seller 承担时 adj 夹在 [min, max]。
func TestUncalibratedSellerAdjClamped(t *testing.T) {
	tol := DefaultTolerance
	sell := Overhead{Snapshot: 1000, Min: 1000, Bearer: enum.OverheadSeller}
	// 例一：DeepSeek 中文平台多数 37%。真实内容 3000 + 附加 1000 = 上游 4000，平台计数 4110 → 公式 adj = 0，买家替卖家付附加量
	up := engine.Usage{InputTokens: 4000, OutputTokens: 100}
	r := CrossCheckCal(up, false, i64(4110), i64(100), enum.CountTokenizer, false, true, tol, sell, Calibration{InUncalibrated: true})
	if r.Overhead != 1000 || !r.Deducted || r.Billed.InputTokens != 3000 || r.MeterState != enum.MeterConsistent {
		t.Fatalf("uncal seller floor: %+v", r)
	}
	// 已校准时不加下限（上游某次没注入只扣实际多出的部分）
	r = CrossCheckCal(up, false, i64(4110), i64(100), enum.CountTokenizer, false, true, tol, sell, Calibration{})
	if r.Overhead != 0 {
		t.Fatalf("calibrated keeps formula: %+v", r)
	}
	// 下限截到上游输入总量
	r = CrossCheckCal(engine.Usage{InputTokens: 600, OutputTokens: 1}, false, i64(900), i64(1), enum.CountTokenizer, false, true, tol, sell,
		Calibration{InUncalibrated: true})
	if r.Overhead != 600 || r.Billed.InputTokens != 0 {
		t.Fatalf("floor capped by upstream: %+v", r)
	}
	// 例二：GPT 中文平台少数 16%，附加量不固定 [4100, 22860]：公式 adj = 7300（真实附加 4100），上限 max 不变——多扣的是卖家，买家不多付
	gpt := Overhead{Snapshot: 22860, Min: 4100, Bearer: enum.OverheadSeller}
	r = CrossCheckCal(engine.Usage{InputTokens: 24100, OutputTokens: 1}, false, i64(16800), i64(1), enum.CountTokenizer, false, true, tol, gpt,
		Calibration{InUncalibrated: true})
	if r.Overhead != 7300 || r.Billed.InputTokens != 16800 {
		t.Fatalf("upper bound stays max: %+v", r)
	}
	// buyer 承担：不受影响（照常计费，adj 只用于核对）
	buy := Overhead{Snapshot: 1000, Min: 1000, Bearer: enum.OverheadBuyer}
	r = CrossCheckCal(up, false, i64(4110), i64(100), enum.CountTokenizer, false, true, tol, buy, Calibration{InUncalibrated: true})
	if r.Overhead != 0 || r.Deducted || r.Billed != up {
		t.Fatalf("buyer unaffected: %+v", r)
	}
	// 旧行没有 min 快照：不设下限
	r = CrossCheckCal(up, false, i64(4110), i64(100), enum.CountTokenizer, false, true, tol, Overhead{Snapshot: 1000, Bearer: enum.OverheadSeller},
		Calibration{InUncalibrated: true})
	if r.Overhead != 0 {
		t.Fatalf("no min snapshot: %+v", r)
	}
}

// 可见推理（审查发现）：DeepSeek 思考模式返回 reasoning_content，平台计数含它（OutReasoning 是其中推理部分），
// 上游 completion_tokens 也含推理并另报 reasoning_tokens。两边都比总量：诚实卖家一致；虚报超容差照判；改判输出 = 平台计数总量，推理不算两遍。
func TestCrossCheckVisibleReasoning(t *testing.T) {
	tol := DefaultTolerance
	const R, C = int64(800), int64(200) // 推理 800、正文 200
	cal := Calibration{OutReasoning: R}
	// 诚实：上游输出 1000（含推理 800），平台 1000
	honest := engine.Usage{InputTokens: 100, OutputTokens: R + C, ReasoningTokens: R}
	r := CrossCheckCal(honest, false, i64(100), i64(R+C), enum.CountTokenizer, false, true, tol, Overhead{}, cal)
	if r.Deviation() || r.MeterState != enum.MeterConsistent {
		t.Fatalf("honest seller with visible reasoning: %+v", r)
	}
	// 旧口径（不知道有可见推理）会把诚实卖家记成少报
	if old := CrossCheckCal(honest, false, i64(100), i64(R+C), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{}); old.MeterState != enum.MeterUnderReport {
		t.Fatalf("precondition: old rule marks under_report: %+v", old)
	}
	// 虚报 500（在推理量以内，旧口径查不出）：超 10% 容差，改判输出 = 平台总量 1000，推理不重复加
	inflated := engine.Usage{InputTokens: 100, OutputTokens: R + C + 500, ReasoningTokens: R}
	r = CrossCheckCal(inflated, false, i64(100), i64(R+C), enum.CountTokenizer, false, true, tol, Overhead{}, cal)
	if !r.DevOut || r.MeterState != enum.MeterRebilled || r.Billed.OutputTokens != R+C || r.Billed.ReasoningTokens != R {
		t.Fatalf("inflated with visible reasoning: %+v", r)
	}
	// 上游没报 reasoning_tokens（推理含在输出里）：同样按总量比
	noDetail := engine.Usage{InputTokens: 100, OutputTokens: R + C}
	r = CrossCheckCal(noDetail, false, i64(100), i64(R+C), enum.CountTokenizer, false, true, tol, Overhead{}, cal)
	if r.Deviation() || r.MeterState != enum.MeterConsistent {
		t.Fatalf("no reasoning detail: %+v", r)
	}
	// 推理不可见（o 系列）：照旧「输出 − 推理」比正文，改判 = 平台计数 + 上游推理
	hidden := engine.Usage{InputTokens: 100, OutputTokens: 900, ReasoningTokens: 200}
	r = CrossCheckCal(hidden, false, i64(100), i64(500), enum.CountTokenizer, false, true, tol, Overhead{}, Calibration{})
	if !r.DevOut || r.Billed.OutputTokens != 700 {
		t.Fatalf("hidden reasoning: %+v", r)
	}
}
