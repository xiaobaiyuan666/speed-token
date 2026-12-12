// Package money 实现金额规则。
//
//   - 金额一律 int64 微元（1 元 = 1,000,000 微元），类型 Micros；禁止 float64 参与记账。
//   - 单价是「微元 / 百万 token」，类型 UnitPrice；卖家输入「元 / 百万 token」最多 4 位小数。
//   - 每请求先求和、再 round_half_up 到 1 微元，只舍入一次（Cost）。
//   - 平台服务费 = round_half_up(buyer_cost × fee_rate_ppm ÷ 1,000,000)，卖家应结用减法得出（Split）。
//   - 充值、退款、对账单、结算申请到分（10,000 微元）；对账单应结金额向下取到分，尾差滚入下期（FloorToFen）。
//   - 引擎侧 1 个单位 = 1 元，单价写入引擎 = 微元/百万 token ÷ 10^12（EnginePerToken）；引擎数字只用于熔断和比对。
//
// round_half_up 的口径：正数「四舍五入」（.5 进位）；负数按绝对值四舍五入（-2.5 → -3），即远离零。
// 文档里的舍入对象都是非负数，负数口径只为冲正等场景保证对称。
package money

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// Micros 是金额，单位微元。
type Micros int64

// UnitPrice 是单价，单位「微元 / 百万 token」。
type UnitPrice int64

// PPM 是百万分比，5% = 50,000。
type PPM int64

const (
	MicrosPerYuan Micros = 1_000_000
	MicrosPerFen  Micros = 10_000
	PPMOne        PPM    = 1_000_000
	// MinPriceStep 是卖家可输入的最小单价步长：0.0001 元 / 百万 token = 100 微元 / 百万 token。
	MinPriceStep UnitPrice = 100
)

// ErrOverflow 表示运算超出 int64。
var ErrOverflow = errors.New("money: 溢出")

// Yuan 把整数元转成微元（常量和测试用）。
func Yuan(n int64) Micros { return Micros(n) * MicrosPerYuan }

// DivRoundHalfUp 计算 round_half_up(num ÷ den)，den 必须为正。
func DivRoundHalfUp(num, den int64) int64 {
	if den <= 0 {
		panic("money: den must be positive")
	}
	q, r := num/den, num%den
	if r < 0 {
		r = -r
	}
	// r*2 >= den 时进位；用 r >= den-r 避免溢出
	if r >= den-r {
		if num < 0 {
			q--
		} else {
			q++
		}
	}
	return q
}

// u128 是无符号 128 位整数，用于 token × 单价 的中间求和，避免溢出。
type u128 struct{ hi, lo uint64 }

func mul64(a, b uint64) u128 {
	hi, lo := bits.Mul64(a, b)
	return u128{hi, lo}
}

func (x u128) add(y u128) (u128, bool) {
	lo, c := bits.Add64(x.lo, y.lo, 0)
	hi, c2 := bits.Add64(x.hi, y.hi, c)
	return u128{hi, lo}, c2 != 0
}

// divRoundHalfUp128 返回 round_half_up(x ÷ d)，结果必须放得进 int64。
func divRoundHalfUp128(x u128, d uint64) (int64, error) {
	if x.hi >= d {
		return 0, ErrOverflow
	}
	q, r := bits.Div64(x.hi, x.lo, d)
	if r >= d-r {
		q++
	}
	if q > math.MaxInt64 {
		return 0, ErrOverflow
	}
	return int64(q), nil
}

// Tokens 是一次请求的计费 token 数。In 不含缓存部分。
type Tokens struct {
	In, Out, CacheRead, CacheWrite int64
}

// Prices 是一个价格版本的四项单价。
type Prices struct {
	In, Out, CacheRead, CacheWrite UnitPrice
}

// Cost 计算买家应付：
//
//	buyer_cost = round_half_up((in×price_in + cache_read×price_cache_read + cache_write×price_cache_write + out×price_out) ÷ 1,000,000)
//
// 先在 128 位里求和，再只舍入一次。token 数与单价都不能为负。
func Cost(t Tokens, p Prices) (Micros, error) {
	pairs := [4][2]int64{
		{t.In, int64(p.In)},
		{t.CacheRead, int64(p.CacheRead)},
		{t.CacheWrite, int64(p.CacheWrite)},
		{t.Out, int64(p.Out)},
	}
	var sum u128
	for _, pr := range pairs {
		if pr[0] < 0 || pr[1] < 0 {
			return 0, errors.New("money: token 数与单价不能为负")
		}
		var of bool
		sum, of = sum.add(mul64(uint64(pr[0]), uint64(pr[1])))
		if of {
			return 0, ErrOverflow
		}
	}
	v, err := divRoundHalfUp128(sum, 1_000_000)
	return Micros(v), err
}

// MulPPM 计算 round_half_up(x × ppm ÷ 1,000,000)，x、ppm 都不能为负。
func MulPPM(x Micros, ppm PPM) (Micros, error) {
	if x < 0 || ppm < 0 {
		return 0, errors.New("money: MulPPM 参数不能为负")
	}
	v, err := divRoundHalfUp128(mul64(uint64(x), uint64(ppm)), 1_000_000)
	return Micros(v), err
}

// MulPricePPM 计算单价按比例缩放（限价上下限 = ref_price × ratio_ppm ÷ 1,000,000），round_half_up。
func MulPricePPM(p UnitPrice, ppm PPM) (UnitPrice, error) {
	v, err := MulPPM(Micros(p), ppm)
	return UnitPrice(v), err
}

// Split 拆分一笔成交：
//
//	platform_fee  = round_half_up(buyer_cost × fee_rate_ppm ÷ 1,000,000)
//	seller_income = buyer_cost − platform_fee
func Split(buyerCost Micros, feeRate PPM) (platformFee, sellerIncome Micros, err error) {
	if feeRate > PPMOne {
		return 0, 0, errors.New("money: 费率超过 100%")
	}
	platformFee, err = MulPPM(buyerCost, feeRate)
	if err != nil {
		return 0, 0, err
	}
	return platformFee, buyerCost - platformFee, nil
}

// FloorToFen 把非负金额向下取到分，返回取整后的金额和不足一分的尾差（对账单 rounding_carry）。
func FloorToFen(m Micros) (rounded, carry Micros) {
	if m < 0 {
		panic("money: FloorToFen 只接受非负数；负的应结金额记 0 并转 debt")
	}
	carry = m % MicrosPerFen
	return m - carry, carry
}

// IsFenMultiple 判断金额是否为 1 分的整数倍（充值、退款、结算申请金额的业务校验）。
func IsFenMultiple(m Micros) bool { return m%MicrosPerFen == 0 }

// ParseYuan 解析「元」字符串为微元，最多 6 位小数，如 "12.34" → 12,340,000。允许负号。
func ParseYuan(s string) (Micros, error) {
	v, err := parseDecimal(s, 6)
	return Micros(v), err
}

// ParseFenYuan 解析到分的金额（充值、退款），最多 2 位小数。
func ParseFenYuan(s string) (Micros, error) {
	v, err := parseDecimal(s, 2)
	if err != nil {
		return 0, err
	}
	return Micros(v) * MicrosPerFen, nil
}

// ParseUnitPrice 解析卖家输入的「元 / 百万 token」单价，最多 4 位小数，不能为负。
// 例："2.5" → 2,500,000 微元 / 百万 token。
func ParseUnitPrice(s string) (UnitPrice, error) {
	v, err := parseDecimal(s, 4)
	if err != nil {
		return 0, err
	}
	if v < 0 {
		return 0, errors.New("money: 单价不能为负")
	}
	return UnitPrice(v) * MinPriceStep, nil
}

// parseDecimal 把十进制文本解析为 value × 10^scale 的整数；小数位多于 scale 报错（不悄悄舍入）。
func parseDecimal(s string, scale int) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("money: 空金额")
	}
	neg := false
	if s[0] == '-' || s[0] == '+' {
		neg = s[0] == '-'
		s = s[1:]
	}
	ip, fp, hasDot := strings.Cut(s, ".")
	if ip == "" || (hasDot && fp == "") {
		return 0, fmt.Errorf("money: 金额格式不对 %q", s)
	}
	if len(fp) > scale {
		return 0, fmt.Errorf("money: 最多 %d 位小数", scale)
	}
	for _, c := range ip + fp {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("money: 金额格式不对 %q", s)
		}
	}
	fp += strings.Repeat("0", scale-len(fp))
	n, err := strconv.ParseInt(ip+fp, 10, 64)
	if err != nil {
		return 0, ErrOverflow
	}
	if neg {
		n = -n
	}
	return n, nil
}

// FormatYuan 把微元格式化成元，decimals 取 0–6（逐笔展示 6 位，到分展示 2 位）。
// decimals < 6 时按 round_half_up 舍入，只用于展示，不能回写账本。
func FormatYuan(m Micros, decimals int) string {
	if decimals < 0 || decimals > 6 {
		panic("money: decimals 取 0–6")
	}
	div := int64(1)
	for i := 0; i < 6-decimals; i++ {
		div *= 10
	}
	v := DivRoundHalfUp(int64(m), div)
	neg := v < 0
	if neg {
		v = -v
	}
	s := strconv.FormatInt(v, 10)
	if decimals > 0 {
		if len(s) <= decimals {
			s = strings.Repeat("0", decimals-len(s)+1) + s
		}
		s = s[:len(s)-decimals] + "." + s[len(s)-decimals:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

// FormatUnitPrice 把单价格式化成「元 / 百万 token」，4 位小数。
func FormatUnitPrice(p UnitPrice) string { return FormatYuan(Micros(p), 4) }

// EnginePerToken 把单价换成写入引擎 litellm_params 的「元 / token」浮点数：p ÷ 10^12。
// p 与 10^12 都能被 float64 精确表示，IEEE 除法结果就是离真值最近的 float64。
func EnginePerToken(p UnitPrice) float64 { return float64(p) / 1e12 }

// EngineBudget 把微元换成引擎的 max_budget（元）。只用于熔断，不进账。
func EngineBudget(m Micros) float64 { return float64(m) / 1e6 }

// FromEngine 把引擎报的浮点元（response_cost、spend）换成微元，round_half_up。
// 先转成最短十进制文本再按十进制舍入，避免 float 乘法误差。
func FromEngine(yuan float64) (Micros, error) {
	if math.IsNaN(yuan) || math.IsInf(yuan, 0) {
		return 0, errors.New("money: 非法的引擎金额")
	}
	s := strconv.FormatFloat(yuan, 'f', -1, 64)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	ip, fp, _ := strings.Cut(s, ".")
	roundUp := false
	if len(fp) > 6 {
		roundUp = fp[6] >= '5'
		fp = fp[:6]
	}
	fp += strings.Repeat("0", 6-len(fp))
	n, err := strconv.ParseInt(ip+fp, 10, 64)
	if err != nil {
		return 0, ErrOverflow
	}
	if roundUp {
		n++
	}
	if neg {
		n = -n
	}
	return Micros(n), nil
}

// String 以 6 位小数的元表示，便于日志。
func (m Micros) String() string { return FormatYuan(m, 6) }
