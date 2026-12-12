package verification

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/tokencount"
)

// 18 条内置分词回归样本。
//   - gpt-6-luna：中转站上报 − (最短请求上报 4393 − 官方 14)，14 = OpenAI chat 单条消息模板 7 + 「Reply with the single word OK.」7（o200k_base）；
//   - deepseek-chat（中转站不注入附加提示词）：上报原值。
//
// 结论：字符类别估算拟合不进 5% 容差，三个模型都判 degraded，交叉校验整体只记录。中文、其他文字的字符—token 比随用词变化
// （同样长的两段中文 GPT 计 49 与 67），一个系数解释不了；去掉专测分词器身份的样本后只有英文（word + base）能「拟合进容差」，
// 但这个结论来自 5 段重复句式的英文，样本外的英文技术文本误差 8%，拿它判罚会冤枉卖家。拟合出的系数仍比默认系数接近官方计数
// （样本外误差约减为三分之一），所以计数照常用拟合系数，只是不拿它判罚。
var retestLuna = map[string]int64{"tk-rare-1": 51, "tk-digits-1": 31, "tk-multi-1": 29, "mt-1": 74, "mt-2": 122, "mt-3": 151, "mt-4": 94, "mt-5": 147,
	"tk-zh-1": 49, "tk-zh-2": 67, "tk-ja-1": 58, "tk-code-1": 64, "tk-code-2": 62, "tk-ru-1": 35, "tk-el-1": 47, "tk-ar-1": 41, "tk-emoji-1": 50, "tk-num-1": 75}

var retestDeepSeek = map[string]int64{"tk-rare-1": 46, "tk-digits-1": 28, "tk-multi-1": 27, "mt-1": 71, "mt-2": 119, "mt-3": 148, "mt-4": 91, "mt-5": 144,
	"tk-zh-1": 40, "tk-zh-2": 45, "tk-ja-1": 55, "tk-code-1": 61, "tk-code-2": 63, "tk-ru-1": 39, "tk-el-1": 56, "tk-ar-1": 44, "tk-emoji-1": 45, "tk-num-1": 72}

// 样本外：贴近真实请求的中短文本，DeepSeek 官方计数（中转站直采，与 verify/real_retest.py REALISTIC 逐字相同）。
var retestDSRealistic = []struct {
	text string
	want int64
}{
	{"国家统计局今天发布的数据显示，今年前三季度全国规模以上工业增加值同比增长百分之五点八，其中高技术制造业增长明显快于整体水平。分行业看，电子设备、汽车和电气机械等行业保持较快增长，原材料行业增速有所回落。专家表示，随着一系列稳增长政策持续发力，四季度经济有望继续保持平稳运行，但外部环境的不确定性仍然较大，需要进一步扩大国内需求，稳定市场预期。", 93},
	{"我最近在学做饭，想请你帮我规划一周的晚餐菜单。我不吃辣，家里有两个小孩，希望每顿饭有荤有素，准备时间最好不超过四十分钟。另外周三晚上我要加班，那天能不能安排一个提前做好、回家热一下就能吃的菜？谢谢！", 64},
	{"在分布式系统中，幂等性是指同一个操作执行一次和执行多次的效果相同。常见的实现方式包括：为每个请求分配唯一的请求编号，服务端在处理前先检查该编号是否已经处理过；使用数据库的唯一约束防止重复写入；对于状态机类的业务，只允许从特定状态迁移到下一个状态。", 71},
	{"The city council approved a new plan on Tuesday to expand the bike lane network by forty miles over the next three years. Supporters argued that safer streets would encourage more residents to cycle to work, while critics worried about the impact on parking and delivery trucks. The first phase will focus on the downtown area, where traffic accidents involving cyclists have risen sharply.", 74},
	{"To configure the retry policy, set max_attempts to the number of tries and use exponential backoff with jitter. Each failed request should be logged with its error code, latency, and the upstream host, so that operators can distinguish transient network errors from persistent configuration problems.", 61},
	{"import json\nfrom pathlib import Path\n\ndef load_config(path: str) -> dict:\n    p = Path(path)\n    if not p.exists():\n        raise FileNotFoundError(f\"config not found: {path}\")\n    with p.open(encoding=\"utf-8\") as f:\n        data = json.load(f)\n    return {k.lower(): v for k, v in data.items() if v is not None}\n", 91},
	{"{\"order_id\": \"A-20261113-0042\", \"items\": [{\"sku\": \"BK-1029\", \"qty\": 2, \"price\": 39.9}, {\"sku\": \"PN-77\", \"qty\": 1, \"price\": 5.5}], \"customer\": {\"name\": \"Li Wei\", \"city\": \"Hangzhou\"}, \"paid\": true}", 93},
	{"请帮我把下面这段 SQL 改成支持分页的版本：SELECT id, name, created_at FROM users WHERE status = 'active' ORDER BY created_at DESC; 每页 20 条，用 keyset 分页而不是 OFFSET。", 58},
}

// retestFit 走完整的基线拟合（先选真实分词器）。
func retestFit(t *testing.T, in map[string]int64, drop ...string) tokencount.Coef {
	t.Helper()
	samples := map[string]SampleCount{}
	for ref, v := range in {
		samples[ref] = SampleCount{In: v}
	}
	for _, r := range drop {
		delete(samples, r)
	}
	raw, err := fitBaselineCoef(nil, samples, nil, tokencount.FitOptions{}, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	var c tokencount.Coef
	if err := json.Unmarshal(raw, &c); err != nil || c.Fit == nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return c
}

// retestEstimate 只做字符估算拟合（升级前的口径），记录的结论用。
func retestEstimate(t *testing.T, in map[string]int64, drop ...string) tokencount.Coef {
	t.Helper()
	skip := map[string]bool{}
	for _, r := range drop {
		skip[r] = true
	}
	var fs []tokencount.FitSample
	for ref, v := range in {
		if skip[ref] {
			continue
		}
		texts, ok := sampleTexts(nil, ref)
		if !ok {
			t.Fatalf("no text for %s", ref)
		}
		fs = append(fs, tokencount.FitSample{Ref: ref, Texts: texts, Actual: v})
	}
	c, f := tokencount.FitCoef(fs, tokencount.Coef{}, tokencount.FitOptions{})
	c.Fit = &f
	return c
}

// 同一批真实样本，真实分词器一眼分得开——gpt-6-luna 选 o200k_base，deepseek-chat 选 deepseek_v3，18 个样本的残差全是同一个常数
// （OpenAI 单条消息模板 7 = 每条消息 4 + 每请求 3；DeepSeek 4 = 每条消息 1（<｜User｜>）+ 每请求 3），留一误差 0。别的候选误差 20%～100%。
func TestRetestRealSamplesPickTokenizer(t *testing.T) {
	for _, x := range []struct {
		model  string
		in     map[string]int64
		want   string
		pm, bs int64
	}{{"gpt-6-luna", retestLuna, "o200k_base", 4, 3}, {"deepseek-chat", retestDeepSeek, "deepseek_v3", 1, 3}} {
		c := retestFit(t, x.in)
		tf := c.Tokenizer
		if tf == nil || tf.Name != x.want || tf.PerMessage != x.pm || tf.Base != x.bs || tf.ErrPPM != 0 || tf.InSampleMaxPPM != 0 || tf.Evaluated != 18 || tf.PerMessageFitted {
			t.Fatalf("%s: tokenizer %+v", x.model, tf)
		}
		if c.Fit.Status != tokencount.FitOK || c.Fit.Counter != "tokenizer:"+x.want || c.Fit.EstimateStatus != tokencount.FitDegraded {
			t.Fatalf("%s: fit %+v", x.model, c.Fit)
		}
		for _, cand := range tf.Candidates {
			if cand.Name != x.want && (cand.OK || cand.ErrPPM < 150_000) {
				t.Errorf("%s: candidate %s should be far off: %+v", x.model, cand.Name, cand)
			}
			t.Logf("%s %-12s pm=%d base=%d loo_max=%.1f%% mean=%.1f%% ok=%v", x.model, cand.Name, cand.PerMessage, cand.Base, float64(cand.ErrPPM)/1e4, float64(cand.MeanErrPPM)/1e4, cand.OK)
		}
		// 计数与样本逐个相等，且判罚可用
		for _, r := range tf.Residuals {
			if r.Predicted != r.Actual {
				t.Errorf("%s %s: predicted %d actual %d", x.model, r.Ref, r.Predicted, r.Actual)
			}
		}
		n := tokencount.CountMessages(c, "请把下面的会议纪要整理成三条要点，重点写清楚决定和负责人。")
		if !n.Calibrated(0) || n.Mode() != "tokenizer:"+x.want {
			t.Fatalf("%s: tokenizer count must be calibrated (%s)", x.model, n.Mode())
		}
	}
}

// 样本外（Retest 里有官方计数的真实请求，不是校准样本）：选中的分词器 + 格式常数与官方计数逐个相等。
func TestRetestOutOfSampleExact(t *testing.T) {
	ds := retestFit(t, retestDeepSeek)
	for _, x := range retestDSRealistic {
		if got := tokencount.CountMessages(ds, x.text).Tokens(); got != x.want {
			t.Errorf("deepseek realistic %q: got %d want %d", x.text[:20], got, x.want)
		}
	}
	for _, x := range retestDSTruth() {
		if got := tokencount.CountMessages(ds, x.text).Tokens(); got != x.want {
			t.Errorf("deepseek %s: got %d want %d", x.name, got, x.want)
		}
	}
	gpt := retestFit(t, retestLuna)
	for _, x := range retestGPTTruth() {
		if got := tokencount.CountMessages(gpt, x.text).Tokens(); got != x.want {
			t.Errorf("gpt %s: got %d want %d", x.name, got, x.want)
		}
	}
}

type truthPoint struct {
	name, text string
	want       int64
}

// retestGPTTruth / retestDSTruth：Retest「baseline.eval_after」的样本外点（verify/real_retest.py truth_points）。
// GPT：luna 上一轮实测上报 − 附加量（4393 − 14）；DeepSeek：中转站不注入，上报即官方。
func retestGPTTruth() []truthPoint {
	return []truthPoint{{"zh_short", "请用一句话介绍你自己。", 15}, {"zh_mid_10k", retestMidZH(), 10407}}
}

func retestDSTruth() []truthPoint {
	return []truthPoint{{"zh_short", "请用一句话介绍你自己。", 10}, {"en_short", "Please introduce yourself in one sentence.", 11},
		{"en_long_39k", retestLongEN(), 39027}}
}

func retestMidZH() string {
	var b strings.Builder
	b.WriteString("以下是一份仓库巡检记录。\n")
	for i := 1; i < 400; i++ {
		fmt.Fprintf(&b, "第%d号货架：纸箱完好，温度 18 度，湿度 45%%，无异常。\n", i)
	}
	b.WriteString("\n请只回答：第 237 号货架的温度是多少度？")
	return b.String()
}

func retestLongEN() string {
	var b strings.Builder
	b.WriteString("Below is a warehouse inspection log.\n")
	for i := 1; i <= 1500; i++ {
		if i == 1237 {
			b.WriteString("Shelf 1237: boxes intact, temperature 23 C, humidity 51 percent, a forklift was parked nearby.\n")
			continue
		}
		fmt.Fprintf(&b, "Shelf %04d: boxes intact, temperature 18 C, humidity 45 percent, no anomaly found during the inspection.\n", i)
	}
	b.WriteString("\nWhat is the temperature of shelf 1237? Answer with the number only.")
	return b.String()
}

// 这些样本只校准字符估算，适用于未匹配到分词器时的估计与筛查。
func TestRetestRealSamplesDegrade(t *testing.T) {
	for name, in := range map[string]map[string]int64{"gpt-6-luna": retestLuna, "deepseek-chat": retestDeepSeek} {
		c := retestEstimate(t, in)
		f := c.Fit
		if f.Status != tokencount.FitDegraded || f.ErrPPM < 300_000 || f.Samples != 18 {
			t.Fatalf("%s: fit %+v", name, f)
		}
		worst := ""
		var worstErr int64
		for _, r := range f.Residuals {
			if r.LOOErrPPM != nil && *r.LOOErrPPM > worstErr {
				worst, worstErr = r.Ref, *r.LOOErrPPM
			}
		}
		if worst != "tk-rare-1" {
			t.Errorf("%s: worst sample %s", name, worst)
		}
		// degraded：任何请求都只记录，不拿它判虚报
		zh := tokencount.CountMessages(c, "请把下面的会议纪要整理成三条要点，重点写清楚决定和负责人。")
		en := tokencount.CountMessages(c, "Please summarize the following meeting notes in three short bullet points.")
		if zh.Calibrated(0) || en.Calibrated(0) {
			t.Fatalf("%s: degraded fit must be record-only", name)
		}
		// 去掉 4 条专测分词器身份的样本（生僻符号、数字串、多语混排、emoji）：逐个放弃分量能走通，中文、其他文字、ASCII 符号都因误差过大放弃，
		// 只剩 base + word（英文）判 ok。见 TestRetestEnglishOnlyFitIsOptimistic：这个「ok」在样本外并不成立。
		c2 := retestEstimate(t, in, "tk-rare-1", "tk-multi-1", "tk-emoji-1", "tk-digits-1")
		if c2.Fit.Status != tokencount.FitOK || c2.Fit.Has(tokencount.CompCJK) || !c2.Fit.Has(tokencount.CompWord) || c2.Fit.Dropped[tokencount.CompCJK] != "high_error" {
			t.Errorf("%s without fingerprint samples: %+v", name, c2.Fit)
		}
		t.Logf("%s: err %d ppm (without fingerprint samples %s %d ppm)", name, f.ErrPPM, c2.Fit.Status, c2.Fit.ErrPPM)
	}
}

// 拟合系数（即使 degraded）的样本外误差比默认系数小一半以上，但仍在 ±25% 量级：计数照常用拟合系数，判罚仍要真实分词器。
func TestRetestDeepSeekOutOfSample(t *testing.T) {
	fit := retestEstimate(t, retestDeepSeek)
	mean := func(c tokencount.Coef) (float64, float64) {
		sum, worst := 0.0, 0.0
		for _, x := range retestDSRealistic {
			got := tokencount.CountMessages(c, x.text).Tokens()
			e := math.Abs(float64(got-x.want)) / float64(x.want)
			sum += e
			worst = max(worst, e)
		}
		return sum / float64(len(retestDSRealistic)), worst
	}
	fm, fw := mean(fit)
	dm, dw := mean(tokencount.Coef{})
	t.Logf("fitted mean %.1f%% worst %.1f%%; default mean %.1f%% worst %.1f%%", fm*100, fw*100, dm*100, dw*100)
	if fm >= dm/2 || fm > 0.15 || fw > 0.25 || dm < 0.25 {
		t.Fatalf("fitted mean %.3f worst %.3f, default mean %.3f", fm, fw, dm)
	}
}

// 只靠英文段落样本判 ok 的拟合在样本外偏乐观：英文技术文本（带下划线标识符）误差约 8%，超过 5% 容差却被标「已校准」。
// 这是不放宽 degraded、不修「逐个放弃分量」路径的原因：修了会让英文请求重新参与判定，长请求上 8% 足以判成虚报。
// 字符估算一律只记录，这类拟合 ok 的估算也不再参与判定。
func TestRetestEnglishOnlyFitIsOptimistic(t *testing.T) {
	c := retestEstimate(t, retestDeepSeek, "tk-rare-1", "tk-multi-1", "tk-emoji-1", "tk-digits-1")
	if c.Fit.Status != tokencount.FitOK || c.Fit.ErrPPM > 50_000 {
		t.Fatalf("english-only fit %+v", c.Fit)
	}
	x := retestDSRealistic[4] // 英文技术文本，官方 61
	n := tokencount.CountMessages(c, x.text)
	e := math.Abs(float64(n.Tokens()-x.want)) / float64(x.want)
	// 审查修复后：字符估算即使拟合 ok 也只记录（Calibrated 为 false），这 8% 不会再拿去判罚
	if n.Calibrated(0) || e < 0.05 {
		t.Fatalf("calibrated %v err %.3f (tokens %d)", n.Calibrated(0), e, n.Tokens())
	}
	t.Logf("english-only fit LOO %d ppm, out-of-sample technical english err %.1f%% (calibrated=%v)", c.Fit.ErrPPM, e*100, n.Calibrated(0))
}
