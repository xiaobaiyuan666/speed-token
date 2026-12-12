package tokencount

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"speedtoken/server/internal/platform/tokenizer"
)

// 真实分词器的选择：不靠模型名猜，用基线的分词样本（题目原文 + 官方端点上报的输入 token 数）逐个试候选分词器。
//
// 模型：官方计数 = Σ 每条消息的文本 token（真实分词器）+ 每条消息开销 × 消息条数 + 每请求开销。两个开销都是整数常数（聊天模板的固定 token）：
//   - 样本里消息条数不止一种时，每条消息开销在 0～8 之间取使加权绝对误差最小的；只有一种时两者分不开，每条消息开销取该分词器官方模板的默认值，
//     差额全部归入每请求开销（单条消息的请求两种拆法算出来一样）；
//   - 每请求开销取残差的加权中位数（权重 1 / max(官方计数, 20)，近似按相对误差）。
//
// 误差：留一法（去掉一个样本重新定常数，再预测它）的最大相对误差，只看官方计数 ≥ MinTokens 的样本（与字符估算拟合相同）。
// 判定：样本 ≥ MinSamples、参与判定 ≥ MinEval、最大留一误差 ≤ 容差的候选才合格；合格的取误差最小的（并列取平均误差小的）。
// 两个合格候选误差完全相同（样本分不开，例如只有英文）时不选：它们在样本没覆盖的内容上可能差很多。
// 都不合格时 Name 为空：网关退回字符估算，且字符估算不拿来判罚（Fit.Status 记 degraded，见 ApplyTokenizerFit）。

// TokenizerFit 是分词器选择的结果（存进 meter_coef.tokenizer，管理端基线页展示）。只有数字与题目 ref，不含原文。
type TokenizerFit struct {
	Name             string               `json:"name"`               // 选中的分词器；空 = 没有合格的
	PerMessage       int64                `json:"per_message"`        // 每条消息的格式开销（token）
	Base             int64                `json:"base"`               // 每个请求的格式开销（token）
	PerMessageFitted bool                 `json:"per_message_fitted"` // false：样本消息条数都一样，每条消息开销取分词器默认值
	ErrPPM           int64                `json:"err_ppm"`            // 参与判定样本的最大留一相对误差
	InSampleMaxPPM   int64                `json:"in_sample_max_ppm"`
	MeanErrPPM       int64                `json:"mean_err_ppm"`
	Samples          int                  `json:"samples"`
	Evaluated        int                  `json:"evaluated"`
	TolerancePPM     int64                `json:"tolerance_ppm"`
	Candidates       []TokenizerCandidate `json:"candidates"`
	Residuals        []TokenizerResidual  `json:"residuals,omitempty"` // 选中分词器的逐样本结果
	Note             string               `json:"note,omitempty"`
}

// TokenizerCandidate 是一个候选分词器的拟合结果。
type TokenizerCandidate struct {
	Name           string `json:"name"`
	PerMessage     int64  `json:"per_message"`
	Base           int64  `json:"base"`
	ErrPPM         int64  `json:"err_ppm"`
	InSampleMaxPPM int64  `json:"in_sample_max_ppm"`
	MeanErrPPM     int64  `json:"mean_err_ppm"`
	Evaluated      int    `json:"evaluated"`
	OK             bool   `json:"ok"`
	Note           string `json:"note,omitempty"`
}

// TokenizerResidual 是一个样本在选中分词器下的结果。
type TokenizerResidual struct {
	Ref          string `json:"ref"`
	Actual       int64  `json:"actual"`
	Text         int64  `json:"text"` // 分词器数出的文本 token（不含格式开销）
	Predicted    int64  `json:"predicted"`
	ErrPPM       int64  `json:"err_ppm"`
	LOOPredicted *int64 `json:"loo_predicted,omitempty"`
	LOOErrPPM    *int64 `json:"loo_err_ppm,omitempty"`
	Evaluated    bool   `json:"evaluated"`
}

// Active 报告是否选中了分词器（f 为 nil 时 false）。
func (f *TokenizerFit) Active() bool { return f != nil && f.Name != "" }

type tkPoint struct {
	ref    string
	text   int64 // 分词器文本 token
	nmsg   int64
	actual int64
}

// tkModel 是一组格式常数。
type tkModel struct{ pm, base int64 }

func (m tkModel) predict(p tkPoint) int64 { return p.text + m.pm*p.nmsg + m.base }

func tkWeight(actual int64) float64 { return 1 / math.Max(float64(actual), 20) }

// fitConsts 定两个整数常数：每条消息开销（可拟合时在 0～8 里挑）与每请求开销（加权中位数）。
func fitConsts(ps []tkPoint, defPM int64, fitPM bool) tkModel {
	pms := []int64{defPM}
	if fitPM {
		pms = pms[:0]
		for pm := int64(0); pm <= 8; pm++ {
			pms = append(pms, pm)
		}
	}
	best, bestScore := tkModel{pm: defPM}, math.Inf(1)
	type rw struct {
		r int64
		w float64
	}
	for _, pm := range pms {
		rs := make([]rw, len(ps))
		tot := 0.0
		for i, p := range ps {
			rs[i] = rw{p.actual - p.text - pm*p.nmsg, tkWeight(p.actual)}
			tot += rs[i].w
		}
		sort.Slice(rs, func(i, j int) bool { return rs[i].r < rs[j].r })
		var b int64
		acc := 0.0
		for _, x := range rs {
			acc += x.w
			if acc >= tot/2 {
				b = x.r
				break
			}
		}
		score := 0.0
		for _, x := range rs {
			score += x.w * math.Abs(float64(x.r-b))
		}
		// 并列取离默认值近的每条消息开销
		if score < bestScore-1e-12 || (math.Abs(score-bestScore) <= 1e-12 && absI(pm-defPM) < absI(best.pm-defPM)) {
			best, bestScore = tkModel{pm: pm, base: b}, score
		}
	}
	return best
}

func absI(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func relPPM(pred, actual int64) int64 {
	return int64(math.Round(math.Abs(float64(pred-actual)) / float64(actual) * 1e6))
}

// FitTokenizer 对每个候选分词器拟合格式常数并算误差，选出合格的分词器。candidates 为空时试全部已接入的分词器。
func FitTokenizer(samples []FitSample, opt FitOptions, candidates ...string) TokenizerFit {
	opt = opt.norm()
	if len(candidates) == 0 {
		candidates = tokenizer.Names()
	}
	out := TokenizerFit{TolerancePPM: opt.TolerancePPM, Candidates: []TokenizerCandidate{}}
	var ss []FitSample
	for _, s := range samples {
		if s.Actual > 0 {
			ss = append(ss, s)
		}
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].Ref < ss[j].Ref })
	out.Samples = len(ss)
	type result struct {
		cand  TokenizerCandidate
		model tkModel
		res   []TokenizerResidual
		fitPM bool
	}
	var best *result
	for _, name := range candidates {
		c := TokenizerCandidate{Name: name}
		tk, err := tokenizer.Get(name)
		if err != nil {
			c.Note = "不可用：" + err.Error()
			out.Candidates = append(out.Candidates, c)
			continue
		}
		ps := make([]tkPoint, 0, len(ss))
		nmsgs := map[int64]bool{}
		for _, s := range ss {
			p := tkPoint{ref: s.Ref, nmsg: int64(len(s.Texts)), actual: s.Actual}
			for _, t := range s.Texts {
				n, err := tk.Count(t)
				if err != nil {
					c.Note = "计数出错：" + err.Error()
					break
				}
				p.text += int64(n)
			}
			nmsgs[p.nmsg] = true
			ps = append(ps, p)
		}
		if c.Note != "" {
			out.Candidates = append(out.Candidates, c)
			continue
		}
		info, _ := tokenizer.Lookup(name)
		fitPM := len(nmsgs) > 1
		m := fitConsts(ps, info.Default, fitPM)
		c.PerMessage, c.Base = m.pm, m.base
		var res []TokenizerResidual
		var sum float64
		for i, p := range ps {
			pred := m.predict(p)
			r := TokenizerResidual{Ref: p.ref, Actual: p.actual, Text: p.text, Predicted: pred, ErrPPM: relPPM(pred, p.actual), Evaluated: p.actual >= opt.MinTokens}
			if r.Evaluated {
				c.Evaluated++
				sum += float64(r.ErrPPM)
				c.InSampleMaxPPM = max(c.InSampleMaxPPM, r.ErrPPM)
				if len(ps) > 1 {
					rest := make([]tkPoint, 0, len(ps)-1)
					rest = append(rest, ps[:i]...)
					rest = append(rest, ps[i+1:]...)
					lm := fitConsts(rest, info.Default, fitPM)
					lp := lm.predict(p)
					le := relPPM(lp, p.actual)
					r.LOOPredicted, r.LOOErrPPM = &lp, &le
					c.ErrPPM = max(c.ErrPPM, le)
				}
			}
			res = append(res, r)
		}
		if c.Evaluated > 0 {
			c.MeanErrPPM = int64(math.Round(sum / float64(c.Evaluated)))
		}
		switch {
		case len(ps) < opt.MinSamples || c.Evaluated < opt.MinEval:
			c.Note = "样本不足"
		case c.ErrPPM > opt.TolerancePPM:
			c.Note = "误差超容差"
		default:
			c.OK = true
		}
		out.Candidates = append(out.Candidates, c)
		if c.OK && (best == nil || c.ErrPPM < best.cand.ErrPPM || (c.ErrPPM == best.cand.ErrPPM && c.MeanErrPPM < best.cand.MeanErrPPM)) {
			best = &result{cand: c, model: m, res: res, fitPM: fitPM}
		}
	}
	if best == nil {
		out.Note = "没有误差在容差内的真实分词器：退回字符估算，交叉校验只记录"
		few := true
		for _, c := range out.Candidates {
			if c.Note != "样本不足" && !strings.HasPrefix(c.Note, "不可用") {
				few = false
			}
		}
		if few {
			out.Note = "样本不足，没有选分词器：退回字符估算，交叉校验只记录"
		}
		return out
	}
	// 区分度：别的候选误差与选中的完全相同（例如只有英文样本时 o200k 与 cl100k 数得一样），说明样本分不开它们——
	// 两者在样本没覆盖的内容上可能差很多，拿来判罚会冤枉人，所以不选；另有候选也在容差内但误差更大时照选，说明里提示区分度。
	var tied, close []string
	for _, c := range out.Candidates {
		if !c.OK || c.Name == best.cand.Name {
			continue
		}
		if c.ErrPPM == best.cand.ErrPPM && c.MeanErrPPM == best.cand.MeanErrPPM {
			tied = append(tied, c.Name)
		} else {
			close = append(close, fmt.Sprintf("%s（留一 %.1f%%）", c.Name, float64(c.ErrPPM)/1e4))
		}
	}
	if len(tied) > 0 {
		out.Note = "样本分不开候选分词器 " + best.cand.Name + "、" + joinNames(tied) + "（误差相同）：不选，交叉校验只记录；补充多语言分词样本后重新拟合"
		return out
	}
	out.Name, out.PerMessage, out.Base, out.PerMessageFitted = best.cand.Name, best.model.pm, best.model.base, best.fitPM
	out.ErrPPM, out.InSampleMaxPPM, out.MeanErrPPM, out.Evaluated = best.cand.ErrPPM, best.cand.InSampleMaxPPM, best.cand.MeanErrPPM, best.cand.Evaluated
	out.Residuals = best.res
	if len(close) > 0 {
		out.Note = "另有候选也在容差内：" + joinNames(close) + "；样本区分度偏低，建议补充多语言分词样本"
	}
	return out
}

func joinNames(ns []string) string {
	s := ""
	for i, n := range ns {
		if i > 0 {
			s += "、"
		}
		s += n
	}
	return s
}

// ApplyTokenizerFit 把分词器选择的结论并进拟合结果：选中分词器时整体判 ok（判罚用真实分词器）；
// 都不合格时字符估算的 ok 改记 degraded（字符估算只作兜底与筛查，不判罚），字符估算自己的结论留在 EstimateStatus。
func ApplyTokenizerFit(c *Coef, tf TokenizerFit) {
	c.Tokenizer = &tf
	if c.Fit == nil {
		return
	}
	f := c.Fit
	f.EstimateStatus = f.Status
	if tf.Active() {
		f.Status, f.Counter = FitOK, "tokenizer:"+tf.Name
		return
	}
	f.Counter = "estimate"
	if f.Status == FitOK {
		f.Status = FitDegraded
		f.Note = trimJoin(f.Note, "没有合格的真实分词器，字符估算只作兜底，不判罚")
	}
}

func trimJoin(a, b string) string {
	if a == "" {
		return b
	}
	return a + "；" + b
}
