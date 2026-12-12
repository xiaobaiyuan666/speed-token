package tokencount

import (
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"
	"unicode"
)

// legacyTokens 是拆分分量之前（2026-11-12 之前 gateway/counter.go）的计数算法，用来确认没有拟合信息时计数逐字不变。
func legacyTokens(s string, c Coef) int64 {
	var cjk, words, digits, symbols int64
	state, run := 0, 0
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			state, run = 0, 0
		case isCJK(r):
			cjk++
			state, run = 0, 0
		case unicode.IsDigit(r):
			if state != 2 {
				state, run = 2, 0
			}
			if run%3 == 0 {
				digits++
			}
			run++
		case unicode.IsLetter(r) || r == '\'' && state == 1:
			if state != 1 {
				words++
				state = 1
			}
			run = 0
		default:
			symbols++
			state, run = 0, 0
		}
	}
	d := c.WithDefaults()
	v := float64(cjk)*d.CJK + float64(words)*d.Word + float64(digits)*d.Digit + float64(symbols)*d.Symbol
	return int64(math.Round(v))
}

var corpus = []string{
	"The quick brown fox jumps over the lazy dog, isn't it?",
	"你好，世界！今天天气很好。「引号」和（括号）。",
	"日本語のテキスト、カタカナ、한국어 텍스트",
	"Привет мир, как дела? Ελληνικά κείμενα. النص العربي",
	"def f(x):\n    return {'a': [1, 2, 3]} # 注释",
	"🎉🚀 ∑∞≈ ➜ — emoji and symbols ✓",
	"3141592653589793 1,234,567.89 ２０２６年",
}

func TestLegacyEquivalentWithoutFit(t *testing.T) {
	for _, c := range []Coef{{}, {CJK: 1.1, Word: 0.9, Digit: 1.2, Symbol: 0.7}} {
		for _, s := range corpus {
			cnt := NewCounter(c)
			cnt.Add(s)
			if got, want := cnt.Tokens(), legacyTokens(s, c); got != want {
				t.Errorf("%q coef %+v: got %d legacy %d", s, c, got, want)
			}
			if cnt.Calibrated(100_000) {
				t.Errorf("no fit info: character estimate must be record-only (00 D29)")
			}
		}
	}
}

func TestStreamingSplitStable(t *testing.T) {
	s := "Hello мир 中文 12345678 world🎉 ok"
	whole := NewCounter(Coef{Other: 0.4, USymbol: 2})
	whole.Add(s)
	split := NewCounter(Coef{Other: 0.4, USymbol: 2})
	rs := []rune(s)
	for i := 0; i < len(rs); i += 3 {
		split.Add(string(rs[i:min(i+3, len(rs))]))
	}
	if whole.Tokens() != split.Tokens() || whole.X() != split.X() {
		t.Fatalf("split %v != whole %v", split.X(), whole.X())
	}
}

// truth 模拟一个真实分词器：每类内容的 token 率与平台默认值都不同，加 ±1% 噪声（每个分量只有两三条样本，噪声再大留一法会合理地放弃个别分量）。
type truth struct {
	cjk, word, other, digit, sym, usym, base, perMsg float64
}

func (tr truth) count(rng *rand.Rand, text string) int64 {
	c := NewCounter(Coef{})
	c.Add(text)
	x := c.X()
	v := tr.base + tr.perMsg + x[0]*tr.cjk + x[1]*tr.word + x[2]*tr.other + x[3]*tr.digit + x[4]*tr.sym + x[5]*tr.usym
	if rng != nil {
		v *= 1 + (rng.Float64()-0.5)*0.02
	}
	return int64(math.Round(v))
}

var calib = map[string]string{
	"zh-1":    "人工智能正在改变我们的工作方式。许多公司开始使用大语言模型来处理客服、写作和数据分析等任务，但也需要关注数据安全和成本控制。",
	"zh-2":    "春天来了，公园里的桃花和樱花都开了。周末的时候，很多家庭带着孩子去散步、放风筝，湖边还有人在钓鱼和拍照，到处都是热闹的笑声。",
	"ja-1":    "東京の天気は午後から雨になる予報です。傘を持って出かけたほうがいいでしょう。駅の近くのカフェで友達と会う約束があります。",
	"en-1":    strings.Repeat("The committee reviewed the quarterly logistics report and noted steady improvement in delivery times. ", 4),
	"en-2":    strings.Repeat("A gardener plants tomatoes, basil and peppers along the southern fence where the sun is strongest. ", 6),
	"en-3":    strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 8),
	"code-1":  "def merge(a, b):\n    out = {}\n    for k, v in a.items():\n        out[k] = v\n    for k, v in b.items():\n        out[k] = out.get(k, 0) + v\n    return out",
	"code-2":  "const sum = (xs) => xs.reduce((a, b) => a + b, 0);\nif (sum([a, b]) !== total) { throw new Error(\"mismatch: \" + a + \"/\" + b); }",
	"ru-1":    "Сегодня утром в городе шёл сильный снег, поэтому многие жители решили остаться дома и работать удалённо.",
	"ru-2":    "Библиотека будет открыта до позднего вечера во время экзаменов, чтобы студенты могли спокойно готовиться.",
	"num-1":   "1284507 1391226 1402918 1517334 5595985 4871002 9938271 1029384 5647382",
	"num-2":   "3141592653589793238462643383279502884197169399375105820974944592",
	"emoji-1": "🎉🎂🎁 ✨🌟⭐ 🚀🛰🌍 💙💚 ➜ ⇄ ∑ ∞ ≈ ≠ ± × ÷",
	"emoji-2": "⌘ ⌥ ⇧ ⏎ ⌫ ⎋ ☀ ☁ ☂ ☃ ★ ☆ ♠ ♣ ♥ ♦ ✓ ✗ ✦ ✧",
}

func samplesFor(tr truth, rng *rand.Rand, refs ...string) []FitSample {
	var out []FitSample
	for _, r := range refs {
		out = append(out, FitSample{Ref: r, Texts: []string{calib[r]}, Actual: tr.count(rng, calib[r])})
	}
	return out
}

func allRefs() []string {
	var r []string
	for k := range calib {
		r = append(r, k)
	}
	sort.Strings(r) // 固定顺序：噪声按顺序取随机数，结果才可复现
	return r
}

func TestFitRecoversCoefficients(t *testing.T) {
	tr := truth{cjk: 1.15, word: 1.05, other: 0.45, digit: 1.4, sym: 0.6, usym: 2.2, base: 6, perMsg: 4}
	rng := rand.New(rand.NewPCG(1, 2))
	c, f := FitCoef(samplesFor(tr, rng, allRefs()...), Coef{}, FitOptions{})
	if f.Status != FitOK {
		t.Fatalf("status %s err %d fit %+v", f.Status, f.ErrPPM, f)
	}
	for name, pair := range map[string][2]float64{"cjk": {c.CJK, tr.cjk}, "word": {c.Word, tr.word}, "other": {c.Other, tr.other},
		"digit": {c.Digit, tr.digit}, "usymbol": {c.USymbol, tr.usym}} {
		if !f.Has(name) || math.Abs(pair[0]-pair[1])/pair[1] > 0.1 {
			t.Errorf("%s fitted=%v got %.3f want %.3f (fit %+v)", name, f.Has(name), pair[0], pair[1], f)
		}
	}
	if c.CJKPunct != c.CJK {
		t.Errorf("cjk_punct %v should follow cjk %v", c.CJKPunct, c.CJK)
	}
	// 拟合后的计数器：中文、代码、俄文都在覆盖范围内（没校准占比 ≤ 上限）；字符估算一律不判罚（Calibrated 为 false）
	for _, text := range []string{"我们明天下午三点在会议室讨论项目进度，请大家提前准备好材料。", calib["code-1"], calib["ru-2"]} {
		cnt := NewCounter(c)
		cnt.Add(text)
		if cnt.UncalibratedPPM() > f.ShareLimitPPM || cnt.Calibrated(0) {
			t.Errorf("%q: uncal %d ppm calibrated %v", text, cnt.UncalibratedPPM(), cnt.Calibrated(0))
		}
		want := float64(tr.count(nil, text)) - tr.base - tr.perMsg
		got := float64(cnt.Tokens())
		if math.Abs(got-want)/want > 0.12 {
			t.Errorf("%q tokens %v want ≈ %v", text, got, want)
		}
	}
}

func TestFitInsufficientAndDegraded(t *testing.T) {
	tr := truth{cjk: 1, word: 1.1, other: 0.5, digit: 1, sym: 0.7, usym: 2, base: 5, perMsg: 4}
	_, f := FitCoef(samplesFor(tr, nil, "en-1", "en-2", "zh-1"), Coef{}, FitOptions{})
	if f.Status != FitInsufficient || len(f.Fitted) != 0 {
		t.Fatalf("3 samples: %+v", f)
	}
	c := NewCounter(Coef{Fit: &f})
	c.Add("hello")
	if c.Calibrated(0) {
		t.Fatal("insufficient fit must not be used for verdicts")
	}
	// 实际值与内容没有稳定关系（±40% 随机）：判 degraded
	rng := rand.New(rand.NewPCG(7, 7))
	var ss []FitSample
	for _, s := range samplesFor(tr, nil, allRefs()...) {
		s.Actual = int64(float64(s.Actual) * (0.6 + 0.8*rng.Float64()))
		ss = append(ss, s)
	}
	_, f = FitCoef(ss, Coef{}, FitOptions{})
	if f.Status == FitOK {
		t.Fatalf("noisy samples must not pass: %s err %d", f.Status, f.ErrPPM)
	}
	c = NewCounter(Coef{Fit: &f})
	c.Add(calib["en-1"])
	if c.Calibrated(0) {
		t.Fatal("degraded fit must not be used for verdicts")
	}
}

// 某一类内容拟合不好（这里让俄文和希腊文的 token 率差三倍、却都算 other）时，只去掉这一类，别的照常校准。
func TestFitDropsInconsistentComponent(t *testing.T) {
	tr := truth{cjk: 1.1, word: 1.0, other: 0.4, digit: 1.3, sym: 0.6, usym: 2, base: 5, perMsg: 4}
	ss := samplesFor(tr, nil, allRefs()...)
	el := "Η βιβλιοθήκη της πόλης θα παραμείνει ανοιχτή μέχρι αργά το βράδυ κατά τη διάρκεια των εξετάσεων."
	cnt := NewCounter(Coef{})
	cnt.Add(el)
	x := cnt.X()
	ss = append(ss, FitSample{Ref: "el-1", Texts: []string{el}, Actual: int64(5 + 4 + x[2]*1.2 + x[4]*0.6)})
	c, f := FitCoef(ss, Coef{}, FitOptions{})
	if f.Status != FitOK || f.Has(CompOther) || f.Dropped[CompOther] != "high_error" || !f.Has(CompCJK) || !f.Has(CompWord) {
		t.Fatalf("fit %+v", f)
	}
	ru := NewCounter(c)
	ru.Add(calib["ru-1"])
	if ru.Calibrated(0) {
		t.Fatal("cyrillic text must be record-only after other was dropped")
	}
}

// 2026-11-12 开发库 relay-provisional 基线（gpt-6-luna 的 8 个样本，只有英文段落成规模）：
// word 与截距能拟合、误差在 5% 内；中文、代码没有样本，按占比降级为只记录（实测 GPT 中文少数约 16% 导致的误报不再发生）。
func TestRelayProvisionalLunaBaseline(t *testing.T) {
	texts := map[string]string{
		"tk-rare-1":   "Ⅻ ∮ ⌘ ✓ ẞ ǅ ꙮ 𝔘𝔫𝔦𝔠𝔬𝔡𝔢 — please reply OK.",
		"tk-digits-1": "3141592653589793238462643383279502884197169399375105820974944592 reply OK",
		"tk-multi-1":  "日本語のテキスト، النص العربي، 한국어 텍스트, Ελληνικά — reply OK.",
		"mt-1":        strings.Repeat("The committee reviewed the quarterly logistics report and noted steady improvement in delivery times. ", 4) + "Reply with the single word OK.",
		"mt-2":        strings.Repeat("A gardener plants tomatoes, basil and peppers along the southern fence where the sun is strongest. ", 6) + "Reply with the single word OK.",
		"mt-3":        strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 8) + "Reply with the single word OK.",
		"mt-4":        strings.Repeat("The library extended its weekend hours so that students could prepare for the final examinations. ", 5) + "Reply with the single word OK.",
		"mt-5":        strings.Repeat("Fresh snow covered the mountain trail, and the rangers closed the upper section for safety reasons. ", 7) + "Reply with the single word OK.",
	}
	luna := map[string]int64{"mt-1": 68, "mt-2": 116, "mt-3": 145, "mt-4": 88, "mt-5": 141, "tk-rare-1": 45, "tk-multi-1": 23, "tk-digits-1": 25}
	var ss []FitSample
	for r, v := range luna {
		ss = append(ss, FitSample{Ref: r, Texts: []string{texts[r]}, Actual: v})
	}
	c, f := FitCoef(ss, Coef{}, FitOptions{})
	if f.Status != FitOK || !f.Has(CompWord) || f.Has(CompCJK) || f.ErrPPM > 50_000 || f.Evaluated != 5 {
		t.Fatalf("fit %+v", f)
	}
	en := NewCounter(c)
	en.Message()
	en.Add("Please summarize the following meeting notes in three short bullet points, focusing on decisions and owners.")
	if en.UncalibratedPPM() > f.ShareLimitPPM || en.Calibrated(0) {
		t.Fatalf("english prose: in coverage (uncal %d) but estimate never judges (D28)", en.UncalibratedPPM())
	}
	zh := NewCounter(c)
	zh.Message()
	zh.Add("请把下面的会议纪要整理成三条要点，重点写清楚决定和负责人。")
	if zh.Calibrated(0) {
		t.Fatal("chinese has no calibration samples: must be record-only")
	}
	code := NewCounter(c)
	code.Add(calib["code-2"])
	if code.Calibrated(0) {
		t.Fatal("symbol-heavy code is beyond the covered punctuation share")
	}
}

// 同一批样本：deepseek-chat 的 relay-provisional 基线也能拟合；e2e 假上游（按 JSON 字符数 / 4 计）不是 BPE，拟合不进 5%，判 degraded。
func TestOtherDevBaselines(t *testing.T) {
	texts := map[string]string{
		"tk-rare-1":   "Ⅻ ∮ ⌘ ✓ ẞ ǅ ꙮ 𝔘𝔫𝔦𝔠𝔬𝔡𝔢 — please reply OK.",
		"tk-digits-1": "3141592653589793238462643383279502884197169399375105820974944592 reply OK",
		"tk-multi-1":  "日本語のテキスト، النص العربي، 한국어 텍스트, Ελληνικά — reply OK.",
		"mt-1":        strings.Repeat("The committee reviewed the quarterly logistics report and noted steady improvement in delivery times. ", 4) + "Reply with the single word OK.",
		"mt-2":        strings.Repeat("A gardener plants tomatoes, basil and peppers along the southern fence where the sun is strongest. ", 6) + "Reply with the single word OK.",
		"mt-3":        strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 8) + "Reply with the single word OK.",
		"mt-4":        strings.Repeat("The library extended its weekend hours so that students could prepare for the final examinations. ", 5) + "Reply with the single word OK.",
		"mt-5":        strings.Repeat("Fresh snow covered the mountain trail, and the rangers closed the upper section for safety reasons. ", 7) + "Reply with the single word OK.",
	}
	for name, tc := range map[string]struct {
		in   map[string]int64
		want string
	}{
		"deepseek-chat": {map[string]int64{"mt-1": 71, "mt-2": 119, "mt-3": 148, "mt-4": 91, "mt-5": 144, "tk-rare-1": 46, "tk-multi-1": 27, "tk-digits-1": 28}, FitOK},
		"e2e-mock":      {map[string]int64{"mt-1": 111, "mt-2": 157, "mt-3": 211, "mt-4": 131, "mt-5": 184, "tk-rare-1": 11, "tk-multi-1": 14, "tk-digits-1": 19}, FitDegraded},
	} {
		var ss []FitSample
		for r, v := range tc.in {
			ss = append(ss, FitSample{Ref: r, Texts: []string{texts[r]}, Actual: v})
		}
		if _, f := FitCoef(ss, Coef{}, FitOptions{}); f.Status != tc.want {
			t.Errorf("%s: status %s err %d", name, f.Status, f.ErrPPM)
		}
	}
}

// （审查发现），字符估算一律只记录——等拟合、拟合出错、空状态、degraded、升级前的 ok，
// 以及完全没有拟合信息（模型没有基线）。等拟合但旧版本已选中分词器（重新拟合保留 tokenizer 键）照用分词器判。
func TestCalibratedMatrixD28(t *testing.T) {
	for _, st := range []string{FitPending, FitError, "", FitDegraded, FitInsufficient, FitOK} {
		c := NewCounter(Coef{Fit: &Fit{Status: st}})
		c.Add("中文内容")
		if c.Calibrated(0) {
			t.Errorf("estimate with fit status %q must be record-only", st)
		}
	}
	for _, c := range []Coef{{}, {CJK: 1.1, Word: 0.9, Base: 3, PerMessage: 4}} {
		cnt := CountMessages(c, "hello world", "中文内容")
		if cnt.Calibrated(0) {
			t.Errorf("no fit info at all (coef %+v): character estimate must be record-only (00 D29)", c)
		}
	}
	tk := &TokenizerFit{Name: "o200k_base", PerMessage: 4, Base: 3}
	c := NewCounter(Coef{Fit: &Fit{Status: FitPending}, Tokenizer: tk})
	c.Add("中文内容")
	if !c.Calibrated(0) || c.Mode() != "tokenizer:o200k_base" {
		t.Error("pending refit keeps the previously selected tokenizer")
	}
	// 选中分词器但没选中（name 为空）的 tokenizer 块：字符估算、只记录
	c = NewCounter(Coef{Fit: &Fit{Status: FitDegraded}, Tokenizer: &TokenizerFit{}})
	if c.Calibrated(0) {
		t.Error("unselected tokenizer must be record-only")
	}
}

// 输入超过 LimitBytes：已数的部分保留（文本 + 格式常数），其余字符估算，整个计数器只记录。
func TestLimitBytes(t *testing.T) {
	tk := &TokenizerFit{Name: "o200k_base", PerMessage: 4, Base: 3}
	c := NewCounter(Coef{Fit: &Fit{Status: FitOK}, Tokenizer: tk})
	c.LimitBytes(100)
	c.AddBase()
	c.Message()
	c.Add("hello world")
	if !c.Calibrated(0) || c.Tokens() != 2+4+3 {
		t.Fatalf("under cap: %d calibrated %v", c.Tokens(), c.Calibrated(0))
	}
	c.Message()
	c.Add(strings.Repeat("hello ", 50))
	if c.Calibrated(0) || c.Mode() != "estimate" || c.Tokens() < 2+4+3+4+50 {
		t.Fatalf("over cap: %d calibrated %v mode %s", c.Tokens(), c.Calibrated(0), c.Mode())
	}
}

// 截距 Base 没拟合时：输出侧计数（不加 Base）不把截距算进没校准占比；输入侧（加了 Base）照算（审查：口径不一致误判短输出）。
func TestUnfittedBaseOnlyCountsWhenAdded(t *testing.T) {
	fit := &Fit{Status: FitOK, Fitted: []string{"cjk", "cjk_punct", "word", "other", "digit", "symbol", "usymbol"},
		Unfitted: []string{CompBase}, Covered: map[string]int64{CompBase: 30_000}, ShareLimitPPM: 100_000}
	c := Coef{CJK: 0.8, Word: 1.3, Digit: 1, Symbol: 1, PerMessage: 4, Base: 3, Fit: fit}
	out := NewCounter(c)
	out.Add("The answer is forty two, thanks.")
	if out.UncalibratedPPM() != 0 || out.Calibrated(0) {
		t.Fatalf("output counter without base: uncal=%d", out.UncalibratedPPM())
	}
	in := NewCounter(c)
	in.AddBase()
	in.Add("Hi there.")
	if in.UncalibratedPPM() == 0 {
		t.Fatal("input counter with unfitted base should count base share")
	}
}
