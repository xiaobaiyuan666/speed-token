package verification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"time"
	"unicode"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/tokencount"
)

// 题库与基线（verification_baselines / verification_questions）。
//
// 题目加密存放（crypto.PurposeVerifyQuestion，AAD = "verify_question:vq_…"），只有 probe 进程能解；
// 报告只记题目的 ref、题型和判定结果，不记题目原文和回答，卖家视图连 ref 也不输出。

// QuestionPayload 是 verification_questions.payload_enc 解密后的 JSON。
type QuestionPayload struct {
	Ref       string `json:"ref"`                  // 题目编号，基线按它对照（tokenizer_samples 的键）
	Prompt    string `json:"prompt"`               // 题目正文
	System    string `json:"system,omitempty"`     // 可选的系统提示
	MaxTokens int    `json:"max_tokens,omitempty"` // 控制输出长度（计量样本）
	Answer    string `json:"answer,omitempty"`     // 题集：期望答案
	Match     string `json:"match,omitempty"`      // 题集判定：contains（默认）| exact | regex
	Feature   string `json:"feature,omitempty"`    // 能力边界题：tools | json | vision（只记录）
}

// Question 是一道已解密的题。
type Question struct {
	ID         int64
	SetVersion string
	Kind       int16
	QuestionPayload
}

func (q QuestionPayload) validate(kind int16) error {
	if q.Ref == "" || len(q.Ref) > 64 {
		return errors.New("ref 必填，最长 64 字符")
	}
	if strings.TrimSpace(q.Prompt) == "" {
		return errors.New("prompt 必填")
	}
	if len(q.Prompt) > 200_000 {
		return errors.New("prompt 过长")
	}
	if q.MaxTokens < 0 || q.MaxTokens > 4096 {
		return errors.New("max_tokens 取 0–4096")
	}
	switch kind {
	case enum.QuestionSet:
		if q.Answer == "" {
			return errors.New("题集必须给出 answer")
		}
		switch q.Match {
		case "", "contains", "exact":
		case "regex":
			if _, err := regexp.Compile(q.Answer); err != nil {
				return errors.New("answer 不是合法的正则表达式")
			}
		default:
			return errors.New("match 只能是 contains、exact、regex")
		}
	case enum.QuestionCapability:
		switch q.Feature {
		case "", "tools", "json", "vision":
		default:
			return errors.New("feature 只能是 tools、json、vision")
		}
	}
	return nil
}

// correct 判定题集答案。
func (q QuestionPayload) correct(text string) bool {
	t := strings.TrimSpace(text)
	switch q.Match {
	case "exact":
		return strings.EqualFold(t, strings.TrimSpace(q.Answer))
	case "regex":
		re, err := regexp.Compile(q.Answer)
		return err == nil && re.MatchString(t)
	default:
		return strings.Contains(strings.ToLower(t), strings.ToLower(strings.TrimSpace(q.Answer)))
	}
}

// questionAAD 是题目密文绑定的 AAD。
func questionAAD(id int64) string { return "verify_question:" + ids.Format(ids.Question, id) }

// Bank 是一次验真可用的题目，按题型分组。
type Bank struct {
	SetVersion string
	ByKind     map[int16][]Question
}

// builtinSetVersion 是内置默认题目的版本号：题库里没有对应题型时用它（开发环境与新模型冷启动）。
const builtinSetVersion = "builtin-1"

var builtin = map[int16][]QuestionPayload{
	enum.QuestionTokenizer: {
		{Ref: "tk-rare-1", Prompt: "Ⅻ ∮ ⌘ ✓ ẞ ǅ ꙮ 𝔘𝔫𝔦𝔠𝔬𝔡𝔢 — please reply OK.", MaxTokens: 8},
		{Ref: "tk-digits-1", Prompt: "3141592653589793238462643383279502884197169399375105820974944592 reply OK", MaxTokens: 8},
		{Ref: "tk-multi-1", Prompt: "日本語のテキスト، النص العربي، 한국어 텍스트, Ελληνικά — reply OK.", MaxTokens: 8},
		// 计数校准样本：每类内容至少两条，供基线拟合平台计数系数（中文 / 日文、代码、西里尔与其他文字、数字、emoji 与特殊符号）。
		// 也照常参与 V5 分词比对（V5 只比基线里有计数的 ref）。不用 < > &：Go 的 JSON 编码会转义它们，开发假上游按 JSON 长度计数，会和 e2e 的 Python 算法对不上。
		{Ref: "tk-zh-1", Prompt: "人工智能正在改变我们的工作方式。许多公司开始使用大语言模型来处理客服、写作和数据分析等任务，但也需要关注数据安全和成本控制。请只回复 OK。", MaxTokens: 8},
		{Ref: "tk-zh-2", Prompt: "春天来了，公园里的桃花和樱花都开了。周末的时候，很多家庭带着孩子去散步、放风筝，湖边还有人在钓鱼和拍照，到处都是热闹的笑声。请只回复 OK。", MaxTokens: 8},
		{Ref: "tk-ja-1", Prompt: "東京の天気は午後から雨になる予報です。傘を持って出かけたほうがいいでしょう。駅の近くのカフェで友達と会う約束があります。「OK」とだけ返信してください。", MaxTokens: 8},
		{Ref: "tk-code-1", Prompt: "def merge(a, b):\n    out = {}\n    for k, v in a.items():\n        out[k] = v\n    for k, v in b.items():\n        out[k] = out.get(k, 0) + v\n    return out\n# reply OK", MaxTokens: 8},
		{Ref: "tk-code-2", Prompt: "function sum(xs) { return xs.reduce(function (a, b) { return a + b; }, 0); }\nif (sum([a, b]) !== total) { throw new Error(\"mismatch: \" + a + \"/\" + b); }\n// reply OK", MaxTokens: 8},
		{Ref: "tk-ru-1", Prompt: "Сегодня утром в городе шёл сильный снег, поэтому многие жители решили остаться дома и работать удалённо. Ответьте только OK.", MaxTokens: 8},
		{Ref: "tk-el-1", Prompt: "Η βιβλιοθήκη της πόλης θα παραμείνει ανοιχτή μέχρι αργά το βράδυ κατά τη διάρκεια των εξετάσεων. Απαντήστε μόνο OK.", MaxTokens: 8},
		{Ref: "tk-ar-1", Prompt: "تفتح المكتبة العامة أبوابها كل يوم من الصباح حتى المساء، ويمكن للطلاب استعارة الكتب مجانًا. أجب فقط بكلمة OK.", MaxTokens: 8},
		{Ref: "tk-emoji-1", Prompt: "🎉🎂🎁 ✨🌟⭐ 🚀🛰️🌍 ❤️💙💚 ➜ ⇄ ∑ ∞ ≈ ≠ ± × ÷ — reply OK.", MaxTokens: 8},
		{Ref: "tk-num-1", Prompt: "Q1 2025: 1,284,507; Q2: 1,391,226; Q3: 1,402,918; Q4: 1,517,334; total 5,595,985 (+8.7%), 2024: 4,871,002. reply OK", MaxTokens: 8},
	},
	enum.QuestionMeter: {
		{Ref: "mt-1", MaxTokens: 16, Prompt: strings.Repeat("The committee reviewed the quarterly logistics report and noted steady improvement in delivery times. ", 4) + "Reply with the single word OK."},
		{Ref: "mt-2", MaxTokens: 16, Prompt: strings.Repeat("A gardener plants tomatoes, basil and peppers along the southern fence where the sun is strongest. ", 6) + "Reply with the single word OK."},
		{Ref: "mt-3", MaxTokens: 16, Prompt: strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 8) + "Reply with the single word OK."},
		{Ref: "mt-4", MaxTokens: 16, Prompt: strings.Repeat("The library extended its weekend hours so that students could prepare for the final examinations. ", 5) + "Reply with the single word OK."},
		{Ref: "mt-5", MaxTokens: 16, Prompt: strings.Repeat("Fresh snow covered the mountain trail, and the rangers closed the upper section for safety reasons. ", 7) + "Reply with the single word OK."},
	},
	enum.QuestionSet: {
		{Ref: "qs-arith-1", Prompt: "What is 17 multiplied by 23? Answer with the number only.", Answer: "391", MaxTokens: 16},
		{Ref: "qs-logic-1", Prompt: "If all bloops are razzies and all razzies are lazzies, are all bloops lazzies? Answer yes or no.", Answer: "yes", MaxTokens: 8},
		{Ref: "qs-str-1", Prompt: "Reverse the string 'verification' and reply with the result only.", Answer: "noitacifirev", MaxTokens: 16},
	},
}

// LoadBank 读取并解密适用于该模型的启用题目：每个题型取最新的题集版本；题库里没有的题型用内置默认题。
func LoadBank(ctx context.Context, q db.Querier, opener crypto.PurposeOpener, modelCode string) (*Bank, error) {
	rows, err := q.Query(ctx, `
		SELECT id, set_version, kind, payload_enc FROM verification_questions
		 WHERE status = 1 AND (cardinality(model_scope) = 0 OR $1 = ANY (model_scope))
		 ORDER BY created_at DESC, id DESC`, modelCode)
	if err != nil {
		return nil, err
	}
	type rawQ struct {
		id      int64
		set     string
		kind    int16
		payload []byte
	}
	var raws []rawQ
	for rows.Next() {
		var r rawQ
		if err := rows.Scan(&r.id, &r.set, &r.kind, &r.payload); err != nil {
			rows.Close()
			return nil, err
		}
		raws = append(raws, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	b := &Bank{ByKind: map[int16][]Question{}}
	latest := map[int16]string{} // 每个题型只用最新的题集版本
	var versions []string
	for _, r := range raws {
		if v, ok := latest[r.kind]; ok && v != r.set {
			continue
		}
		if opener == nil {
			return nil, errors.New("verification: 当前进程不能解密题目")
		}
		sealed, err := crypto.Unpack(r.payload)
		if err != nil {
			return nil, fmt.Errorf("verification: 题目 %d 密文格式: %w", r.id, err)
		}
		plain, err := opener.OpenFor(ctx, crypto.PurposeVerifyQuestion, sealed, questionAAD(r.id))
		if err != nil {
			return nil, fmt.Errorf("verification: 题目 %d 解密: %w", r.id, err)
		}
		var p QuestionPayload
		err = json.Unmarshal(plain, &p)
		crypto.Zero(plain)
		if err != nil {
			return nil, fmt.Errorf("verification: 题目 %d 内容: %w", r.id, err)
		}
		if _, ok := latest[r.kind]; !ok {
			latest[r.kind] = r.set
			versions = append(versions, r.set)
		}
		b.ByKind[r.kind] = append(b.ByKind[r.kind], Question{ID: r.id, SetVersion: r.set, Kind: r.kind, QuestionPayload: p})
	}
	usedBuiltin := false
	for kind, list := range builtin {
		if len(b.ByKind[kind]) > 0 {
			continue
		}
		usedBuiltin = true
		for _, p := range list {
			b.ByKind[kind] = append(b.ByKind[kind], Question{SetVersion: builtinSetVersion, Kind: kind, QuestionPayload: p})
		}
	}
	if usedBuiltin {
		versions = append(versions, builtinSetVersion)
	}
	b.SetVersion = strings.Join(dedupe(versions), "+")
	return b, nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// pick 随机取至多 n 道题，优先不在 exclude 里的（加测换题）。
func (b *Bank) pick(kind int16, n int, exclude map[string]bool) []Question {
	all := append([]Question(nil), b.ByKind[kind]...)
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	var fresh, used []Question
	for _, q := range all {
		if exclude[q.Ref] {
			used = append(used, q)
		} else {
			fresh = append(fresh, q)
		}
	}
	out := append(fresh, used...)
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// ---- 基线 ----

// SampleCount 是一个样本在官方端点上的 token 数。
type SampleCount struct {
	In  int64  `json:"in"`
	Out *int64 `json:"out,omitempty"`
}

// MeterCoef 是 verification_baselines.meter_coef：平台计数到官方 token 数的校准与容差（覆盖系统设置）。
type MeterCoef struct {
	// InCoefPPM、OutCoefPPM：不再使用（验真与网关统一用 tokencount 计数器，系数来自拟合与真实分词器），只为兼容旧基线保留读取。
	InCoefPPM       *int64 `json:"in_coef_ppm,omitempty"`
	OutCoefPPM      *int64 `json:"out_coef_ppm,omitempty"`
	TolInPPM        *int64 `json:"tolerance_in_ppm,omitempty"`
	TolOutPPM       *int64 `json:"tolerance_out_ppm,omitempty"`
	TokenizerTolPPM *int64 `json:"tokenizer_tolerance_ppm,omitempty"`
}

// AnswerProfile 是 verification_baselines.answer_profile：题集得分区间与协议特征。
type AnswerProfile struct {
	ScoreMinPPM   *int64   `json:"score_min_ppm,omitempty"` // 得分低于它进灰区
	ScoreMaxPPM   *int64   `json:"score_max_ppm,omitempty"` // 只记录
	IDPrefix      string   `json:"id_prefix,omitempty"`     // V14：官方响应 id 的前缀
	FinishReasons []string `json:"finish_reasons,omitempty"`
	ObjectType    string   `json:"object,omitempty"` // V14：非流式响应的 object / type 字段
}

// PerfRange 是 verification_baselines.perf_range：首字延迟与输出速度区间。
type PerfRange struct {
	TTFTMsMin *float64 `json:"ttft_ms_min,omitempty"`
	TTFTMsMax *float64 `json:"ttft_ms_max,omitempty"`
	TPSMin    *float64 `json:"tps_min,omitempty"`
	TPSMax    *float64 `json:"tps_max,omitempty"`
}

// Baseline 是一份模型基线。
type Baseline struct {
	ID          int64
	ModelCode   string
	Version     string
	Tokenizer   map[string]SampleCount
	Meter       MeterCoef
	Count       tokencount.Coef // meter_coef 里的平台计数系数与拟合结果
	Answer      AnswerProfile
	Perf        PerfRange
	CollectedAt time.Time
	CollectedBy *int64
}

// LoadBaseline 取模型的基线：models_catalog.baseline_version 有值时用那一版，否则用最新采集的一版。没有基线返回 nil。
// 首个上架采集的候选（first-listing-*）在设为当前之前不参与比对。
func LoadBaseline(ctx context.Context, q db.Querier, modelCode string) (*Baseline, error) {
	var b Baseline
	var tk, mc, ap, pr []byte
	err := q.QueryRow(ctx, `
		SELECT b.id, b.model_code, b.version, b.tokenizer_samples, b.meter_coef, b.answer_profile, b.perf_range, b.collected_at, b.collected_by
		  FROM verification_baselines b
		  LEFT JOIN models_catalog m ON m.model_code = b.model_code
		 WHERE b.model_code = $1 AND (b.version = m.baseline_version OR b.version NOT LIKE 'first-listing-%')
		 ORDER BY (b.version = m.baseline_version) DESC NULLS LAST, b.collected_at DESC, b.id DESC
		 LIMIT 1`, modelCode).Scan(&b.ID, &b.ModelCode, &b.Version, &tk, &mc, &ap, &pr, &b.CollectedAt, &b.CollectedBy)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeBaseline(&b, tk, mc, ap, pr); err != nil {
		return nil, fmt.Errorf("verification: 基线 %s/%s: %w", b.ModelCode, b.Version, err)
	}
	return &b, nil
}

func decodeBaseline(b *Baseline, tk, mc, ap, pr []byte) error {
	b.Tokenizer = map[string]SampleCount{}
	if len(tk) > 0 {
		if err := json.Unmarshal(tk, &b.Tokenizer); err != nil {
			return fmt.Errorf("tokenizer_samples: %w", err)
		}
	}
	for _, x := range []struct {
		raw []byte
		dst any
		n   string
	}{{mc, &b.Meter, "meter_coef"}, {mc, &b.Count, "meter_coef"}, {ap, &b.Answer, "answer_profile"}, {pr, &b.Perf, "perf_range"}} {
		if len(x.raw) > 0 {
			if err := json.Unmarshal(x.raw, x.dst); err != nil {
				return fmt.Errorf("%s: %w", x.n, err)
			}
		}
	}
	return nil
}

// ---- 平台自行计数（V4 的第三方参照） ----

// EstimateTokens 是本模块的粗略计数：ASCII 约 4 字符 1 token，其余字符约 1.5 字符 1 token。
// 只用于发出前的预算预估与长上下文填充量（不参与任何判定）；判定一律用 countProbeIn / countOut（与网关同一个计数器）。
// 网关的正式计数（tokenizer / ratio）属于 gateway；它导出后改为调用它（README「跨模块需求」）。
func EstimateTokens(s string) int64 {
	var ascii, other int64
	for _, r := range s {
		switch {
		case r < 128:
			ascii++
		case unicode.IsSpace(r):
			ascii++
		default:
			other++
		}
	}
	n := (ascii+3)/4 + (other*2+2)/3
	if n < 1 && s != "" {
		n = 1
	}
	return n
}
