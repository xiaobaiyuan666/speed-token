package verification

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/tokencount"
)

// 基线计数系数拟合（先选真实分词器）：verification.baseline_fit 任务（probe 进程，只有它能解开题目原文）把
// meter_coef.fit.status = pending 的基线用其分词样本拟合平台计数系数，写回 meter_coef（计数系数 + fit）。
// 网关按模型当前基线的 meter_coef 计数，并按 fit 决定交叉校验是否只记录（tokencount.Counter.Calibrated）。
//
// 样本原文：先找该模型题库（与验真用的同一份：每个题型最新题集 + 内置题）里同 ref 的分词样本题与计量样本题，
// 找不到再找内置题（内置题原文固定）；都找不到的记 missing_refs、不参与拟合。

// counterKeys 是 meter_coef 里由拟合产出的键（拟合时整体替换）。其余键原样保留：in_coef_ppm、tolerance_in_ppm 等验真参数，
// 以及人工校准的 per_message、tool_base、per_tool（分词样本都是单条消息、不带工具，拟合不出这几项）。
var counterKeys = []string{"cjk", "cjk_punct", "word", "other", "digit", "symbol", "usymbol", "base", "fit", "tokenizer"}

// fitDue 是要拟合的基线：等拟合的，以及 升级前拟合过（有结论、没有 tokenizer 键）的——部署后自动按真实分词器重拟合一次，
// 不先改回 pending（pending 按旧口径照常核对，degraded 的模型会在这几十秒里拿字符估算判罚）。拟合出错的不自动重试。
const fitDue = `(b.meter_coef->'fit'->>'status' = 'pending'
	OR (NOT b.meter_coef ? 'tokenizer' AND b.meter_coef->'fit'->>'status' IN ('ok', 'degraded', 'insufficient')))`

// FitBaselines 拟合所有等拟合的基线，返回处理的条数。
func (s *Service) FitBaselines(ctx context.Context) (int, error) {
	rows, err := s.DB.Query(ctx, `
		SELECT b.id, b.model_code, b.version, b.tokenizer_samples, b.meter_coef, COALESCE(m.count_method, 0)
		  FROM verification_baselines b LEFT JOIN models_catalog m ON m.model_code = b.model_code
		 WHERE `+fitDue+`
		 ORDER BY b.collected_at, b.id LIMIT 50`)
	if err != nil {
		return 0, err
	}
	type cand struct {
		id      int64
		model   string
		version string
		tk, mc  []byte
		method  int16
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.model, &c.version, &c.tk, &c.mc, &c.method); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	p := s.params(ctx)
	banks := map[string]*Bank{}
	bankErr := map[string]error{}
	n := 0
	for _, c := range cands {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		raw, ferr := s.fitOne(ctx, c.model, c.version, c.tk, c.mc, c.method, p, banks, bankErr)
		if ferr != nil {
			// 单条出错不中断整批（否则最早那条卡住、后面的基线永远等不到拟合）。修好后管理端点重新拟合。
			s.Log.Error("verification: 基线拟合出错", "model", c.model, "version", c.version, "err", ferr)
			q, arg := fitErrorUpdate(c.mc, ferr, s.Clock.Now())
			tag, err := s.DB.Exec(ctx, `UPDATE verification_baselines b SET meter_coef = `+q+`
				WHERE id = $1 AND `+fitDue, c.id, arg)
			if err != nil {
				return n, err
			}
			if tag.RowsAffected() > 0 {
				n++
			}
			continue
		}
		tag, err := s.DB.Exec(ctx, `UPDATE verification_baselines b SET meter_coef = $2
			WHERE id = $1 AND `+fitDue, c.id, raw)
		if err != nil {
			return n, err
		}
		if tag.RowsAffected() > 0 {
			n++
			s.Log.Info("verification: baseline fitted", "model", c.model, "version", c.version)
		}
	}
	return n, nil
}

func ptrTime(t time.Time) *time.Time { return &t }

// fitErrorUpdate 是拟合出错时写回 meter_coef 的表达式（参数 $2）：
//   - 等拟合的基线（新登记、管理端点了重新拟合）：fit 记 error，管理端显示「拟合出错」；
//   - 上线迁移自动重拟合的旧基线（原来有结论）：原 fit 原样保留、只加 refit_error（审查发现：以前整个换成 error，
//     而当时 error 按旧口径照常判罚，原来 degraded、只记录的模型会改拿字符估算判卖家虚报），并写一个没选中的 tokenizer 块
//     （name 为空），退出自动重拟合范围（不每 30 秒重试同一个错）。没选中分词器 → 字符估算只记录（Counter.Calibrated）。
func fitErrorUpdate(oldMC []byte, ferr error, now time.Time) (string, []byte) {
	var old struct {
		Fit *tokencount.Fit `json:"fit"`
	}
	_ = json.Unmarshal(oldMC, &old)
	if old.Fit == nil || old.Fit.Status == tokencount.FitPending {
		fe, _ := json.Marshal(tokencount.Fit{Status: tokencount.FitError, Note: ferr.Error(), FittedAt: ptrTime(now.UTC())})
		return `jsonb_set(meter_coef, '{fit}', $2::jsonb)`, fe
	}
	patch, _ := json.Marshal(map[string]any{
		"refit_error": ferr.Error(),
		"tokenizer": tokencount.TokenizerFit{Candidates: []tokencount.TokenizerCandidate{},
			Note: "自动重新拟合出错，未选定分词器：原拟合结论保留，字符估算只记录；排除问题后点「重新拟合」"},
	})
	return `jsonb_set(meter_coef, '{fit,refit_error}', ($2::jsonb)->'refit_error') || jsonb_build_object('tokenizer', ($2::jsonb)->'tokenizer')`, patch
}

// fitOne 拟合一条基线，返回新的 meter_coef。题库按模型缓存（含加载错误，同一模型的其他基线不重复解密）。
func (s *Service) fitOne(ctx context.Context, model, version string, tk, mcRaw []byte, method int16, p params,
	banks map[string]*Bank, bankErr map[string]error) ([]byte, error) {
	if err, bad := bankErr[model]; bad {
		return nil, err
	}
	bank, ok := banks[model]
	if !ok {
		b, err := LoadBank(ctx, s.DB, s.Opener, model)
		if err != nil {
			bankErr[model] = fmt.Errorf("题库加载失败: %w", err)
			return nil, bankErr[model]
		}
		banks[model], bank = b, b
	}
	var samples map[string]SampleCount
	if err := json.Unmarshal(tk, &samples); err != nil {
		return nil, fmt.Errorf("基线 %s/%s tokenizer_samples 格式不对: %w", model, version, err)
	}
	var mc MeterCoef
	_ = json.Unmarshal(mcRaw, &mc)
	raw, err := fitBaselineCoef(mcRaw, samples, bank, fitOptions(p, mc, method), s.Clock.Now())
	if err != nil {
		return nil, fmt.Errorf("基线 %s/%s: %w", model, version, err)
	}
	return raw, nil
}

// fitOptions：容差与交叉校验输入侧相同（基线 tolerance_in_ppm 覆盖系统设置；ratio 法另加 ratio_extra）。
func fitOptions(p params, mc MeterCoef, method int16) tokencount.FitOptions {
	tol := p.TolInPPM
	if mc.TolInPPM != nil {
		tol = *mc.TolInPPM
	}
	if method == enum.CountRatio {
		tol += p.TolRatioExtraPPM
	}
	return tokencount.FitOptions{TolerancePPM: tol, ShareLimitPPM: p.MeterUncalSharePPM}
}

// sampleTexts 按 ref 找样本原文（题库优先，其次内置题）。
func sampleTexts(bank *Bank, ref string) ([]string, bool) {
	find := func(qs []QuestionPayload) ([]string, bool) {
		for _, q := range qs {
			if q.Ref == ref {
				if q.System != "" {
					return []string{q.System, q.Prompt}, true
				}
				return []string{q.Prompt}, true
			}
		}
		return nil, false
	}
	if bank != nil {
		for _, kind := range []int16{enum.QuestionTokenizer, enum.QuestionMeter} {
			var ps []QuestionPayload
			for _, q := range bank.ByKind[kind] {
				ps = append(ps, q.QuestionPayload)
			}
			if t, ok := find(ps); ok {
				return t, true
			}
		}
	}
	for _, kind := range []int16{enum.QuestionTokenizer, enum.QuestionMeter} {
		if t, ok := find(builtin[kind]); ok {
			return t, true
		}
	}
	return nil, false
}

// fitBaselineCoef 拟合并返回新的 meter_coef（原有的非计数键保留）。不读写库，便于测试。
func fitBaselineCoef(oldMC []byte, samples map[string]SampleCount, bank *Bank, opt tokencount.FitOptions, now time.Time) ([]byte, error) {
	refs := make([]string, 0, len(samples))
	for r := range samples {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	var fs []tokencount.FitSample
	var missing []string
	for _, r := range refs {
		texts, ok := sampleTexts(bank, r)
		if !ok {
			missing = append(missing, r)
			continue
		}
		fs = append(fs, tokencount.FitSample{Ref: r, Texts: texts, Actual: samples[r].In})
	}
	var old tokencount.Coef
	if len(oldMC) > 0 {
		_ = json.Unmarshal(oldMC, &old)
	}
	coef, fit := tokencount.FitCoef(fs, tokencount.Coef{PerMessage: old.PerMessage}, opt)
	t := now.UTC()
	fit.FittedAt = &t
	fit.MissingRefs = missing
	if len(missing) > 0 {
		fit.Note = strings.TrimSpace(fit.Note + " 有 " + itoa(len(missing)) + " 个样本在题库里找不到原文，未参与拟合")
	}
	coef.Fit = &fit
	// 再逐个试真实分词器，选中的用于判罚；都不合格时字符估算只作兜底（ok 改记 degraded）
	tokencount.ApplyTokenizerFit(&coef, tokencount.FitTokenizer(fs, opt))
	m := map[string]json.RawMessage{}
	if len(oldMC) > 0 {
		if err := json.Unmarshal(oldMC, &m); err != nil {
			return nil, fmt.Errorf("meter_coef: %w", err)
		}
	}
	for _, k := range counterKeys {
		delete(m, k)
	}
	nb, err := json.Marshal(coef)
	if err != nil {
		return nil, err
	}
	var nm map[string]json.RawMessage
	if err := json.Unmarshal(nb, &nm); err != nil {
		return nil, err
	}
	for k, v := range nm {
		m[k] = v
	}
	return json.Marshal(m)
}

// pendingFit 是新登记或要求重新拟合的基线写进 meter_coef 的标记。
func pendingFit(mc []byte) ([]byte, error) {
	m := map[string]json.RawMessage{}
	if len(mc) > 0 {
		if err := json.Unmarshal(mc, &m); err != nil {
			return nil, err
		}
	}
	m["fit"] = json.RawMessage(`{"status":"pending"}`)
	return json.Marshal(m)
}

// EvalTokenizers 用内置题原文对一份分词样本试全部真实分词器（离线评估用，cmd/tokeneval），返回选择结果与找不到原文的 ref。
func EvalTokenizers(samples map[string]SampleCount, opt tokencount.FitOptions) (tokencount.TokenizerFit, []string) {
	refs := make([]string, 0, len(samples))
	for r := range samples {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	var fs []tokencount.FitSample
	var missing []string
	for _, r := range refs {
		texts, ok := sampleTexts(nil, r)
		if !ok {
			missing = append(missing, r)
			continue
		}
		fs = append(fs, tokencount.FitSample{Ref: r, Texts: texts, Actual: samples[r].In})
	}
	return tokencount.FitTokenizer(fs, opt), missing
}
