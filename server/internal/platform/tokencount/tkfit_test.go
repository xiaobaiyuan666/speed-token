package tokencount

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/tokenizer"
)

func tkCount(t *testing.T, name string, texts ...string) int64 {
	t.Helper()
	tk, err := tokenizer.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, s := range texts {
		c, err := tk.Count(s)
		if err != nil {
			t.Fatal(err)
		}
		n += int64(c)
	}
	return n
}

var tkTexts = [][]string{
	{"人工智能正在改变我们的工作方式。请只回复 OK。"},
	{"The committee reviewed the quarterly logistics report and noted steady improvement in delivery times."},
	{"def merge(a, b):\n    out = {}\n    return out\n# reply OK"},
	{"Сегодня утром в городе шёл сильный снег. Ответьте только OK."},
	{"Q1 2025: 1,284,507; Q2: 1,391,226; total 5,595,985 (+8.7%). reply OK"},
	{"東京の天気は午後から雨になる予報です。「OK」とだけ返信してください。"},
	{"🎉🎂🎁 ✨🌟⭐ 🚀🛰️🌍 ❤️💙💚 ➜ ⇄ ∑ ∞ ≈ ≠ — reply OK."},
}

// 按某个分词器 + 格式常数造官方计数。
func synth(t *testing.T, name string, pm, base int64, texts [][]string) []FitSample {
	var out []FitSample
	for i, ts := range texts {
		out = append(out, FitSample{Ref: string(rune('a' + i)), Texts: ts, Actual: tkCount(t, name, ts...) + pm*int64(len(ts)) + base})
	}
	return out
}

func TestFitTokenizerPicksRightOne(t *testing.T) {
	for _, name := range tokenizer.Names() {
		tf := FitTokenizer(synth(t, name, 4, 3, tkTexts), FitOptions{})
		if tf.Name != name || tf.ErrPPM != 0 || tf.PerMessageFitted {
			t.Fatalf("%s: %+v", name, tf)
		}
		info, _ := tokenizer.Lookup(name)
		if tf.PerMessage != info.Default || tf.PerMessage+tf.Base != 7 {
			t.Fatalf("%s: single-message samples put the difference into base: pm %d base %d", name, tf.PerMessage, tf.Base)
		}
	}
}

// 样本里消息条数不止一种时，每条消息开销能拟合出来。
func TestFitTokenizerPerMessageFitted(t *testing.T) {
	texts := append([][]string{}, tkTexts...)
	texts = append(texts, []string{"You are a helpful assistant.", "Say OK."}, []string{"系统提示：只用中文回答。", "你好", "再说一次"})
	tf := FitTokenizer(synth(t, tokenizer.O200kBase, 3, 5, texts), FitOptions{})
	if tf.Name != tokenizer.O200kBase || !tf.PerMessageFitted || tf.PerMessage != 3 || tf.Base != 5 || tf.ErrPPM != 0 {
		t.Fatalf("%+v", tf)
	}
}

// 都不合格（字符估算造的样本）→ 没选中；样本太少 → 不选。
func TestFitTokenizerNoneQualifies(t *testing.T) {
	var ss []FitSample
	for i, ts := range tkTexts {
		ss = append(ss, FitSample{Ref: string(rune('a' + i)), Texts: ts, Actual: int64(len(strings.Join(ts, ""))/4 + 1)})
	}
	tf := FitTokenizer(ss, FitOptions{})
	if tf.Active() || tf.Note == "" || len(tf.Candidates) != 3 {
		t.Fatalf("%+v", tf)
	}
	for _, c := range tf.Candidates {
		if c.OK || c.Note != "误差超容差" {
			t.Fatalf("candidate %+v", c)
		}
	}
	few := FitTokenizer(synth(t, tokenizer.DeepSeekV3, 1, 3, tkTexts[:2]), FitOptions{})
	if few.Active() || few.Candidates[2].Note != "样本不足" {
		t.Fatalf("few samples %+v", few)
	}
	// 单个离群样本（例如中转站那次多注入了东西）：留一误差暴露出来，不合格
	ss = synth(t, tokenizer.DeepSeekV3, 1, 3, tkTexts)
	ss[0].Actual += 30
	if tf := FitTokenizer(ss, FitOptions{}); tf.Active() {
		t.Fatalf("outlier must fail: %+v", tf)
	}
	// 不认识的候选记「不可用」
	if tf := FitTokenizer(ss, FitOptions{}, "nope"); tf.Active() || !strings.HasPrefix(tf.Candidates[0].Note, "不可用") {
		t.Fatalf("%+v", tf)
	}
}

// 只有英文的样本分不开 o200k / cl100k：不选（交叉校验只记录），说明里写明。
func TestFitTokenizerTieNote(t *testing.T) {
	var en [][]string
	for _, s := range []string{"The library extended its weekend hours.", "Fresh snow covered the mountain trail today.", "Engineers measured the bridge vibration at dawn.", "The report was reviewed by the team.",
		"The committee reviewed the report and noted steady improvement."} {
		en = append(en, []string{strings.TrimSpace(strings.Repeat(s+" ", 3))})
	}
	ss := synth(t, tokenizer.CL100kBase, 4, 3, en)
	for _, ts := range en {
		if tkCount(t, tokenizer.O200kBase, ts...) != tkCount(t, tokenizer.CL100kBase, ts...) {
			t.Fatalf("texts not tied: %q", ts)
		}
	}
	tf := FitTokenizer(ss, FitOptions{}, tokenizer.O200kBase, tokenizer.CL100kBase)
	if tf.Active() || !strings.Contains(tf.Note, "cl100k_base") || !strings.Contains(tf.Note, "分不开") {
		t.Fatalf("%+v", tf)
	}
	// 加一条中文样本就分得开
	en = append(en, []string{"人工智能正在改变我们的工作方式。许多公司开始使用大语言模型来处理客服、写作和数据分析等任务。"})
	tf = FitTokenizer(synth(t, tokenizer.CL100kBase, 4, 3, en), FitOptions{}, tokenizer.O200kBase, tokenizer.CL100kBase)
	if tf.Name != tokenizer.CL100kBase {
		t.Fatalf("with chinese sample: %+v", tf)
	}
}

func TestApplyTokenizerFit(t *testing.T) {
	c := Coef{Fit: &Fit{Status: FitOK}}
	ApplyTokenizerFit(&c, TokenizerFit{})
	if c.Fit.Status != FitDegraded || c.Fit.EstimateStatus != FitOK || c.Fit.Counter != "estimate" {
		t.Fatalf("%+v", c.Fit)
	}
	c = Coef{Fit: &Fit{Status: FitInsufficient}}
	ApplyTokenizerFit(&c, TokenizerFit{})
	if c.Fit.Status != FitInsufficient {
		t.Fatalf("%+v", c.Fit)
	}
	c = Coef{Fit: &Fit{Status: FitDegraded}}
	ApplyTokenizerFit(&c, TokenizerFit{Name: tokenizer.O200kBase, PerMessage: 4, Base: 3})
	if c.Fit.Status != FitOK || c.Fit.Counter != "tokenizer:o200k_base" || c.Fit.EstimateStatus != FitDegraded || !c.Tokenizer.Active() {
		t.Fatalf("%+v", c.Fit)
	}
}

func tkCoef(name string) Coef {
	return Coef{Fit: &Fit{Status: FitOK}, Tokenizer: &TokenizerFit{Name: name, PerMessage: 4, Base: 3}}
}

// 分词器模式的计数器：输入 = 文本 token + 每条消息 4 + 每请求 3；输出不加格式开销；流式逐片喂入与整段一次相同。
func TestCounterTokenizerMode(t *testing.T) {
	c := tkCoef(tokenizer.O200kBase)
	in := CountMessages(c, "你好，世界", "Hello world")
	want := tkCount(t, tokenizer.O200kBase, "你好，世界") + tkCount(t, tokenizer.O200kBase, "Hello world") + 2*4 + 3
	if in.Tokens() != want || !in.Calibrated(0) || in.UncalibratedPPM() != 0 || in.Mode() != "tokenizer:o200k_base" {
		t.Fatalf("in %d want %d", in.Tokens(), want)
	}
	long := strings.Repeat("流式输出逐片累加，tokens arrive in small deltas 12345 ", 2000) // 超过 tkFlush，走增量
	whole := NewCounter(c)
	whole.Add(long)
	stream := NewCounter(c)
	for _, part := range splitEvery(long, 7) {
		stream.Add(part)
	}
	if whole.Tokens() != tkCount(t, tokenizer.O200kBase, long) || stream.Tokens() != whole.Tokens() {
		t.Fatalf("stream %d whole %d", stream.Tokens(), whole.Tokens())
	}
	if len(stream.tkBuf) > tkFlush+64 {
		t.Fatalf("stream buffer grew to %d", len(stream.tkBuf))
	}
	// Break：两段分开切
	b := NewCounter(c)
	b.Add("foo")
	b.Break()
	b.Add("bar")
	if b.Tokens() != tkCount(t, tokenizer.O200kBase, "foo")+tkCount(t, tokenizer.O200kBase, "bar") {
		t.Fatal("break")
	}
	// 工具等固定开销照常加
	o := NewCounter(c)
	o.AddOverhead(100)
	o.Add("hi")
	if o.Tokens() != 100+tkCount(t, tokenizer.O200kBase, "hi") {
		t.Fatal("overhead")
	}
}

func splitEvery(s string, n int) []string {
	rs := []rune(s)
	var out []string
	for i := 0; i < len(rs); i += n {
		out = append(out, string(rs[i:min(len(rs), i+n)]))
	}
	return out
}

// 选中的分词器加载不了（名字不认识、词表损坏）：退回字符估算、不判罚。
func TestCounterTokenizerUnavailable(t *testing.T) {
	c := tkCoef("nope")
	cnt := CountMessages(c, "hello world")
	if cnt.Calibrated(0) || cnt.Mode() != "estimate" || cnt.Tokens() <= 0 {
		t.Fatalf("calibrated %v mode %s tokens %d", cnt.Calibrated(0), cnt.Mode(), cnt.Tokens())
	}
	// 没选中分词器（Name 空）：照字符估算的拟合结论
	none := Coef{Fit: &Fit{Status: FitDegraded}, Tokenizer: &TokenizerFit{}}
	if CountMessages(none, "x").Calibrated(0) {
		t.Fatal("degraded estimate must be record-only")
	}
}

// tkFail：计数中途出错时已数的 token 与缓冲文本都并入字符估算，不丢计数。
func TestCounterTokenizerFailFallsBack(t *testing.T) {
	c := tkCoef(tokenizer.O200kBase)
	cnt := NewCounter(c)
	cnt.AddBase()
	cnt.Message()
	cnt.Add("hello world")
	cnt.Break()
	before := cnt.tkN
	cnt.Add("more text")
	cnt.tkFail()
	if cnt.Calibrated(0) || cnt.Mode() != "estimate" || cnt.Tokens() < before+1 {
		t.Fatalf("after fail: %d (before %d)", cnt.Tokens(), before)
	}
}

func BenchmarkCounterInput10k(b *testing.B) {
	text := strings.Repeat("Engineers measured the bridge vibration at dawn, noon and dusk to compare thermal expansion effects. ", 500)
	for _, c := range []struct {
		name string
		coef Coef
	}{{"estimate", Coef{}}, {"o200k_base", tkCoef(tokenizer.O200kBase)}, {"deepseek_v3", tkCoef(tokenizer.DeepSeekV3)}} {
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			for i := 0; i < b.N; i++ {
				_ = CountMessages(c.coef, text).Tokens()
			}
		})
	}
}

// 流式输出是一整段很长的连续汉字（预切分只有一段，稳定部分为 0）：不会每片都重数整段（耗时近线性），结果仍与整段相同。
func TestCounterTokenizerLongSingleRun(t *testing.T) {
	c := Coef{Fit: &Fit{Status: FitOK}, Tokenizer: &TokenizerFit{Name: tokenizer.DeepSeekV3, PerMessage: 1, Base: 3}}
	run := strings.Repeat("汉字连续输出没有标点", 30_000) // 900KB 单段
	cnt := NewCounter(c)
	start := time.Now()
	for _, part := range splitEvery(run, 20) {
		cnt.Add(part)
	}
	got := cnt.Tokens()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %v", d)
	}
	if got != tkCount(t, tokenizer.DeepSeekV3, run) {
		t.Fatalf("got %d", got)
	}
}
