package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
)

func tptr(v int) *int { return &v }

// 输出吞吐样本：只取流式、成功、有首字时刻、买家没断开、本条计量没超容差、平台计数的可见输出 ≥ 20 token、
// 生成耗时 > 0 且速度不超过 TputMaxTokPerSec；分子用平台计数 MeterOut，不用上游 usage。
func TestTputSample(t *testing.T) {
	start := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	base := Meter{Stream: true, TTFTMs: tptr(500), StartedAt: start, EndedAt: start.Add(2500 * time.Millisecond), MeterOut: i64(120),
		Usage: engine.Usage{OutputTokens: 240}}
	if tok, ms, k := tputSample(base, false); k != tputOK || tok != 120 || ms != 2000 {
		t.Fatalf("base %d %d %v", tok, ms, k)
	}
	// 上游把 usage 报成 2 倍：样本仍按平台计数 120，不跟着翻倍
	inflated := base
	inflated.Usage.OutputTokens = 10_000
	if tok, _, k := tputSample(inflated, false); k != tputOK || tok != 120 {
		t.Fatalf("inflated usage %d %v", tok, k)
	}
	// 本条计量超容差：不计入
	if _, _, k := tputSample(base, true); k != tputNo {
		t.Fatalf("deviation should not sample: %v", k)
	}
	// 没有平台计数：不计入（不回退到上游 usage）
	noMeter := base
	noMeter.MeterOut = nil
	if _, _, k := tputSample(noMeter, false); k != tputNo {
		t.Fatalf("no meter_out should not sample: %v", k)
	}
	// 输出侧没校准（字符估算）照样按平台计数取样：估算值不受卖家 usage 影响
	uncal := base
	uncal.OutUncalibrated = true
	if tok, _, k := tputSample(uncal, false); k != tputOK || tok != 120 {
		t.Fatalf("uncalibrated %d %v", tok, k)
	}
	for name, m := range map[string]Meter{
		"non-stream": {Stream: false, TTFTMs: tptr(500), StartedAt: start, EndedAt: start.Add(2 * time.Second), MeterOut: i64(120)},
		"no ttft":    {Stream: true, StartedAt: start, EndedAt: start.Add(2 * time.Second), MeterOut: i64(120)},
		"disconnect": {Stream: true, TTFTMs: tptr(500), ClientDisconnected: true, StartedAt: start, EndedAt: start.Add(2 * time.Second), MeterOut: i64(120)},
		"no end":     {Stream: true, TTFTMs: tptr(500), StartedAt: start, MeterOut: i64(120)},
		"short":      {Stream: true, TTFTMs: tptr(500), StartedAt: start, EndedAt: start.Add(2 * time.Second), MeterOut: i64(TputMinOutTokens - 1)},
	} {
		if _, _, k := tputSample(m, false); k != tputNo {
			t.Fatalf("%s should not sample: %v", name, k)
		}
	}
	// 伪流式：500 token 在首字之后 2 毫秒内发完（250000 tok/s），以及生成耗时为 0：丢弃并单独计数
	burst := Meter{Stream: true, TTFTMs: tptr(1500), StartedAt: start, EndedAt: start.Add(1502 * time.Millisecond), MeterOut: i64(500)}
	if _, _, k := tputSample(burst, false); k != tputBurst {
		t.Fatalf("burst %v", k)
	}
	zero := Meter{Stream: true, TTFTMs: tptr(2000), StartedAt: start, EndedAt: start.Add(2 * time.Second), MeterOut: i64(120)}
	if _, _, k := tputSample(zero, false); k != tputBurst {
		t.Fatalf("zero gen %v", k)
	}
	// 上限边界：5000 token/s 正好可以，再快 1 token 就不行
	edge := Meter{Stream: true, TTFTMs: tptr(0), StartedAt: start, EndedAt: start.Add(100 * time.Millisecond), MeterOut: i64(TputMaxTokPerSec / 10)}
	if _, _, k := tputSample(edge, false); k != tputOK {
		t.Fatalf("edge %v", k)
	}
	edge.MeterOut = i64(TputMaxTokPerSec/10 + 1)
	if _, _, k := tputSample(edge, false); k != tputBurst {
		t.Fatalf("edge+1 %v", k)
	}
}

// 入账把吞吐样本累加进 listing_stats_5m（同一批两条流式样本 + 非流式 + 伪流式 + 多报 usage，一桶一条 UPSERT）。
func TestIngestTputStats(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	now := f.clk.Now()
	mk := func(stream bool, ttft int, dur time.Duration) Meter {
		m := f.meter(f.listing)
		m.Stream = stream
		m.TTFTMs = tptr(ttft)
		m.StartedAt, m.EndedAt = now.Add(-dur), now
		return m
	}
	// 第 4 条伪流式（首字后 2 毫秒发完 678 token）：不计样本、记 tput_burst_n；
	// 第 5 条上游把输出报成 2 倍（计量超容差，没开改判按上游计费）：不计样本，记 meter_dev_n
	inflated := mk(true, 300, 1800*time.Millisecond)
	inflated.Usage.OutputTokens = 1356
	ms := []Meter{mk(true, 300, 1800*time.Millisecond), mk(true, 200, 1200*time.Millisecond), mk(false, 900, time.Second),
		mk(true, 300, 302*time.Millisecond), inflated}
	if err := f.svc.SubmitMeters(f.ctx, ms); err != nil {
		t.Fatal(err)
	}
	// 每条输出 678：两条流式样本 → 1356 token、(1500 + 1000) 毫秒
	if v := f.scalar(`SELECT sum(tput_out_tokens * 1000000 + tput_gen_ms * 10 + tput_n)::bigint FROM listing_stats_5m WHERE listing_id = $1`, f.listing); v != 1356*1_000_000+2500*10+2 {
		t.Fatalf("tput stats %d", v)
	}
	if v := f.scalar(`SELECT sum(req_n * 10000 + tput_burst_n * 100 + meter_dev_n)::bigint FROM listing_stats_5m WHERE listing_id = $1`, f.listing); v != 5*10000+1*100+1 {
		t.Fatalf("req / burst / meter_dev %d", v)
	}
}
