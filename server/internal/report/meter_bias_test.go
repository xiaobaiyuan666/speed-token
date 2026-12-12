package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

// 计量偏差均值 = 近 7 天 Σ(上游可比量 − 平台计数) ÷ Σ平台计数，分输入、输出；
// 只算已计费、做了交叉校验、该侧已校准的记录；样本不足不出数。
func TestMeterBias7d(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	ins := func(st int16, at time.Time, cmpIn, mIn, cmpOut, mOut any, inUncal bool) {
		t.Helper()
		id := testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, KeyID: f.key, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o",
			In: 100, Out: 10, BillingState: st, At: at})
		if _, err := p.Exec(bg, `UPDATE usage_records SET meter_cmp_in = $2, meter_in = $3, meter_cmp_out = $4, meter_out = $5, in_uncalibrated = $6 WHERE id = $1`,
			id, cmpIn, mIn, cmpOut, mOut, inUncal); err != nil {
			t.Fatal(err)
		}
	}
	at := f.now.Add(-time.Hour)
	// 按 token 加权：输入 (1100−1000 + 2900−3000) ÷ 4000 = 0；输出 (220−200 + 330−300) ÷ 500 = +10%
	ins(enum.BillingCharged, at, 1100, 1000, 220, 200, false)
	ins(enum.BillingCharged, at, 2900, 3000, 330, 300, false)
	// 输入侧没校准：只算输出 (95−100) ÷ 100 → 输出合计 (20+30−5) ÷ 600 = 7.5%
	ins(enum.BillingCharged, at, 9000, 100, 95, 100, true)
	// 不计入：失败调用、没做交叉校验（可比量为空）、超出 7 天
	ins(enum.BillingFailed, at, 5000, 100, 500, 100, false)
	ins(enum.BillingCharged, at, nil, 100, nil, 100, false)
	ins(enum.BillingCharged, f.now.Add(-8*24*time.Hour), 5000, 100, 500, 100, false)

	got, err := meterBiases(bg, p, f.seller, []int64{f.lA, 42}, f.now.Add(-MeterBiasWindow), f.now, 2)
	if err != nil {
		t.Fatal(err)
	}
	b := got[f.lA]
	if b.InPPM == nil || *b.InPPM != 0 || b.InSamples != 2 || b.OutPPM == nil || *b.OutPPM != 75_000 || b.OutSamples != 3 || b.WindowDays != 7 {
		t.Fatalf("bias %+v in=%v out=%v", b, b.InPPM, b.OutPPM)
	}
	// 没有记录的挂牌：样本 0、不出数
	if e := got[42]; e.InPPM != nil || e.OutPPM != nil || e.InSamples != 0 {
		t.Fatalf("empty listing %+v", e)
	}
	// 样本门槛：输入 2 条 < 3 不出数，输出 3 条出数
	got, _ = meterBiases(bg, p, f.seller, []int64{f.lA}, f.now.Add(-MeterBiasWindow), f.now, 3)
	if b := got[f.lA]; b.InPPM != nil || b.OutPPM == nil {
		t.Fatalf("min samples %+v", b)
	}
	// 接口：默认门槛 50，样本不足 → null，字段照给
	r := call(t, f.h.sellQuality, testfx.UserCtx(bg, f.seller), "/api/console/sell/quality")
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	mb := r.Body["items"].([]any)[0].(map[string]any)["meter_bias_7d"].(map[string]any)
	if mb["in_ppm"] != nil || mb["out_ppm"] != nil || num(mb["out_samples"]) != 3 || num(mb["window_days"]) != 7 {
		t.Fatalf("api meter_bias_7d %v", mb)
	}
}
