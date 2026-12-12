package upcost

import (
	"reflect"
	"testing"
)

func p64(v int64) *int64 { return &v }

func basis(in, out int64, cache ...int64) Basis {
	b := Basis{In: p64(in), Out: p64(out)}
	if len(cache) == 2 {
		b.CacheRead, b.CacheWrite = p64(cache[0]), p64(cache[1])
	}
	return b
}

// 方案 3.6.3 三个算例：加价 10%、费率 0.6%、汇率 1.0。
func TestWorkedExamples(t *testing.T) {
	const markup, fee, fx = 100_000, 6_000, Unit
	cases := []struct {
		name          string
		b             Basis
		mult          int64
		wantIn, wantO int64
	}{
		{"Kiro 0.7", basis(15_000_000, 75_000_000), 700_000, 11_619_800, 58_098_600},
		{"Max 1.3", basis(15_000_000, 75_000_000), 1_300_000, 21_579_500, 107_897_400},
		{"ChatGPT-Pro 0.15", basis(2_000_000, 8_000_000), 150_000, 332_000, 1_328_000},
	}
	for _, c := range cases {
		cost := Cost(c.b, c.mult, Unit, fx, 0)
		tg, ok := Targets(cost, markup, fee, 0, 0)
		if !ok || tg.Prices.In != c.wantIn || tg.Prices.Out != c.wantO {
			t.Fatalf("%s: ok=%v got %d/%d want %d/%d (cost %d/%d)", c.name, ok, tg.Prices.In, tg.Prices.Out, c.wantIn, c.wantO, *cost.In, *cost.Out)
		}
		if tg.Prices.In%PriceStep != 0 || tg.Prices.Out%PriceStep != 0 {
			t.Fatal("must be on price step")
		}
		if tg.CacheKnown || tg.Prices.CacheRead != 0 {
			t.Fatalf("%s: cache must be unknown", c.name)
		}
	}
	// Max 1.3 的成本：19.5 / 97.5 元
	c := Cost(basis(15_000_000, 75_000_000), 1_300_000, Unit, fx, 0)
	if *c.In != 19_500_000 || *c.Out != 97_500_000 {
		t.Fatalf("cost %d/%d", *c.In, *c.Out)
	}
}

func TestCostRoundingAndFactors(t *testing.T) {
	// 汇率 7.2、倍率 1.2、峰时 1.5、开销 3%：1 微美元 × 1.2 × 1.5 × 7.2 × 1.03 = 13.3488 → 向上取整 14
	c := Cost(basis(1, 1), 1_200_000, 1_500_000, 7_200_000, 30_000)
	if *c.In != 14 {
		t.Fatalf("ceil %d", *c.In)
	}
	// 峰时倍率 < 1 按 1；开销为负按 0
	a := Cost(basis(1_000_000, 1_000_000), Unit, 500_000, Unit, -5)
	if *a.In != 1_000_000 {
		t.Fatalf("peak floor %d", *a.In)
	}
	// 倍率、汇率 ≤ 0 全部未知
	if c := Cost(basis(1, 1, 1, 1), 0, Unit, Unit, 0); c.In != nil || c.CacheRead != nil {
		t.Fatal("mult 0")
	}
	if c := Cost(basis(1, 1), Unit, Unit, 0, 0); c.Known() {
		t.Fatal("fx 0")
	}
	if EffectiveMultPPM(1_200_000, 1_500_000) != 1_800_000 || EffectiveMultPPM(1_200_000, 0) != 1_200_000 || EffectiveMultPPM(3, 1_000_001) != 4 {
		t.Fatal("effective mult")
	}
}

// 超过 int64 的中间乘积：基准 1e9、倍率 1e8、汇率 1e8、开销 1e6（100%）。
func TestBigProducts(t *testing.T) {
	c := Cost(basis(1_000_000_000, 1_000_000_000), 100_000_000, Unit, 100_000_000, 1_000_000)
	// 1e9 × 100 × 100 × 2 = 2e13 微元
	if !c.Known() || *c.In != 20_000_000_000_000 {
		t.Fatalf("big cost %v", c.In)
	}
	// 目标价超过单价上限 → 不可用
	if _, ok := TargetPrice(*c.In, 100_000, 6_000); ok {
		t.Fatal("target over max must fail")
	}
	if _, ok := Targets(c, 0, 0, 0, 0); ok {
		t.Fatal("targets over max must fail")
	}
	// 结果本身越界的项为 nil
	huge := Cost(basis(9_000_000_000_000_000_000, 1), 100_000_000, 100_000_000, 100_000_000, 0)
	if huge.In != nil || huge.Out == nil {
		t.Fatal("overflow item must be nil")
	}
	// NetIncome / MarginPPM 大数不溢出
	if NetIncome(1_000_000_000_000, 6_000) != 994_000_000_000 {
		t.Fatal("net big")
	}
	if MarginPPM(9_000_000_000_000_000_000, 1, 0) != 9_223_372_036_854_775_807 {
		t.Fatal("margin big")
	}
}

func TestTargetPriceEdges(t *testing.T) {
	if v, ok := TargetPrice(0, 100_000, 6_000); !ok || v != 0 {
		t.Fatal("zero cost")
	}
	if v, ok := TargetPrice(1, 0, 0); !ok || v != 100 {
		t.Fatalf("round up to step %d", v)
	}
	if v, ok := TargetPrice(100, 0, 0); !ok || v != 100 {
		t.Fatal("exact step")
	}
	for _, c := range [][3]int64{{-1, 0, 0}, {1, -1, 0}, {1, 0, Unit}, {1, 0, -1}} {
		if _, ok := TargetPrice(c[0], c[1], c[2]); ok {
			t.Fatalf("must reject %v", c)
		}
	}
}

func TestTargetsCapAndCache(t *testing.T) {
	const markup, fee = 100_000, 6_000
	c := Cost(basis(15_000_000, 75_000_000, 1_500_000, 18_750_000), 1_300_000, Unit, Unit, 0)
	tg, ok := Targets(c, markup, fee, 0, 0)
	if !ok || !tg.CacheKnown || tg.Prices.CacheRead != 2_158_000 || tg.Prices.CacheWrite != 26_974_400 {
		t.Fatalf("cache targets %+v", tg)
	}
	// 限价截断：上限 20.00005 元 → 对齐到 20.0000；输出不截断
	tg, ok = Targets(c, markup, fee, 20_000_050, 200_000_000)
	if !ok || tg.Prices.In != 20_000_000 || tg.Prices.Out != 107_897_400 || !reflect.DeepEqual(tg.Capped, []string{"in"}) {
		t.Fatalf("cap %+v", tg)
	}
	tg, _ = Targets(c, markup, fee, 1_000_000, 1_000_000)
	if !reflect.DeepEqual(tg.Capped, []string{"in", "out"}) || tg.Prices.Out != 1_000_000 {
		t.Fatalf("cap both %+v", tg)
	}
	// 缓存未知：CacheKnown=false，缓存两项为 0
	half := c
	half.CacheWrite = nil
	tg, ok = Targets(half, markup, fee, 0, 0)
	if !ok || tg.CacheKnown || tg.Prices.CacheRead != 0 || tg.Prices.CacheWrite != 0 {
		t.Fatalf("cache unknown %+v", tg)
	}
	// 输入或输出未知：不可用
	if _, ok := Targets(Cost4{In: p64(1)}, markup, fee, 0, 0); ok {
		t.Fatal("unknown out")
	}
}

func TestNetAndMargin(t *testing.T) {
	if NetIncome(21_579_500, 6_000) != 21_450_023 {
		t.Fatalf("net %d", NetIncome(21_579_500, 6_000))
	}
	// (21_450_023 − 19_500_000) / 19_500_000 = 0.100001… → 100001
	if m := MarginPPM(21_579_500, 19_500_000, 6_000); m != 100_001 {
		t.Fatalf("margin %d", m)
	}
	if MarginPPM(1, 0, 0) != 0 {
		t.Fatal("zero cost")
	}
	// 亏损时向下取整（负数）：净 99 成本 100 → −10000
	if m := MarginPPM(99, 100, 0); m != -10_000 {
		t.Fatalf("negative %d", m)
	}
	if m := MarginPPM(1, 3, 0); m != -666_667 {
		t.Fatalf("floor negative %d", m)
	}
}

func TestCheckLossBoundaries(t *testing.T) {
	cost := Cost4{In: p64(1_000_000), Out: p64(1_000_000), CacheRead: p64(1_000_000), CacheWrite: p64(1_000_000)}
	const alert, pause, resume = 20_000, 950_000, 1_020_000
	at := func(price int64) Loss {
		return CheckLoss(Price4{price, price, price, price}, cost, 0, Mix{}, 3, 1, true, alert, pause, resume)
	}
	// 恰好 95%：不暂停；再低 1 微元暂停
	if l := at(950_000); !l.Known || l.Pause || !l.Alert || !l.InLoss || l.MarginPPM != -50_000 {
		t.Fatalf("95%% %+v", l)
	}
	if l := at(949_999); !l.Pause {
		t.Fatalf("below 95%% %+v", l)
	}
	// 恰好 102%：可以恢复；低 1 微元不行
	if l := at(1_020_000); !l.ResumeOK || l.Pause || l.Alert || l.MarginPPM != 20_000 {
		t.Fatalf("102%% %+v", l)
	}
	if l := at(1_019_999); l.ResumeOK || !l.Alert {
		t.Fatalf("below 102%% %+v", l)
	}
	// 费率参与：价格 1.0 元、费率 0.6%、成本 0.994 元 → 净收入正好等于成本
	l := CheckLoss(Price4{1_000_000, 1_000_000, 0, 0}, Cost4{In: p64(994_000), Out: p64(994_000)}, 6_000, Mix{}, 3, 1, false, alert, pause, resume)
	if !l.Known || l.MarginPPM != 0 || l.InLoss || l.Pause || l.ResumeOK || !l.Alert {
		t.Fatalf("fee %+v", l)
	}
}

func TestCheckLossMixAndCache(t *testing.T) {
	// 输入按价 2 卖、成本 1；输出按价 1 卖、成本 2。按 token 结构加权。
	p := Price4{In: 2_000_000, Out: 1_000_000, CacheRead: 100, CacheWrite: 100}
	c := Cost4{In: p64(1_000_000), Out: p64(2_000_000)}
	// 不支持缓存：缓存成本未知也能判断；缓存 token 按输入价与输入成本计
	l := CheckLoss(p, c, 0, Mix{In: 1, Out: 1, CacheRead: 2}, 3, 1, false, 0, 950_000, 1_020_000)
	// 收入 2 + 1 + 2×2 = 7；成本 1 + 2 + 2×1 = 5 → 40%
	if !l.Known || l.MarginPPM != 400_000 || l.InLoss || !l.OutLoss || !l.Alert {
		t.Fatalf("mix %+v", l)
	}
	// 支持缓存而缓存成本未知 → Known=false
	if l := CheckLoss(p, c, 0, Mix{}, 3, 1, true, 0, 0, 0); l.Known {
		t.Fatal("cache unknown must not judge")
	}
	// mix 全 0 用权重 3:1：收入 3×2+1 = 7；成本 3+2 = 5
	if l := CheckLoss(p, c, 0, Mix{}, 3, 1, false, 0, 0, 0); l.MarginPPM != 400_000 {
		t.Fatalf("weights %+v", l)
	}
	if l := CheckLoss(p, Cost4{In: p64(1)}, 0, Mix{}, 3, 1, false, 0, 0, 0); l.Known {
		t.Fatal("out unknown")
	}
}

func TestChangedAnomalousConsistent(t *testing.T) {
	// 0.5% 边界：1.0 → 1.005 算变化，1.004999 不算
	if !Changed(1_000_000, 1_005_000) || !Changed(1_000_000, 995_000) || Changed(1_000_000, 1_004_999) || Changed(1_000_000, 995_001) {
		t.Fatal("0.5% boundary")
	}
	if !Changed(0, 1) || !Changed(-1, 1) {
		t.Fatal("old <= 0")
	}
	if !Anomalous(1_300_000, 649_999) || Anomalous(1_300_000, 650_000) || Anomalous(1_300_000, 2_000_000) {
		t.Fatal("anomalous")
	}
	// 1.2 × 1.5 = 1.8；容差 effective ÷ 1000（向下取整）：1801801 的容差 1801，偏差 1801 仍一致
	if !Consistent(1_200_000, 1_500_000, 1_800_000) || !Consistent(1_200_000, 1_500_000, 1_801_800) || !Consistent(1_200_000, 1_500_000, 1_801_801) || Consistent(1_200_000, 1_500_000, 1_802_000) {
		t.Fatal("consistent tol")
	}
	// effective 很小时容差至少 1 ppm
	if !Consistent(1, Unit, 2) || Consistent(1, Unit, 3) {
		t.Fatal("consistent min tol")
	}
	if !ValidMult(1) || !ValidMult(100*Unit) || ValidMult(0) || ValidMult(100*Unit+1) {
		t.Fatal("valid mult")
	}
}

func TestClampCacheOnDecrease(t *testing.T) {
	cur := Price4{In: 10, Out: 20, CacheRead: 1, CacheWrite: 12}
	got := ClampCacheOnDecrease(Price4{In: 9, Out: 20, CacheRead: 2, CacheWrite: 11}, cur)
	if got != (Price4{In: 9, Out: 20, CacheRead: 1, CacheWrite: 11}) {
		t.Fatalf("decrease %+v", got)
	}
	// 有一项上涨：不动
	next := Price4{In: 11, Out: 19, CacheRead: 2, CacheWrite: 13}
	if ClampCacheOnDecrease(next, cur) != next {
		t.Fatal("increase untouched")
	}
}

func TestDecidePending(t *testing.T) {
	cur := Price4{100, 200, 10, 120}
	pending := &Price4{150, 300, 15, 180}
	down := Price4{90, 200, 10, 120}
	upLow := Price4{120, 250, 12, 150}  // 高于当前、低于待生效
	upHigh := Price4{120, 310, 12, 150} // 有一项高于待生效
	cases := []struct {
		target Price4
		pend   *Price4
		auto   bool
		want   PendingAction
	}{
		{upHigh, nil, false, PendingSubmit}, {upHigh, nil, true, PendingSubmit}, // 无待生效版本
		{down, pending, false, PendingSubmit}, {down, pending, true, PendingSubmit}, // 全部不高于当前价：降价提交
		{upLow, pending, false, PendingKeep}, {upLow, pending, true, PendingKeep}, // 涨价但不高于待生效
		{upHigh, pending, false, PendingKeep}, {upHigh, pending, true, PendingReplace}, // 高于待生效：自动重提，卖家默认保留
	}
	for i, c := range cases {
		if got := DecidePending(c.target, cur, c.pend, c.auto); got != c.want {
			t.Fatalf("case %d: got %d want %d", i, got, c.want)
		}
	}
}

func TestParseDecimal(t *testing.T) {
	ok := map[string]int64{"1.25": 1_250_000, "0": 0, "100": 100_000_000, "0.000001": 1, " 7.2 ": 7_200_000, "1.230000": 1_230_000}
	for s, want := range ok {
		if v, err := ParseDecimal(s, Unit); err != nil || v != want {
			t.Fatalf("%q → %d %v", s, v, err)
		}
	}
	for _, s := range []string{"", "-1", "1e3", "1.0000001", "abc", "1.", ".5", "+1", "1,5", "NaN", "Inf", "0x10", "99999999999999999999"} {
		if _, err := ParseDecimal(s, Unit); err == nil {
			t.Fatalf("%q must fail", s)
		}
	}
	if v, err := ParseDecimal("10.5", 10_000); err != nil || v != 105_000 {
		t.Fatal("percent scale")
	}
	if _, err := ParseDecimal("1", 0); err == nil {
		t.Fatal("scale 0")
	}
}

func TestParseUpstreamNumber(t *testing.T) {
	ok := map[string]int64{"1.3": 1_300_000, "0.15": 150_000, "-1": -1_000_000, "1.2e1": 12_000_000, "1.0000009": 1_000_000, "-0.0000019": -1, "0": 0}
	for s, want := range ok {
		if v, err := ParseUpstreamNumber(s, Unit); err != nil || v != want {
			t.Fatalf("%q → %d %v", s, v, err)
		}
	}
	if v, err := ParseUpstreamNumber("12.5", 1_000_000_000); err != nil || v != 12_500_000_000 {
		t.Fatal("nano usd")
	}
	for _, s := range []string{"", "01", "1e100", "1e999", "\"1\"", "1.", "abc", "1e30"} {
		if _, err := ParseUpstreamNumber(s, Unit); err == nil {
			t.Fatalf("%q must fail", s)
		}
	}
}

func TestFormatDecimal(t *testing.T) {
	cases := map[int64]string{1_200_000: "1.2", 150_000: "0.15", 1_000_000: "1", 0: "0", 1: "0.000001", -500_000: "-0.5", 12_345_678: "12.345678"}
	for v, want := range cases {
		if got := FormatDecimal(v, Unit); got != want {
			t.Fatalf("%d → %q want %q", v, got, want)
		}
	}
	if FormatDecimal(105_000, 10_000) != "10.5" || FormatDecimal(7, 1) != "7" {
		t.Fatal("other scales")
	}
}
