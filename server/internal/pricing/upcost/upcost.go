// Package upcost 计算上游平台分组的成本与目标售价。
//
// 单位：倍率、汇率、加价、费率都是 ppm（1.2 → 1_200_000）；基准价是微美元 / 百万 token；成本、价格是微元 / 百万 token；余额是纳美元。
// 全部整数运算，乘积可能超过 int64 的一律用 math/big；不出现浮点。只依赖标准库。
package upcost

import (
	"errors"
	"math"
	"math/big"
	"regexp"
	"strings"
)

// Unit 是 ppm 的 1。
const Unit = 1_000_000

// PriceStep 是挂牌价步长（微元 / 百万 token，= money.MinPriceStep：0.0001 元）。
const PriceStep = 100

// maxPrice 与 pricing.Validate 的单价上限一致（1e12 微元 / 百万 token）；算出的目标价超过它按不可用处理。
const maxPrice = 1_000_000_000_000

// Basis 是模型目录的美元基准价（微美元 / 百万 token）；nil = 目录未填。
type Basis struct{ In, Out, CacheRead, CacheWrite *int64 }

// Price4 是四项单价（微元 / 百万 token）。
type Price4 struct{ In, Out, CacheRead, CacheWrite int64 }

// Cost4 是四项成本（微元 / 百万 token）；nil = 未知。
type Cost4 struct{ In, Out, CacheRead, CacheWrite *int64 }

// Known 报告输入、输出成本都已知。
func (c Cost4) Known() bool { return c.In != nil && c.Out != nil }

// CacheKnown 报告缓存读、写成本都已知。
func (c Cost4) CacheKnown() bool { return c.CacheRead != nil && c.CacheWrite != nil }

var (
	bUnit = big.NewInt(Unit)
	bZero = big.NewInt(0)
)

func bi(v int64) *big.Int { return big.NewInt(v) }

// ceilDiv 返回 ⌈num ÷ den⌉（den > 0）。
func ceilDiv(num, den *big.Int) *big.Int {
	q, m := new(big.Int).QuoRem(num, den, new(big.Int))
	if m.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q
}

// floorDiv 返回 ⌊num ÷ den⌋（den > 0；num 可为负）。
func floorDiv(num, den *big.Int) *big.Int {
	q, m := new(big.Int).QuoRem(num, den, new(big.Int))
	if m.Sign() < 0 {
		q.Sub(q, big.NewInt(1))
	}
	return q
}

// clampInt64 把结果收进 int64；越界返回 false。
func clampInt64(v *big.Int) (int64, bool) {
	if !v.IsInt64() {
		return 0, false
	}
	return v.Int64(), true
}

// saturate 把结果收进 int64，越界时取最近的端点（只用于利润率这类比值）。
func saturate(v *big.Int) int64 {
	if v.IsInt64() {
		return v.Int64()
	}
	if v.Sign() > 0 {
		return math.MaxInt64
	}
	return math.MinInt64
}

// EffectiveMultPPM = mult × max(1, peak)，向上取整。peak < Unit 按 Unit。
func EffectiveMultPPM(multPPM, peakPPM int64) int64 {
	if peakPPM < Unit {
		peakPPM = Unit
	}
	v, ok := clampInt64(ceilDiv(new(big.Int).Mul(bi(multPPM), bi(peakPPM)), bUnit))
	if !ok {
		return 0
	}
	return v
}

// Cost 计算四项成本：Cost_i = basis_i × 倍率 × max(1, 峰时倍率) × fx × (1 + overhead)，全精度相乘后一次向上取整到 1 微元。
// basis_i 为 nil 时该项为 nil；mult/fx ≤ 0 时全部 nil；overhead < 0 按 0；结果超过 int64 的项为 nil。
func Cost(b Basis, multPPM, peakPPM, fxPPM, overheadPPM int64) Cost4 {
	var c Cost4
	if multPPM <= 0 || fxPPM <= 0 {
		return c
	}
	if peakPPM < Unit {
		peakPPM = Unit
	}
	if overheadPPM < 0 {
		overheadPPM = 0
	}
	factor := new(big.Int).Mul(bi(multPPM), bi(peakPPM))
	factor.Mul(factor, bi(fxPPM))
	factor.Mul(factor, bi(Unit+overheadPPM))
	den := new(big.Int).Exp(bUnit, big.NewInt(4), nil)
	one := func(p *int64) *int64 {
		if p == nil || *p < 0 {
			return nil
		}
		v, ok := clampInt64(ceilDiv(new(big.Int).Mul(bi(*p), factor), den))
		if !ok {
			return nil
		}
		return &v
	}
	c.In, c.Out, c.CacheRead, c.CacheWrite = one(b.In), one(b.Out), one(b.CacheRead), one(b.CacheWrite)
	return c
}

// TargetPrice = cost × (Unit + markup) ÷ (Unit − fee)，向上取整到 PriceStep。fee ≥ Unit、fee < 0、markup < 0、cost < 0 或结果越界返回 0, false。
func TargetPrice(cost, markupPPM, feePPM int64) (int64, bool) {
	if feePPM >= Unit || feePPM < 0 || markupPPM < 0 || cost < 0 {
		return 0, false
	}
	num := new(big.Int).Mul(bi(cost), bi(Unit+markupPPM))
	den := new(big.Int).Mul(bi(Unit-feePPM), bi(PriceStep))
	q := ceilDiv(num, den)
	q.Mul(q, bi(PriceStep))
	v, ok := clampInt64(q)
	if !ok || v > maxPrice {
		return 0, false
	}
	return v, true
}

// Target 是一组目标价。
type Target struct {
	Prices     Price4
	CacheKnown bool     // false 时 Prices.CacheRead/CacheWrite 为 0，调用方决定沿用当前值
	Capped     []string // 被限价截断的项："in" / "out"
}

// capStep 把限价上限向下对齐到 PriceStep（上限 = 参考价 × 比例，可能不是 100 微元的整数倍，挂牌价必须是）。
func capStep(c int64) int64 { return c - c%PriceStep }

// Targets 四项各自算（不用比例推缓存价）；In/Out 超过 capIn/capOut（> 0 时）按上限（向下对齐到 PriceStep）。c 不 Known 返回 ok=false。
func Targets(c Cost4, markupPPM, feePPM, capIn, capOut int64) (t Target, ok bool) {
	if !c.Known() {
		return t, false
	}
	in, ok1 := TargetPrice(*c.In, markupPPM, feePPM)
	out, ok2 := TargetPrice(*c.Out, markupPPM, feePPM)
	if !ok1 || !ok2 {
		return Target{}, false
	}
	t.Capped = []string{}
	if capIn > 0 && in > capStep(capIn) {
		in = capStep(capIn)
		t.Capped = append(t.Capped, "in")
	}
	if capOut > 0 && out > capStep(capOut) {
		out = capStep(capOut)
		t.Capped = append(t.Capped, "out")
	}
	t.Prices.In, t.Prices.Out = in, out
	if c.CacheKnown() {
		cr, ok3 := TargetPrice(*c.CacheRead, markupPPM, feePPM)
		cw, ok4 := TargetPrice(*c.CacheWrite, markupPPM, feePPM)
		if ok3 && ok4 {
			t.Prices.CacheRead, t.Prices.CacheWrite, t.CacheKnown = cr, cw, true
		}
	}
	return t, true
}

// NetIncome = ⌊price × (Unit − fee) ÷ Unit⌋（卖家每百万 token 的净收入）。
func NetIncome(price, feePPM int64) int64 {
	v, _ := clampInt64(floorDiv(new(big.Int).Mul(bi(price), bi(Unit-feePPM)), bUnit))
	return v
}

// MarginPPM = ⌊(NetIncome(price) − cost) × Unit ÷ cost⌋；cost ≤ 0 返回 0。
func MarginPPM(price, cost, feePPM int64) int64 {
	if cost <= 0 {
		return 0
	}
	n := new(big.Int).Sub(bi(NetIncome(price, feePPM)), bi(cost))
	return saturate(floorDiv(n.Mul(n, bUnit), bi(cost)))
}

// Mix 是近 24 小时我方 token 数。
type Mix struct{ In, Out, CacheRead, CacheWrite int64 }

// Loss 是一次亏损判断的结果。
type Loss struct {
	Known     bool  // 成本 In/Out 已知，且挂牌支持缓存计价时缓存成本也已知
	MarginPPM int64 // 加权净利润率
	InLoss    bool  // NetIncome(price.In) < cost.In
	OutLoss   bool
	Alert     bool // MarginPPM < alertPPM || InLoss || OutLoss
	Pause     bool // 加权净收入 × Unit < 加权成本 × pausePPM
	ResumeOK  bool // 加权净收入 × Unit ≥ 加权成本 × resumePPM
}

// CheckLoss 判断一个挂牌按当前价是否亏损。mix 全为 0 时用 wIn/wOut（pricing.CompositeWeights）当权重，缓存为 0；
// cacheSupported=false 时缓存 token 按输入价与输入成本计。加权净收入按精确值（不逐项取整）比较。
func CheckLoss(p Price4, c Cost4, feePPM int64, mix Mix, wIn, wOut int64, cacheSupported bool, alertPPM, pausePPM, resumePPM int64) Loss {
	var l Loss
	if !c.Known() || (cacheSupported && !c.CacheKnown()) || feePPM >= Unit {
		return l
	}
	l.Known = true
	if mix == (Mix{}) {
		mix = Mix{In: wIn, Out: wOut}
	}
	pr, pw := p.CacheRead, p.CacheWrite
	cr, cw := *c.In, *c.In
	if cacheSupported {
		cr, cw = *c.CacheRead, *c.CacheWrite
	} else {
		pr, pw = p.In, p.In
	}
	// 收入放大 Unit 倍：Σ t × price × (Unit − fee)；成本同样放大 Unit 倍：Σ t × cost × Unit
	rev, cost := new(big.Int), new(big.Int)
	add := func(t, price, cst int64) {
		if t <= 0 {
			return
		}
		x := new(big.Int).Mul(bi(t), bi(price))
		rev.Add(rev, x.Mul(x, bi(Unit-feePPM)))
		y := new(big.Int).Mul(bi(t), bi(cst))
		cost.Add(cost, y.Mul(y, bUnit))
	}
	add(mix.In, p.In, *c.In)
	add(mix.Out, p.Out, *c.Out)
	add(mix.CacheRead, pr, cr)
	add(mix.CacheWrite, pw, cw)
	l.InLoss = NetIncome(p.In, feePPM) < *c.In
	l.OutLoss = NetIncome(p.Out, feePPM) < *c.Out
	if cost.Sign() > 0 {
		d := new(big.Int).Sub(rev, cost)
		l.MarginPPM = saturate(floorDiv(d.Mul(d, bUnit), cost))
		ru := new(big.Int).Mul(rev, bUnit)
		l.Pause = ru.Cmp(new(big.Int).Mul(cost, bi(pausePPM))) < 0
		l.ResumeOK = ru.Cmp(new(big.Int).Mul(cost, bi(resumePPM))) >= 0
	} else {
		l.ResumeOK = true
	}
	l.Alert = l.MarginPPM < alertPPM || l.InLoss || l.OutLoss
	return l
}

// ValidMult 报告倍率合法：0 < ppm ≤ 100 × Unit。
func ValidMult(ppm int64) bool { return ppm > 0 && ppm <= 100*Unit }

// Changed 报告倍率变化达到 0.5%：|new − old| × Unit ≥ 5000 × old；old ≤ 0 时 true。
func Changed(oldPPM, newPPM int64) bool {
	if oldPPM <= 0 {
		return true
	}
	d := new(big.Int).Sub(bi(newPPM), bi(oldPPM))
	d.Abs(d).Mul(d, bUnit)
	return d.Cmp(new(big.Int).Mul(bi(5000), bi(oldPPM))) >= 0
}

// Anomalous 报告降幅超过 50%：new × 2 < confirmed。
func Anomalous(confirmedPPM, newPPM int64) bool {
	return new(big.Int).Mul(bi(newPPM), big.NewInt(2)).Cmp(bi(confirmedPPM)) < 0
}

// Consistent 报告 |resolved × applied ÷ Unit − effective| ≤ max(1, effective ÷ 1000)（精确比较，不先取整）。
func Consistent(resolvedPPM, appliedPeakPPM, effectivePPM int64) bool {
	tol := effectivePPM / 1000
	if tol < 1 {
		tol = 1
	}
	d := new(big.Int).Mul(bi(resolvedPPM), bi(appliedPeakPPM))
	d.Sub(d, new(big.Int).Mul(bi(effectivePPM), bUnit))
	d.Abs(d)
	return d.Cmp(new(big.Int).Mul(bi(tol), bUnit)) <= 0
}

// ClampCacheOnDecrease：next.In ≤ cur.In 且 next.Out ≤ cur.Out 时，缓存两项取 min(next, cur)（降价不让缓存价反而上涨）。
func ClampCacheOnDecrease(next, cur Price4) Price4 {
	if next.In <= cur.In && next.Out <= cur.Out {
		next.CacheRead = min(next.CacheRead, cur.CacheRead)
		next.CacheWrite = min(next.CacheWrite, cur.CacheWrite)
	}
	return next
}

// PendingAction 是有待生效涨价时的处理方式。
type PendingAction int8

const (
	PendingSubmit  PendingAction = 1 // 提交（无待生效版本，或目标四项都 ≤ 当前价：作为降价提交并撤销待生效涨价）
	PendingKeep    PendingAction = 2 // 保留原待生效涨价，不提交
	PendingReplace PendingAction = 3 // 撤销重提（重新公示）
)

func allLE(a, b Price4) bool {
	return a.In <= b.In && a.Out <= b.Out && a.CacheRead <= b.CacheRead && a.CacheWrite <= b.CacheWrite
}

func anyGT(a, b Price4) bool { return !allLE(a, b) }

// DecidePending：pending == nil → Submit；target 四项都 ≤ cur → Submit；
// 否则 auto=false → Keep（卖家可带 force 重提）；auto=true → target 任一项 > pending 对应项时 Replace，否则 Keep。
func DecidePending(target, cur Price4, pending *Price4, auto bool) PendingAction {
	if pending == nil || allLE(target, cur) {
		return PendingSubmit
	}
	if !auto {
		return PendingKeep
	}
	if anyGT(target, *pending) {
		return PendingReplace
	}
	return PendingKeep
}

// ---- 十进制 ----

var (
	reDecimal  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	reJSONNum  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]{1,2})?$`)
	errDecimal = errors.New("upcost: 不是合法的十进制数")
)

// ParseDecimal 把十进制字符串精确换成整数：ParseDecimal("1.25", Unit) = 1_250_000；
// 小数位超过 scale 能表示的、负数、空串、指数写法、结果越界都报错（big.Rat，不用浮点）。scale 须 > 0。
func ParseDecimal(s string, scale int64) (int64, error) {
	s = strings.TrimSpace(s)
	if scale <= 0 || len(s) > 40 || !reDecimal.MatchString(s) {
		return 0, errDecimal
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, errDecimal
	}
	r.Mul(r, new(big.Rat).SetInt64(scale))
	if !r.IsInt() {
		return 0, errDecimal
	}
	v, ok := clampInt64(r.Num())
	if !ok {
		return 0, errDecimal
	}
	return v, nil
}

// ParseUpstreamNumber 解析上游 JSON 数字（json.Number 原文），按 scale 换算后向零截断；用于余额、今日费用、倍率。
// 接受 JSON 数字语法（含负数、指数，指数最多两位），长度 ≤ 64；越界报错。
func ParseUpstreamNumber(n string, scale int64) (int64, error) {
	n = strings.TrimSpace(n)
	if scale <= 0 || len(n) > 64 || !reJSONNum.MatchString(n) {
		return 0, errDecimal
	}
	r, ok := new(big.Rat).SetString(n)
	if !ok {
		return 0, errDecimal
	}
	r.Mul(r, new(big.Rat).SetInt64(scale))
	q := new(big.Int).Quo(r.Num(), r.Denom()) // Quo 向零截断
	v, ok := clampInt64(q)
	if !ok {
		return 0, errDecimal
	}
	return v, nil
}

// FormatDecimal 把 v ÷ scale 写成十进制并去掉末尾 0："1.2"、"0.15"、"-0.5"。scale 须是 10 的幂。
func FormatDecimal(v, scale int64) string {
	if scale <= 1 {
		return big.NewInt(v).String()
	}
	neg := v < 0
	a := new(big.Int).Abs(big.NewInt(v))
	q, m := new(big.Int).QuoRem(a, big.NewInt(scale), new(big.Int))
	s := q.String()
	if m.Cmp(bZero) != 0 {
		digits := len(big.NewInt(scale).String()) - 1
		f := m.String()
		f = strings.Repeat("0", digits-len(f)) + f
		s += "." + strings.TrimRight(f, "0")
	}
	if neg {
		s = "-" + s
	}
	return s
}
