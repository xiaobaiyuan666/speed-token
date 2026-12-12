package tokencount

import (
	"math"
	"sort"
	"time"
)

// 计数系数的自动拟合：用验真基线里的分词样本（题目原文 + 官方端点上报的输入 token 数），
// 拟合「平台计数 = 截距 + 每条消息开销 + Σ 分量系数 × 分量取值」。
//
// 做法：
//  1. 支撑度：某分量在一个样本里按旧口径折合的 token 占比 ≥ MinShare，算该分量的一个支撑样本；
//     支撑样本 ≥ MinSupport 的分量才参与拟合，其余分量固定为旧口径（记入 unfitted）。
//  2. 加权最小二乘（权重 1 / max(实际值, 20)，近似按相对误差），再做 Huber 迭代重加权，压住个别异常样本。
//  3. 系数越出合理范围（ranges）的分量改为不拟合后重算；截距越界则固定为旧口径。
//  4. 误差：留一法（每次去掉一个样本重新拟合，再预测它）的相对误差。只看「会被交叉校验采用」的样本：
//     实际值 ≥ MinTokens，且没拟合的分量折合占比 ≤ ShareLimitPPM（与网关逐请求降级的口径相同，见 Counter.Calibrated）。
//     这类样本少于 MinEval 个判 insufficient。
//  5. 判定：最大留一误差 ≤ 容差（与计量交叉校验输入侧容差相同）判 ok；超容差时逐个试着去掉一个分量（每次去掉让误差降得最多的），
//     直到合格或没有分量可去，去掉的记 dropped = high_error。仍不合格判 degraded。
//     这样做的理由：某一类内容（比如混在一起的多种文字）拟合不好时，只让这类内容的请求「只记录」，不拖累整个模型的核对。

// 拟合状态。
const (
	FitPending      = "pending"      // 已登记、等拟合任务
	FitOK           = "ok"           // 误差在容差内
	FitDegraded     = "degraded"     // 误差超容差：交叉校验对该模型只记录、不改判、不计入虚报样本
	FitInsufficient = "insufficient" // 样本不够：同 degraded 处理
	FitError        = "error"        // 拟合任务出错（题库解不开、样本格式坏等）：计数系数保持原样、按没有拟合信息处理，管理端显示「拟合出错」，修好后点重新拟合
)

// Fit 是拟合结果（存进 verification_baselines.meter_coef.fit，管理端基线页展示）。只有数字和题目 ref，不含题目原文。
type Fit struct {
	Status         string            `json:"status"`                    // 整体结论（判罚看它）：选中真实分词器时 ok；否则是字符估算的结论，ok 改记 degraded
	Counter        string            `json:"counter,omitempty"`         // 判罚用的计数：tokenizer:<名字> | estimate（字符估算）；空 = 升级前的拟合
	EstimateStatus string            `json:"estimate_status,omitempty"` // 字符估算拟合自己的结论（升级前就是 Status）
	Method         string            `json:"method,omitempty"`
	Samples        int               `json:"samples"`           // 参与拟合的样本数
	Evaluated      int               `json:"evaluated"`         // 参与误差判定的样本数
	Fitted         []string          `json:"fitted"`            // 拟合了的分量（含 base 表示截距也拟合了）
	Unfitted       []string          `json:"unfitted"`          // 没拟合的分量（沿用旧口径；网关按占比降级）
	Support        map[string]int    `json:"support"`           // 各分量的支撑样本数
	Dropped        map[string]string `json:"dropped,omitempty"` // 有支撑但被放弃的分量及原因（out_of_range / singular / too_few_samples / high_error）
	ErrPPM         int64             `json:"err_ppm"`           // 判定用误差：参与判定样本的最大留一相对误差（ppm）
	ErrMethod      string            `json:"err_method"`        // loo | loo_partial | in_sample
	InSampleMaxPPM int64             `json:"in_sample_max_ppm"` // 参与判定样本的最大样本内相对误差
	MeanErrPPM     int64             `json:"mean_err_ppm"`      // 参与判定样本的平均样本内相对误差
	TolerancePPM   int64             `json:"tolerance_ppm"`
	ShareLimitPPM  int64             `json:"share_limit_ppm"`   // 超出覆盖范围的没拟合分量占比上限（逐请求降级用，拟合时记下当时的设置）
	Covered        map[string]int64  `json:"covered,omitempty"` // 没拟合分量在拟合样本里已有的占比（ppm），不超过它的部分不算没校准
	Residuals      []FitResidual     `json:"residuals,omitempty"`
	MissingRefs    []string          `json:"missing_refs,omitempty"` // 基线里有、题库里找不到原文的样本（不参与拟合）
	Note           string            `json:"note,omitempty"`
	FittedAt       *time.Time        `json:"fitted_at,omitempty"`
	// RefitError 是上线迁移自动重拟合出错的原因：原拟合结论保留（不改成 error），没选中分词器所以只记录；管理端点重新拟合后清掉。
	RefitError string `json:"refit_error,omitempty"`
}

// FitResidual 是一个样本的拟合结果。
type FitResidual struct {
	Ref             string `json:"ref"`
	Actual          int64  `json:"actual"`
	Predicted       int64  `json:"predicted"`
	ErrPPM          int64  `json:"err_ppm"`
	LOOPredicted    *int64 `json:"loo_predicted,omitempty"`
	LOOErrPPM       *int64 `json:"loo_err_ppm,omitempty"`
	UncalibratedPPM int64  `json:"uncalibrated_ppm"` // 没拟合分量的折合占比
	Evaluated       bool   `json:"evaluated"`        // 是否参与误差判定
}

// Has 报告某分量是否拟合过（f 为 nil 时 false）。
func (f *Fit) Has(comp string) bool {
	if f == nil {
		return false
	}
	for _, c := range f.Fitted {
		if c == comp {
			return true
		}
	}
	return false
}

// FitSample 是一个拟合样本。
type FitSample struct {
	Ref    string
	Texts  []string // 按消息顺序（system 在前）
	Actual int64    // 官方端点上报的输入 token 总数
}

// FitOptions 是拟合参数。
type FitOptions struct {
	MinSamples    int     // 至少多少个样本才拟合（默认 4）
	MinSupport    int     // 分量至少几个支撑样本（默认 2）
	MinShare      float64 // 支撑样本里该分量的最低占比（默认 0.15）
	MinTokens     int64   // 参与误差判定的最小样本（默认 20）
	MinEval       int     // 参与误差判定的样本至少几个（默认 3）
	TolerancePPM  int64   // 容差（默认 50,000）
	ShareLimitPPM int64   // 没拟合分量的占比上限（默认 100,000）
}

func (o FitOptions) norm() FitOptions {
	if o.MinSamples <= 0 {
		o.MinSamples = 4
	}
	if o.MinSupport <= 0 {
		o.MinSupport = 2
	}
	if o.MinShare <= 0 {
		o.MinShare = 0.15
	}
	if o.MinTokens <= 0 {
		o.MinTokens = 20
	}
	if o.MinEval <= 0 {
		o.MinEval = 3
	}
	if o.TolerancePPM <= 0 {
		o.TolerancePPM = 50_000
	}
	if o.ShareLimitPPM <= 0 {
		o.ShareLimitPPM = 100_000
	}
	return o
}

// ranges 是各分量系数的合理范围（超出说明这个分量和别的分量混在一起分不开，或样本有问题）。
var ranges = [NComp][2]float64{
	{0.2, 3}, // cjk
	{0.5, 4}, // word
	{0.1, 3}, // other
	{0.3, 4}, // digit
	{0.2, 3}, // symbol
	{0.2, 6}, // usymbol
}

var baseRange = [2]float64{-30, 60}

type prepared struct {
	ref    string
	x      [NComp]float64
	prior  [NComp]float64 // 旧口径折合
	nmsg   float64
	actual float64
}

// model 是一组拟合了的分量及其系数。
type model struct {
	active [NComp]bool
	base   bool
	coef   Coef // 补齐了默认值；拟合了的分量是拟合值
}

func (m model) predict(p prepared) float64 {
	v := m.coef.Base + m.coef.PerMessage*p.nmsg
	for i := range Comps {
		if m.active[i] {
			v += coefOf(m.coef, i) * p.x[i]
		} else {
			v += p.prior[i]
		}
	}
	return v
}

// shares 是没拟合分量在预测值里的占比（下标 NComp 是没拟合的截距）；拟合了的分量为 0。
func (m model) shares(p prepared) [NComp + 1]float64 {
	var sh [NComp + 1]float64
	tot := m.predict(p)
	if tot <= 0 {
		for i := range sh {
			sh[i] = 1
		}
		return sh
	}
	for i := range Comps {
		if !m.active[i] {
			sh[i] = p.prior[i] / tot
		}
	}
	if !m.base {
		sh[NComp] = max(0, m.coef.Base) / tot
	}
	return sh
}

// covered 是拟合样本里「已经含有」的没拟合分量占比：取主要由拟合分量解释（没拟合部分 ≤ 25%）、且足够长的样本里各分量占比的最大值。
// 例如只用英文段落拟合时，标点（symbol）没单独拟合，但它在段落里本来就占 7%～12%，已被 word 系数吸收，这部分不算「没校准」。
func covered(ps []prepared, m model, opt FitOptions) [NComp + 1]float64 {
	var cov [NComp + 1]float64
	for _, p := range ps {
		if int64(p.actual) < opt.MinTokens {
			continue
		}
		sh := m.shares(p)
		sum := 0.0
		for _, v := range sh {
			sum += v
		}
		if sum > 0.25 {
			continue
		}
		for i, v := range sh {
			cov[i] = max(cov[i], v)
		}
	}
	return cov
}

// excess 是超出覆盖范围的没拟合占比之和（网关逐请求降级与拟合误差判定用同一个口径）。
func excess(sh, cov [NComp + 1]float64) float64 {
	e := 0.0
	for i := range sh {
		e += max(0, sh[i]-cov[i])
	}
	return e
}

// fitModel 在给定分量集合上拟合；分量奇异或越界时逐个放弃。返回 ok=false 表示连截距都解不出来。
func fitModel(ps []prepared, active [NComp]bool, fitBase bool, pd Coef, sup map[string]int, dropped map[string]string) (model, bool) {
	for iter := 0; iter < 2*NComp+4; iter++ {
		for nParams(active, fitBase) > len(ps)-1 {
			j := weakest(active, sup)
			if j < 0 {
				if !fitBase {
					break
				}
				fitBase = false
				mark(dropped, CompBase, "too_few_samples")
				continue
			}
			active[j] = false
			mark(dropped, Comps[j], "too_few_samples")
		}
		if nParams(active, fitBase) == 0 {
			return model{active: active, base: false, coef: pd}, true
		}
		b, ok := solve(ps, active, fitBase, pd.Base, pd.PerMessage)
		if !ok {
			j := weakest(active, sup)
			if j < 0 {
				fitBase = false
				mark(dropped, CompBase, "singular")
				continue
			}
			active[j] = false
			mark(dropped, Comps[j], "singular")
			continue
		}
		m := model{active: active, base: fitBase, coef: pd}
		k := 0
		if fitBase {
			m.coef.Base = round4(b[0])
			k = 1
		}
		bad := -1
		for i := range Comps {
			if !active[i] {
				continue
			}
			v := b[k]
			k++
			if v < ranges[i][0] || v > ranges[i][1] {
				if bad < 0 || sup[Comps[i]] < sup[Comps[bad]] {
					bad = i
				}
			}
			setCoef(&m.coef, i, round4(v))
		}
		if bad >= 0 {
			active[bad] = false
			mark(dropped, Comps[bad], "out_of_range")
			continue
		}
		if fitBase && (m.coef.Base < baseRange[0] || m.coef.Base > baseRange[1]) {
			fitBase = false
			mark(dropped, CompBase, "out_of_range")
			continue
		}
		return m, true
	}
	return model{}, false
}

func mark(d map[string]string, k, why string) {
	if d != nil {
		if _, ok := d[k]; !ok {
			d[k] = why
		}
	}
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

type evalResult struct {
	residuals           []FitResidual
	cov                 [NComp + 1]float64
	evaluated           int
	errPPM, inMax, mean int64
	method              string
}

// evaluate 算样本内与留一误差（只对参与判定的样本取最大值）。
func evaluate(ps []prepared, m model, pd Coef, opt FitOptions) evalResult {
	var er evalResult
	cov := covered(ps, m, opt)
	er.cov = cov
	var sumRel float64
	var looMax int64
	looN, looWant := 0, 0
	for idx, p := range ps {
		v := m.predict(p)
		rel := math.Abs(v-p.actual) / p.actual
		uc := excess(m.shares(p), cov)
		r := FitResidual{Ref: p.ref, Actual: int64(p.actual), Predicted: int64(math.Round(v)), ErrPPM: int64(math.Round(rel * 1e6)),
			UncalibratedPPM: int64(math.Round(uc * 1e6))}
		r.Evaluated = int64(p.actual) >= opt.MinTokens && r.UncalibratedPPM <= opt.ShareLimitPPM
		if r.Evaluated {
			er.evaluated++
			sumRel += rel
			er.inMax = max(er.inMax, r.ErrPPM)
			looWant++
			rest := make([]prepared, 0, len(ps)-1)
			rest = append(rest, ps[:idx]...)
			rest = append(rest, ps[idx+1:]...)
			act := m.active
			for i := range Comps {
				if act[i] && support(rest, i, opt.MinShare, pd) == 0 {
					act[i] = false // 这一折里没有支撑样本的分量固定为旧口径
				}
			}
			if lm, ok := fitModel(rest, act, m.base, pd, map[string]int{}, nil); ok && lm.active == act && lm.base == m.base {
				lv := lm.predict(p)
				lp, le := int64(math.Round(lv)), int64(math.Round(math.Abs(lv-p.actual)/p.actual*1e6))
				r.LOOPredicted, r.LOOErrPPM = &lp, &le
				looN++
				looMax = max(looMax, le)
			}
		}
		er.residuals = append(er.residuals, r)
	}
	if er.evaluated > 0 {
		er.mean = int64(math.Round(sumRel / float64(er.evaluated) * 1e6))
	}
	switch {
	case looWant > 0 && looN == looWant:
		er.errPPM, er.method = looMax, "loo"
	case looN > 0:
		er.errPPM, er.method = max(looMax, er.inMax), "loo_partial"
	default:
		er.errPPM, er.method = er.inMax, "in_sample"
	}
	return er
}

// FitCoef 拟合系数。prior 是旧口径系数（一般是 Coef{}：取默认值）；返回的 Coef 填好了拟合了的分量和 Fit，
// 没有拟合的分量保持 prior 的取值（0 = 旧口径）。
func FitCoef(samples []FitSample, prior Coef, opt FitOptions) (Coef, Fit) {
	opt = opt.norm()
	prior.Fit = nil
	pd := prior.WithDefaults()
	legacy := Coef{CJK: pd.CJK, Word: pd.Word, Digit: pd.Digit, Symbol: pd.Symbol, PerMessage: pd.PerMessage, Base: pd.Base}
	pd = legacy.WithDefaults()
	ps := make([]prepared, 0, len(samples))
	for _, s := range samples {
		if s.Actual <= 0 {
			continue
		}
		c := CountMessages(legacy, s.Texts...)
		ps = append(ps, prepared{ref: s.Ref, x: c.X(), prior: c.Contrib(), nmsg: float64(len(s.Texts)), actual: float64(s.Actual)})
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].ref < ps[j].ref })
	f := Fit{Method: "wls-huber", Samples: len(ps), Support: map[string]int{}, TolerancePPM: opt.TolerancePPM, ShareLimitPPM: opt.ShareLimitPPM,
		Fitted: []string{}, Unfitted: []string{}}
	for i, name := range Comps {
		f.Support[name] = support(ps, i, opt.MinShare, pd)
	}
	out := prior
	if len(ps) < opt.MinSamples {
		f.Status, f.Note = FitInsufficient, "样本不足，没有拟合"
		f.Unfitted = append([]string{CompBase}, Comps[:]...)
		out.Fit = &f
		return out, f
	}
	var active [NComp]bool
	for i, name := range Comps {
		active[i] = f.Support[name] >= opt.MinSupport
	}
	dropped := map[string]string{}
	m, ok := fitModel(ps, active, true, pd, f.Support, dropped)
	if !ok {
		f.Status, f.Note = FitInsufficient, "样本之间分不开各分量，没有拟合"
		f.Unfitted = append([]string{CompBase}, Comps[:]...)
		if len(dropped) > 0 {
			f.Dropped = dropped
		}
		out.Fit = &f
		return out, f
	}
	er := evaluate(ps, m, pd, opt)
	m0, er0 := m, er
	dropped0 := map[string]string{}
	for k, v := range dropped {
		dropped0[k] = v
	}
	// 超容差：逐个去掉分量，取误差降得最多的，直到合格（第 5 步）；去到底也不合格就回到完整模型（报告它的误差）
	for er.errPPM > opt.TolerancePPM && er.evaluated >= opt.MinEval {
		var best *model
		var bestEr evalResult
		bestJ := -1
		for j := range Comps {
			if !m.active[j] {
				continue
			}
			act := m.active
			act[j] = false
			cm, ok := fitModel(ps, act, m.base, pd, f.Support, nil)
			if !ok {
				continue
			}
			ce := evaluate(ps, cm, pd, opt)
			if ce.evaluated < opt.MinEval {
				continue
			}
			if best == nil || ce.errPPM < bestEr.errPPM {
				cm := cm
				best, bestEr, bestJ = &cm, ce, j
			}
		}
		if best == nil {
			break
		}
		mark(dropped, Comps[bestJ], "high_error")
		m, er = *best, bestEr
	}
	if er.errPPM > opt.TolerancePPM || er.evaluated < opt.MinEval {
		m, er, dropped = m0, er0, dropped0
	}
	if m.base {
		f.Fitted = append(f.Fitted, CompBase)
		out.Base = m.coef.Base
	} else {
		f.Unfitted = append(f.Unfitted, CompBase)
	}
	for i, name := range Comps {
		if m.active[i] {
			f.Fitted = append(f.Fitted, name)
			setCoef(&out, i, coefOf(m.coef, i))
		} else {
			f.Unfitted = append(f.Unfitted, name)
		}
	}
	if len(dropped) > 0 {
		f.Dropped = dropped
	}
	f.Residuals, f.Evaluated = er.residuals, er.evaluated
	for i, v := range er.cov {
		if v > 0 {
			if f.Covered == nil {
				f.Covered = map[string]int64{}
			}
			name := CompBase
			if i < NComp {
				name = Comps[i]
			}
			f.Covered[name] = int64(math.Floor(v * 1e6))
		}
	}
	f.ErrPPM, f.ErrMethod, f.InSampleMaxPPM, f.MeanErrPPM = er.errPPM, er.method, er.inMax, er.mean
	switch {
	case er.evaluated < opt.MinEval:
		f.Status, f.Note = FitInsufficient, "能参与误差判定的样本不足（没拟合的内容占比过高或样本太短）"
	case er.errPPM > opt.TolerancePPM:
		f.Status = FitDegraded
	default:
		f.Status = FitOK
	}
	out.Fit = &f
	return out, f
}

func nParams(active [NComp]bool, base bool) int {
	n := 0
	if base {
		n++
	}
	for _, a := range active {
		if a {
			n++
		}
	}
	return n
}

// weakest 是支撑样本最少的在用分量（并列取靠后的，cjk、word 优先保留）；没有返回 -1。
func weakest(active [NComp]bool, sup map[string]int) int {
	j := -1
	for i := range Comps {
		if active[i] && (j < 0 || sup[Comps[i]] <= sup[Comps[j]]) {
			j = i
		}
	}
	return j
}

func support(ps []prepared, i int, minShare float64, pd Coef) int {
	n := 0
	for _, p := range ps {
		tot := pd.Base + pd.PerMessage*p.nmsg
		for _, v := range p.prior {
			tot += v
		}
		if tot > 0 && p.prior[i]/tot >= minShare {
			n++
		}
	}
	return n
}

func coefOf(c Coef, i int) float64 {
	switch Comps[i] {
	case CompCJK:
		return c.CJK
	case CompWord:
		return c.Word
	case CompOther:
		return c.Other
	case CompDigit:
		return c.Digit
	case CompSymbol:
		return c.Symbol
	default:
		return c.USymbol
	}
}

func setCoef(c *Coef, i int, v float64) {
	switch Comps[i] {
	case CompCJK:
		c.CJK, c.CJKPunct = v, v
	case CompWord:
		c.Word = v
	case CompOther:
		c.Other = v
	case CompDigit:
		c.Digit = v
	case CompSymbol:
		c.Symbol = v
	default:
		c.USymbol = v
	}
}

// solve 解加权最小二乘 + Huber 迭代重加权。参数顺序：截距（fitBase 时）在前，然后是 active 分量。
func solve(ps []prepared, active [NComp]bool, fitBase bool, priorBase, perMsg float64) ([]float64, bool) {
	np := nParams(active, fitBase)
	if np == 0 {
		return nil, false
	}
	// 主要由没拟合分量构成的样本（旧口径折合占比 > 25%）不参与求解：它们对拟合分量没有信息，残差只会把拟合带偏
	{
		use := make([]prepared, 0, len(ps))
		for _, p := range ps {
			tot := priorBase + perMsg*p.nmsg
			in := 0.0
			for i, v := range p.prior {
				tot += v
				if !active[i] {
					in += v
				}
			}
			if nParams(active, false) == 0 || (tot > 0 && in/tot <= 0.25) {
				use = append(use, p)
			}
		}
		ps = use
	}
	if len(ps) < np {
		return nil, false
	}
	rows := make([][]float64, len(ps))
	ys := make([]float64, len(ps))
	w0 := make([]float64, len(ps))
	for r, p := range ps {
		row := make([]float64, 0, np)
		y := p.actual - perMsg*p.nmsg
		if fitBase {
			row = append(row, 1)
		} else {
			y -= priorBase
		}
		for i := range Comps {
			if active[i] {
				row = append(row, p.x[i])
			} else {
				y -= p.prior[i]
			}
		}
		rows[r], ys[r] = row, y
		w0[r] = 1 / math.Max(p.actual, 20)
	}
	w := append([]float64(nil), w0...)
	var beta []float64
	for it := 0; it < 10; it++ {
		b, ok := wls(rows, ys, w, np)
		if !ok {
			return nil, false
		}
		beta = b
		// Huber：按相对残差重加权
		rel := make([]float64, len(ps))
		for r := range rows {
			v := 0.0
			for k := range b {
				v += rows[r][k] * b[k]
			}
			rel[r] = math.Abs(v-ys[r]) / math.Max(ps[r].actual, 1)
		}
		s := median(rel) / 0.6745
		cut := 1.345 * math.Max(s, 0.01)
		for r := range w {
			w[r] = w0[r]
			if rel[r] > cut {
				w[r] = w0[r] * cut / rel[r]
			}
		}
	}
	return beta, true
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// wls 解正规方程（高斯消元，部分主元）；奇异时返回 false。
func wls(rows [][]float64, ys, w []float64, np int) ([]float64, bool) {
	a := make([][]float64, np)
	for i := range a {
		a[i] = make([]float64, np+1)
	}
	var scale float64
	for r, row := range rows {
		for i := 0; i < np; i++ {
			for j := 0; j < np; j++ {
				a[i][j] += w[r] * row[i] * row[j]
			}
			a[i][np] += w[r] * row[i] * ys[r]
		}
	}
	for i := 0; i < np; i++ {
		scale = math.Max(scale, math.Abs(a[i][i]))
	}
	if scale == 0 {
		return nil, false
	}
	for c := 0; c < np; c++ {
		p := c
		for r := c + 1; r < np; r++ {
			if math.Abs(a[r][c]) > math.Abs(a[p][c]) {
				p = r
			}
		}
		if math.Abs(a[p][c]) < 1e-9*scale {
			return nil, false
		}
		a[c], a[p] = a[p], a[c]
		for r := 0; r < np; r++ {
			if r == c {
				continue
			}
			f := a[r][c] / a[c][c]
			for k := c; k <= np; k++ {
				a[r][k] -= f * a[c][k]
			}
		}
	}
	out := make([]float64, np)
	for i := range out {
		out[i] = a[i][np] / a[i][i]
	}
	return out, true
}
