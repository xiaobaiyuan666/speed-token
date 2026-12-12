package money

import (
	"math"
	"testing"
)

// 算例 1：deepseek-chat，输入 2.00、缓存读 0.50、输出 8.00 元/百万 token；
// 非缓存输入 12,345、缓存读 4,000、输出 678；费率 8%。
func TestWorkedExample1(t *testing.T) {
	p := Prices{In: 2_000_000, CacheRead: 500_000, CacheWrite: 2_000_000, Out: 8_000_000}
	cost, err := Cost(Tokens{In: 12345, CacheRead: 4000, Out: 678}, p)
	if err != nil || cost != 32114 {
		t.Fatalf("buyer_cost = %d, %v; want 32114", cost, err)
	}
	fee, income, err := Split(cost, 80_000)
	if err != nil || fee != 2569 || income != 29545 {
		t.Fatalf("fee=%d income=%d err=%v; want 2569 / 29545", fee, income, err)
	}
	if fee+income != cost {
		t.Fatal("buyer_cost = platform_fee + seller_income 不成立")
	}
}

// 算例 2：应结合计 81,234,567,891 + 上期尾差 4,200，向下取到分。
func TestWorkedExample2(t *testing.T) {
	r, c := FloorToFen(81_234_567_891 + 4_200)
	if r != 81_234_570_000 || c != 2_091 {
		t.Fatalf("got %d / %d", r, c)
	}
}

// 先求和再舍入，只舍入一次：两项各 0.4 微元，分别舍入为 0，求和后舍入为 1。
func TestSumThenRoundOnce(t *testing.T) {
	// 单价 400,000 微元/百万 token → 每 token 0.4 微元
	p := Prices{In: 400_000, Out: 400_000}
	got, _ := Cost(Tokens{In: 1, Out: 1}, p)
	if got != 1 {
		t.Fatalf("got %d want 1 (0.8 → 1)", got)
	}
	got, _ = Cost(Tokens{In: 1}, p)
	if got != 0 {
		t.Fatalf("got %d want 0 (0.4 → 0)", got)
	}
}

func TestRoundHalfUp(t *testing.T) {
	cases := []struct{ num, den, want int64 }{
		{5, 10, 1}, {4, 10, 0}, {15, 10, 2}, {25, 10, 3}, {-5, 10, -1}, {-4, 10, 0}, {-25, 10, -3},
		{0, 7, 0}, {7, 7, 1}, {math.MaxInt64, 2, math.MaxInt64/2 + 1},
	}
	for _, c := range cases {
		if got := DivRoundHalfUp(c.num, c.den); got != c.want {
			t.Errorf("DivRoundHalfUp(%d,%d)=%d want %d", c.num, c.den, got, c.want)
		}
	}
	// 0.5 微元进位
	got, _ := Cost(Tokens{In: 1}, Prices{In: 500_000})
	if got != 1 {
		t.Fatalf("0.5 should round up, got %d", got)
	}
	got, _ = Cost(Tokens{In: 1}, Prices{In: 499_999})
	if got != 0 {
		t.Fatalf("0.499999 should round down, got %d", got)
	}
}

func TestCostOverflowAndNegative(t *testing.T) {
	// 中间值超过 int64 但结果放得下：不溢出
	// 1e12 × 1e12 = 1e24 超过 uint64，÷1e6 = 1e18 放得进 int64
	got, err := Cost(Tokens{In: 1_000_000_000_000}, Prices{In: 1_000_000_000_000})
	if err != nil || got != 1_000_000_000_000_000_000 {
		t.Fatalf("got %d, %v", got, err)
	}
	if _, err := Cost(Tokens{In: math.MaxInt64}, Prices{In: math.MaxInt64}); err != ErrOverflow {
		t.Fatalf("want overflow, got %v", err)
	}
	if _, err := Cost(Tokens{In: -1}, Prices{In: 1}); err == nil {
		t.Fatal("negative tokens accepted")
	}
}

func TestSplit(t *testing.T) {
	fee, inc, _ := Split(0, 80_000)
	if fee != 0 || inc != 0 {
		t.Fatal("zero")
	}
	fee, inc, _ = Split(1_000_000, 0) // 自营、探针费率 0
	if fee != 0 || inc != 1_000_000 {
		t.Fatal("zero rate")
	}
	// 12.5 微元服务费 → 13
	fee, inc, _ = Split(125, 100_000)
	if fee != 13 || inc != 112 {
		t.Fatalf("fee=%d inc=%d", fee, inc)
	}
	if _, _, err := Split(1, 1_000_001); err == nil {
		t.Fatal("rate > 100% accepted")
	}
}

func TestParse(t *testing.T) {
	p, err := ParseUnitPrice("2.5")
	if err != nil || p != 2_500_000 {
		t.Fatalf("%d %v", p, err)
	}
	p, err = ParseUnitPrice("0.0001")
	if err != nil || p != MinPriceStep {
		t.Fatalf("%d %v", p, err)
	}
	if _, err := ParseUnitPrice("0.00001"); err == nil {
		t.Fatal("5 decimals accepted")
	}
	if _, err := ParseUnitPrice("-1"); err == nil {
		t.Fatal("negative price accepted")
	}
	m, err := ParseYuan("12.345678")
	if err != nil || m != 12_345_678 {
		t.Fatalf("%d %v", m, err)
	}
	m, err = ParseFenYuan("10.01")
	if err != nil || m != 10_010_000 || !IsFenMultiple(m) {
		t.Fatalf("%d %v", m, err)
	}
	for _, bad := range []string{"", "1.", ".5", "1e3", "1,000", "abc", "1.0000001"} {
		if _, err := ParseYuan(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if IsFenMultiple(10_001) {
		t.Fatal("10001 is not fen multiple")
	}
}

func TestFormat(t *testing.T) {
	cases := []struct {
		m    Micros
		d    int
		want string
	}{
		{32114, 6, "0.032114"}, {32114, 2, "0.03"}, {-1_500_000, 2, "-1.50"}, {5000, 2, "0.01"},
		{4999, 2, "0.00"}, {Yuan(81234), 0, "81234"}, {0, 6, "0.000000"},
	}
	for _, c := range cases {
		if got := FormatYuan(c.m, c.d); got != c.want {
			t.Errorf("FormatYuan(%d,%d)=%s want %s", c.m, c.d, got, c.want)
		}
	}
	if s := FormatUnitPrice(2_500_000); s != "2.5000" {
		t.Fatalf("got %s", s)
	}
}

func TestEngineConversion(t *testing.T) {
	// 2 元/百万 token → 0.000002
	if v := EnginePerToken(2_000_000); v != 0.000002 {
		t.Fatalf("got %v", v)
	}
	if v := EnginePerToken(2_500_000); v != 2.5e-6 {
		t.Fatalf("got %v", v)
	}
	cases := []struct {
		f    float64
		want Micros
	}{
		{0.00021, 210}, {0.0028112, 2811}, {0.0000005, 1}, {0.00000049, 0}, {1.0, 1_000_000}, {-0.0000015, -2},
	}
	for _, c := range cases {
		got, err := FromEngine(c.f)
		if err != nil || got != c.want {
			t.Errorf("FromEngine(%v)=%d,%v want %d", c.f, got, err, c.want)
		}
	}
	if _, err := FromEngine(math.NaN()); err == nil {
		t.Fatal("NaN accepted")
	}
	if EngineBudget(10_000) != 0.01 {
		t.Fatal("budget")
	}
}

func TestPriceCap(t *testing.T) {
	// 限价下限 = ref × 200,000 ÷ 1,000,000
	v, err := MulPricePPM(21_600_000, 200_000)
	if err != nil || v != 4_320_000 {
		t.Fatalf("%d %v", v, err)
	}
}
