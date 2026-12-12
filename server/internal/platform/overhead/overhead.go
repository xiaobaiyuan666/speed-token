// Package overhead 是附加提示词计费的纯函数。
//
// 附加量：卖家上游（中转）每次请求固定注入的输入 token（防降智提示词等），= 上游输入总量 − 平台对同一请求体的计数。
// 挂牌选择由谁承担：seller（纯净计费，计费时扣除）或 buyer（照常计入，挂牌公示）。两种方式下计量核对都先扣除附加量再判偏差。
//
// 本包只做整数运算，不读库、不依赖业务包：billing（入账）、asset（24 小时汇总核对）、verification（V4/V5/V7 与探针预算）、
// pricing / market（每次固定成本折算）共用这一份口径。
package overhead

import (
	"math/big"
	"slices"
)

// Adj 是一次请求的扣减量：adj = min(快照附加量, max(0, 上游输入总量 − 平台计数))。
//
//   - snapshot ≤ 0（未实测、旧行 NULL 按 0）时为 0，结果与没有本功能时完全一致；
//   - 上游低于平台计数时为 0（不会扣成负数）；
//   - 上游某次没有注入、或注入部分被缓存吃掉时只扣实际多出的部分（买家不会被少收，卖家不会多扣）。
//
// 平台计数不完整（count_skipped：工具无系数、图片、文件等）时 meterIn 传已计入的部分计数（下限，F1）；
// 完全没有计数（回调 / SpendLogs 补录）时传 0，即 adj = min(快照, 上游输入总量)。
func Adj(snapshot, upInTotal, meterIn int64) int64 {
	if snapshot <= 0 {
		return 0
	}
	return min(snapshot, max(0, upInTotal-meterIn))
}

// ClampUncal 是输入侧平台计数没校准时 seller 方式的扣减量：把按公式算出的 adj 夹到 [min(lo, upInTotal), hi]。
//   - 下限 lo = 生效分布的 min（验真每次都见过的附加量）：平台计数偏多（DeepSeek 中文约 +37%）时公式会把 adj 压到 0，买家替卖家付附加量；
//   - 上限 hi = max：计数偏少时 adj 可能吃到 max，多扣的是卖家，买家不吃亏——没有无偏的信息能把这部分分清，风险留给控制附加量的一方。
//
// hi ≤ 0 时为 0；lo ≤ 0 时不设下限（旧行没有 min 快照）。
func ClampUncal(adj, lo, hi, upInTotal int64) int64 {
	if hi <= 0 {
		return 0
	}
	floor := min(max(lo, 0), hi, max(upInTotal, 0))
	return min(max(adj, floor), hi)
}

// Buckets 是输入侧的三个计费桶（Input 不含缓存）。
type Buckets struct {
	Input, CacheRead, CacheWrite int64
}

// Total 是输入总量。
func (b Buckets) Total() int64 { return b.Input + b.CacheRead + b.CacheWrite }

// Prices 是三个输入桶的单价（微元 / 百万 token），只用来决定扣减顺序。
type Prices struct {
	Input, CacheRead, CacheWrite int64
}

// 桶的下标；相同单价时按这个次序（缓存写 → 非缓存输入 → 缓存读，F3）。
const (
	bucketCacheWrite = iota
	bucketInput
	bucketCacheRead
)

// Order 返回扣减顺序（桶下标）：按单价从贵到便宜，相同单价时缓存写 → 输入 → 缓存读（F3）。
// 不依赖「注入内容在请求最前面、先命中缓存」的假设：附加量由卖家控制，风险由卖家承担，先扣最贵的桶对买家最有利。
func Order(p Prices) [3]int {
	price := [3]int64{bucketCacheWrite: p.CacheWrite, bucketInput: p.Input, bucketCacheRead: p.CacheRead}
	o := [3]int{bucketCacheWrite, bucketInput, bucketCacheRead}
	slices.SortStableFunc(o[:], func(a, b int) int {
		switch {
		case price[a] > price[b]:
			return -1
		case price[a] < price[b]:
			return 1
		}
		return 0
	})
	return o
}

// Deduct 从输入桶里扣掉 adj 个 token（seller 方式的计费口径，F3）：按 Order 依次扣，每桶最多扣到 0。
// adj ≤ 0 时原样返回；adj 超过输入总量时全部扣到 0（Adj 保证不会出现，强制扣减量也在调用方截断）。
func Deduct(b Buckets, adj int64, p Prices) Buckets {
	if adj <= 0 {
		return b
	}
	v := [3]*int64{bucketCacheWrite: &b.CacheWrite, bucketInput: &b.Input, bucketCacheRead: &b.CacheRead}
	for _, i := range Order(p) {
		if adj == 0 {
			break
		}
		d := min(adj, max(0, *v[i]))
		*v[i] -= d
		adj -= d
	}
	return b
}

// PerRequestMicros 是每次固定成本的展示折算：ceil(tokens × priceIn ÷ 1,000,000) 微元。
// priceIn 用非缓存输入单价，作为保守上限（「每次约 ¥x，上游命中缓存时更低」）；只用于展示与比价，不是按次计价。
// tokens 或 priceIn ≤ 0 时为 0。
func PerRequestMicros(tokens, priceIn int64) int64 {
	if tokens <= 0 || priceIn <= 0 {
		return 0
	}
	n := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(priceIn))
	n.Add(n, big.NewInt(999_999))
	n.Quo(n, big.NewInt(1_000_000))
	if !n.IsInt64() {
		return 1<<63 - 1
	}
	return n.Int64()
}

// EffectiveComposite 是 buyer 挂牌比价用的有效综合单价（只在 pricing 权重里用）：
// Composite + tokens × priceIn ÷ ref（每次固定成本按参考请求规模 ref 摊进单价）。Composite 是 float64（pricing 口径），不取整。
// 调用方传 tokens = 附加量中位数、priceIn = BlendedInPrice（按缓存命中比例折算后的输入单价），即按期望成本比价。
// tokens ≤ 0 或 ref ≤ 0 时原样返回。
func EffectiveComposite(composite float64, tokens, priceIn, ref int64) float64 {
	if tokens <= 0 || ref <= 0 || priceIn <= 0 {
		return composite
	}
	return composite + float64(tokens)*float64(priceIn)/float64(ref)
}

// Median 是中位数（V17 实测取全部样本的中位数）：偶数个样本取中间两个的平均（向下取整）；空切片为 0。不修改入参。
func Median(xs []int64) int64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	a, b := s[n/2-1], s[n/2]
	return a + (b-a)/2
}

// ---- 附加量分布与缓存折算 ----

// Dist 是附加量分布：Max 是上限（计费扣减上限、交叉校验、余额预检、可用上下文、「明显变大」都用它），
// Median 用于比价与「每次约 ¥x」，Min 与 Max 一起组成展示区间。
type Dist struct {
	Min, Median, Max int64
}

// Summarize 由 V17 按提示词分组的样本（每组是同一条提示词各次的 上游输入总量 − 平台计数）算分布：
//   - Min / Max 取全部样本（负数按 0）：上限必须是真实见过的最大值，不能被同一提示词的多次样本平均掉；
//   - Median 先取每条提示词自己的中位数，再在提示词之间取中位数：最短请求（V1/V2/V3 复用）样本多，不能压过其他内容；
//   - Max 低于 minTokens 时整组按 0（纯净）；Min / Median 低于 minTokens 的按 0（噪声）。
//
// perPrompt 是每条提示词的中位数（与入参同序，跳过空组），探活汇总时合并用。全部为空时 ok = false。
func Summarize(groups [][]int64, minTokens int64) (d Dist, perPrompt []int64, ok bool) {
	first := true
	for _, g := range groups {
		if len(g) == 0 {
			continue
		}
		for _, v := range g {
			v = max(v, 0)
			if first {
				d.Min, d.Max, first = v, v, false
			}
			d.Min, d.Max = min(d.Min, v), max(d.Max, v)
		}
		perPrompt = append(perPrompt, max(Median(g), 0))
	}
	if first {
		return Dist{}, nil, false
	}
	d.Median = Median(perPrompt)
	return d.normalize(minTokens), perPrompt, true
}

// normalize：Max < minTokens 时整组为 0；Min / Median 低于 minTokens 按 0；保证 Min ≤ Median ≤ Max。
func (d Dist) normalize(minTokens int64) Dist {
	if d.Max < minTokens || d.Max <= 0 {
		return Dist{}
	}
	if d.Min < minTokens {
		d.Min = 0
	}
	if d.Median < minTokens {
		d.Median = 0
	}
	d.Median = min(max(d.Median, d.Min), d.Max)
	return d
}

// Unstable 判「附加量不固定」：max − min ≥ max(abs, ppm × max ÷ 1,000,000)。纯净（max = 0）为假。
// 不固定不算验真失败：挂牌照常上架，买家侧展示区间，审核抽屉灰色提示，报价表标「附加量不固定」。
func Unstable(d Dist, abs, ppm int64) bool {
	if d.Max <= 0 {
		return false
	}
	return d.Max-d.Min >= max(abs, d.Max*ppm/1_000_000)
}

// LiveMinRepeat 是探活观测下调 min 需要的次数：窗口内至少这么多次观测不高于某个值，min 才降到它。
// 一次偏低（中转某次没注入、用量上报异常）不改展示区间、也不把挂牌标成「附加量不固定」。
const LiveMinRepeat = 2

// MergeLive 把探活观测合进验真分布（「持续更新分布」）：
//   - base 是生效实测报告的分布（不是已合并过的生效值）：每轮从报告值与窗口内观测重新算，旧观测出了窗口 min 就回去；
//   - Max 不动：上限只由验真（含抽检）按「明显变大」规则更新，单次探活不改计费上限、也不触发暂停；
//   - Min = min(报告 Min, 探活第 LiveMinRepeat 小的值)；Median = 验真每条提示词的中位数 ∪ 探活观测 的中位数，夹在 [Min, Max]；
//   - base.Max = 0（纯净）时原样返回：不因探活噪声凭空产生附加量。
func MergeLive(base Dist, perPrompt, live []int64, minTokens int64) Dist {
	eff := base
	if eff.Max <= 0 || len(live) == 0 {
		return eff
	}
	pool := append(slices.Clone(perPrompt), live...)
	for i := range pool {
		pool[i] = max(pool[i], 0)
	}
	lo := eff.Min
	if len(live) >= LiveMinRepeat {
		s := slices.Clone(live)
		slices.Sort(s)
		lo = min(lo, max(s[LiveMinRepeat-1], 0))
	}
	out := Dist{Min: lo, Median: Median(pool), Max: eff.Max}
	if out.Min < minTokens {
		out.Min = 0
	}
	if out.Median < minTokens {
		out.Median = 0
	}
	out.Median = min(max(out.Median, out.Min), out.Max)
	return out
}

// CachePPM 是一次请求里附加部分被上游缓存命中的比例（ppm）：min(上游缓存读, 附加量) ÷ 附加量。
// 假设附加提示词在请求最前面、先被缓存（中转注入的固定前缀，实测 luna 约 96%）；附加量 ≤ 0 时没有意义，返回 -1。
func CachePPM(cacheRead, overheadTokens int64) int64 {
	if overheadTokens <= 0 {
		return -1
	}
	return min(max(cacheRead, 0), overheadTokens) * 1_000_000 / overheadTokens
}

// BlendedInPrice 是附加部分按缓存命中比例折算的输入单价（微元 / 百万 token，四舍五入）：
// h × 缓存读价 + (1 − h) × 输入价。cachePPM < 0（未知）按 0（全按输入价，偏保守）；挂牌不支持缓存计价时调用方传 cacheRead = priceIn。
func BlendedInPrice(cachePPM, priceIn, cacheRead int64) int64 {
	h := min(max(cachePPM, 0), 1_000_000)
	n := new(big.Int).Mul(big.NewInt(h), big.NewInt(cacheRead))
	n.Add(n, new(big.Int).Mul(big.NewInt(1_000_000-h), big.NewInt(priceIn)))
	n.Add(n, big.NewInt(500_000))
	n.Quo(n, big.NewInt(1_000_000))
	if !n.IsInt64() {
		return 1<<63 - 1
	}
	return n.Int64()
}

// ExpectedMicros 是「每次约 ¥x」的期望值：附加量中位数 × 折算单价，向上取整到微元。只用于展示与比价，不是按次计价。
// 全价上限是 PerRequestMicros(max, priceIn)（余额预检用它）。
func ExpectedMicros(median, cachePPM, priceIn, cacheRead int64) int64 {
	return PerRequestMicros(median, BlendedInPrice(cachePPM, priceIn, cacheRead))
}
