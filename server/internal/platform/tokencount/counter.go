// Package tokencount 是平台自己的 token 计数。
//
// 网关转发的同时在内存里数输入和输出 token，请求结束只把数字写进 request_meters，不保留正文。
// 轻量估算按字符类别统计，再乘以模型系数。各类别（分量）如下。
//
//	cjk     汉字、假名、谚文，以及中日韩标点与全角符号（U+3000–303F、U+FE30–FE4F、U+FF00–FFEF）
//	word    拉丁字母词（连续的拉丁字母算一个词）
//	other   其他文字的字母（西里尔、希腊、阿拉伯、天城文……），按字符数
//	digit   数字，每 3 位一组
//	symbol  ASCII 标点与符号
//	usymbol 其余非 ASCII 符号（emoji、数学符号、组合附标……）
//
// 系数来自 verification_baselines.meter_coef（键 cjk、cjk_punct、word、other、digit、symbol、usymbol、per_message、base），
// 由验真基线里的分词样本自动拟合（fit.go）。没有拟合过的分量按旧口径计：中日韩标点与非 ASCII 符号按 symbol，
// 其他文字按「词」计（与拆分前的计数逐字相同）。图片、音频、文件等内容类型数不了，记 count_skipped。
package tokencount

import (
	"math"
	"unicode"

	"speedtoken/server/internal/platform/tokenizer"
)

// 分量名（fit.fitted / unfitted 里用的就是这些名字）。
const (
	CompCJK     = "cjk"
	CompWord    = "word"
	CompOther   = "other"
	CompDigit   = "digit"
	CompSymbol  = "symbol"
	CompUSymbol = "usymbol"
	CompBase    = "base" // 截距：每个请求的固定开销
)

// Comps 是参与拟合的分量（固定顺序）。
var Comps = [...]string{CompCJK, CompWord, CompOther, CompDigit, CompSymbol, CompUSymbol}

// NComp 是分量个数。
const NComp = len(Comps)

// Coef 是计数系数（每个字符类别折合多少 token）。0 表示没有校准，取默认值或旧口径。
type Coef struct {
	CJK        float64 `json:"cjk,omitempty"`         // 每个汉字 / 假名 / 谚文
	CJKPunct   float64 `json:"cjk_punct,omitempty"`   // 每个中日韩标点、全角符号；0 = 按 symbol（旧口径）
	Word       float64 `json:"word,omitempty"`        // 每个拉丁字母词
	Other      float64 `json:"other,omitempty"`       // 其他文字每个字母；0 = 按「词」计（旧口径）
	Digit      float64 `json:"digit,omitempty"`       // 每 3 位数字
	Symbol     float64 `json:"symbol,omitempty"`      // 每个 ASCII 标点或符号
	USymbol    float64 `json:"usymbol,omitempty"`     // 每个非 ASCII 符号；0 = 按 symbol（旧口径）
	PerMessage float64 `json:"per_message,omitempty"` // 每条消息的格式开销
	Base       float64 `json:"base,omitempty"`        // 每个请求的固定开销（拟合过时可以为 0 或负数）
	// 工具定义的隐藏开销：各家会把 tools 渲染成自己的系统提示（实测 DeepSeek 一个简单工具约多 140 token），
	// 平台按 JSON 文本数不出来。这两项没有校准（都为 0）时，带工具的请求记 count_skipped，不做交叉校验，
	// 以免把正常卖家误判为虚报（2026-11-12 真实上游联调发现）。
	ToolBase float64 `json:"tool_base,omitempty"` // 有工具时每个请求的固定开销
	PerTool  float64 `json:"per_tool,omitempty"`  // 每个工具定义的额外开销
	// Fit 是基线样本自动拟合的结果。nil 表示没有拟合信息（旧基线、没有基线）：照旧口径计数，只记录不判罚。
	Fit *Fit `json:"fit,omitempty"`
	// Tokenizer 是真实分词器的选择结果。选中时（Name 非空）计数用真实分词器 + 格式常数，上面的字符系数只在分词器不可用时兜底。
	Tokenizer *TokenizerFit `json:"tokenizer,omitempty"`
}

// DefaultCoef 是没有校准基线时的系数（按常见 BPE 分词器的经验值，示意）。
var DefaultCoef = Coef{CJK: 0.8, Word: 1.3, Digit: 1, Symbol: 1, PerMessage: 4, Base: 3}

// WithDefaults 补齐没有校准的系数。
func (c Coef) WithDefaults() Coef {
	d := DefaultCoef
	if c.CJK > 0 {
		d.CJK = c.CJK
	}
	if c.Word > 0 {
		d.Word = c.Word
	}
	if c.Digit > 0 {
		d.Digit = c.Digit
	}
	if c.Symbol > 0 {
		d.Symbol = c.Symbol
	}
	if c.PerMessage > 0 {
		d.PerMessage = c.PerMessage
	}
	if c.Base != 0 || c.Fit.Has(CompBase) {
		d.Base = c.Base
	}
	d.CJKPunct, d.Other, d.USymbol = max(0, c.CJKPunct), max(0, c.Other), max(0, c.USymbol) // 0 = 旧口径
	d.ToolBase, d.PerTool = c.ToolBase, c.PerTool                                           // 不给默认值：没有校准就视为数不准
	d.Fit, d.Tokenizer = c.Fit, c.Tokenizer
	return d
}

// Counter 是可以分片累加的计数器：Add 可以多次调用（流式输出逐片喂入），跨分片的词和数字不会重复计。
type Counter struct {
	coef     Coef
	cjk      int64
	cjkPunct int64
	words    int64
	oChars   int64 // 其他文字的字母数
	oWords   int64 // 其他文字的连续字母段数（旧口径按词计）
	digits   int64 // 数字组（每 3 位一组）
	symbols  int64 // ASCII 符号
	usymbols int64 // 非 ASCII 符号
	extra    float64
	state    int8 // 0 空白 1 拉丁词中 2 数字中 3 其他文字中
	run      int  // 当前数字串长度
	skipped  bool
	based    bool // 加过截距 Base（输入侧计数器才加；输出侧不加，UncalibratedPPM 不算截距占比）

	// 真实分词器模式：tk 非 nil。文本先进 tkBuf，攒够 tkFlush 字节或遇到 Break 时数掉（流式输出逐片喂入也只多占这么点内存）。
	tk    *tokenizer.Tokenizer
	tkBuf []byte
	tkN   int64 // 分词器数出的文本 token
	tkMsg int64 // 消息条数
	tkErr bool  // 分词器加载失败或计数出错：退回字符估算、不判罚
	tkAt  int   // 缓冲到多少字节再数稳定部分（0 = tkFlush）；稳定部分很少时（例如很长的一整段连续汉字）翻倍，避免反复重数同一段
	// tkFmt 是样本没覆盖的格式开销（不同角色比拟合的每条消息开销多出的部分、name 字段），按官方模板上界计（见 tokenizer.Info.RoleMax）
	tkFmt int64
	// tkCap > 0 时，真实分词器最多数这么多字节，超出后整个计数器改用字符估算、不判罚（LimitBytes；网关输入侧防大请求拖住 CPU）
	tkCap    int
	tkBytes  int
	tkCapped bool
	// unsure：内容里有样本没覆盖、格式开销说不准的部分（工具消息、历史工具调用）：分词器模式下也不判罚
	unsure bool
}

// MaxTokenizerBytes 是网关输入侧真实分词器最多数的字节数（约 11 万英文 token / 17 万汉字）。
// 实测（开发机单核，含 JSON 解析）：刚好 512KB 时普通英文 28～51ms、中文 19～31ms；最坏输入（整段空格、连续字母、长数字串、「<」）
// 90～170ms，累计分配 43～74MB（GC 回收的临时分配）。超过的请求整个改用字符估算、只记录。
const MaxTokenizerBytes = 512 << 10

// tkFlush 是分词器模式下缓冲多少字节就先数掉稳定部分。
const tkFlush = 16 << 10

// NewCounter 创建计数器。系数里选中了真实分词器（Tokenizer.Name）时用它计数；分词器加载失败退回字符估算并标记没校准。
func NewCounter(c Coef) *Counter {
	cnt := &Counter{coef: c.WithDefaults()}
	if c.Tokenizer.Active() {
		tk, err := tokenizer.Get(c.Tokenizer.Name)
		if err != nil {
			cnt.tkErr = true
		} else {
			cnt.tk = tk
		}
	}
	return cnt
}

// Mode 是计数方式：tokenizer:<名字> | estimate。
func (c *Counter) Mode() string {
	if c.tk != nil {
		return "tokenizer:" + c.tk.Name()
	}
	return "estimate"
}

// LimitBytes 设真实分词器最多数的字节数（≤ 0 不限）。超出后整个计数器改用字符估算，Calibrated 返回 false。
func (c *Counter) LimitBytes(n int) { c.tkCap = n }

func (c *Counter) tkAdd(s string) {
	if c.tkCap > 0 && c.tkBytes+len(s) > c.tkCap {
		c.tkDrain()
		if c.tk != nil {
			c.tkStop()
			c.tkCapped = true
		}
		c.Add(s)
		return
	}
	c.tkBytes += len(s)
	c.tkBuf = append(c.tkBuf, s...)
	if len(c.tkBuf) < max(c.tkAt, tkFlush) {
		return
	}
	n, cut, err := c.tk.CountStable(string(c.tkBuf))
	if err != nil {
		c.tkFail()
		return
	}
	c.tkN += int64(n)
	c.tkBuf = append(c.tkBuf[:0], c.tkBuf[cut:]...)
	c.tkAt = tkFlush
	if len(c.tkBuf) > tkFlush/2 {
		c.tkAt = 2 * len(c.tkBuf)
	}
}

// tkDrain 数掉缓冲里剩下的全部文本（一段文本结束）。
func (c *Counter) tkDrain() {
	if c.tk == nil || len(c.tkBuf) == 0 {
		return
	}
	n, err := c.tk.Count(string(c.tkBuf))
	if err != nil {
		c.tkFail()
		return
	}
	c.tkN += int64(n)
	c.tkBuf = c.tkBuf[:0]
}

// tkFail：计数出错（只在异常输入上出现）。缓冲里的文本改用字符估算，此后整个计数器按字符估算、不判罚。
func (c *Counter) tkFail() {
	c.tkStop()
	c.tkErr = true
}

// tkStop 从分词器模式切到字符估算：已数的部分（文本 token + 格式常数）记进固定开销，缓冲里没数的文本改用字符估算。
func (c *Counter) tkStop() {
	buf := string(c.tkBuf)
	tf := c.coef.Tokenizer
	c.tk, c.tkBuf = nil, nil
	c.extra += float64(c.tkN + c.tkMsg*tf.PerMessage + c.tkFmt)
	if c.based {
		c.extra += float64(tf.Base)
	}
	c.tkN, c.tkMsg, c.tkFmt = 0, 0, 0
	c.Add(buf)
}

// Coef 返回补齐默认值后的系数。
func (c *Counter) Coef() Coef { return c.coef }

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}

func isCJKPunct(r rune) bool {
	return (r >= 0x3000 && r <= 0x303F) || (r >= 0xFE30 && r <= 0xFE4F) || (r >= 0xFF00 && r <= 0xFFEF)
}

// Add 累加一段文本。
func (c *Counter) Add(s string) {
	if c.tk != nil {
		c.tkAdd(s)
		return
	}
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			c.state, c.run = 0, 0
		case isCJK(r):
			c.cjk++
			c.state, c.run = 0, 0
		case unicode.IsDigit(r):
			if c.state != 2 {
				c.state, c.run = 2, 0
			}
			if c.run%3 == 0 {
				c.digits++
			}
			c.run++
		case r == '\'' && c.state == 1:
			c.run = 0
		case unicode.IsLetter(r):
			if unicode.Is(unicode.Latin, r) {
				if c.state != 1 {
					c.words++
					c.state = 1
				}
			} else {
				c.oChars++
				if c.state != 3 {
					c.oWords++
					c.state = 3
				}
			}
			c.run = 0
		case isCJKPunct(r):
			c.cjkPunct++
			c.state, c.run = 0, 0
		case r < 0x80:
			c.symbols++
			c.state, c.run = 0, 0
		default:
			c.usymbols++
			c.state, c.run = 0, 0
		}
	}
}

// Break 结束当前词（两段文本之间不连写时调用，如两条消息之间）。分词器模式下两段分开切分。
func (c *Counter) Break() {
	c.state, c.run = 0, 0
	c.tkDrain()
}

// AddOverhead 加固定开销（token）。
func (c *Counter) AddOverhead(n float64) { c.extra += n }

// AddBase 加每个请求的截距 Base（输入侧计数用）。只有加过 Base 的计数器，UncalibratedPPM 才把没拟合的截距算进占比：
// 输出侧计数不含 Base，分子算它而分母不含它会把内容全部已拟合的短输出误判为没校准。
func (c *Counter) AddBase() {
	c.based = true
	if c.tk == nil {
		c.extra += c.coef.Base
	}
}

// Message 记一条 user 消息的格式开销（分词样本覆盖的角色）。
func (c *Counter) Message() { c.MessageRole("user") }

// MessageRole 记一条消息的格式开销。分词器模式下，样本没覆盖的角色按 max(拟合的每条消息开销, 官方模板上界) 计（审查发现：
// DeepSeek 历史 assistant 消息每条 2～3 个格式 token，按 user 的 1 个计会让多轮对话少算、诚实卖家被判虚报）；
// tool 角色的格式开销各家不公开，记 unsure（只记录）。字符估算模式不分角色。
func (c *Counter) MessageRole(role string) {
	c.Break()
	if c.tk == nil {
		c.extra += c.coef.PerMessage
		return
	}
	c.tkMsg++
	switch role {
	case "", "user":
	case "tool", "function":
		c.unsure = true
	default:
		if m, ok := c.tk.Info().RoleMax[role]; ok {
			c.tkFmt += max(0, m-c.coef.Tokenizer.PerMessage)
		}
	}
}

// Name 记消息的 name 字段的格式开销（OpenAI 每个 name 另加 1 个）；name 文本另行 Add。
func (c *Counter) Name() {
	if c.tk != nil {
		c.tkFmt += c.tk.Info().NameTokens
	}
}

// Unsure 标记有格式开销说不准的内容（例如历史工具调用：各家把它渲染成自己的隐藏格式）：分词器模式下这次计数只记录、不判罚。
func (c *Counter) Unsure() { c.unsure = true }

// Skip 标记有数不了的内容。
func (c *Counter) Skip() { c.skipped = true }

// Skipped 报告是否有内容没参与计数。
func (c *Counter) Skipped() bool { return c.skipped }

// X 是拟合用的分量取值（与 Comps 同序）：cjk 含中日韩标点，other 按字母数。
func (c *Counter) X() [NComp]float64 {
	return [NComp]float64{float64(c.cjk + c.cjkPunct), float64(c.words), float64(c.oChars), float64(c.digits), float64(c.symbols), float64(c.usymbols)}
}

// Contrib 是各分量按当前系数折合的 token 数（与 Comps 同序）。
func (c *Counter) Contrib() [NComp]float64 {
	k := c.coef
	punct := k.CJKPunct
	if punct <= 0 {
		punct = k.Symbol
	}
	other := float64(c.oWords) * k.Word
	if k.Other > 0 {
		other = float64(c.oChars) * k.Other
	}
	us := k.USymbol
	if us <= 0 {
		us = k.Symbol
	}
	return [NComp]float64{
		float64(c.cjk)*k.CJK + float64(c.cjkPunct)*punct,
		float64(c.words) * k.Word,
		other,
		float64(c.digits) * k.Digit,
		float64(c.symbols) * k.Symbol,
		float64(c.usymbols) * us,
	}
}

// Extra 是固定开销（Base、每条消息、工具）的合计。
func (c *Counter) Extra() float64 { return c.extra }

func (c *Counter) raw() float64 {
	v := c.extra
	for _, x := range c.Contrib() {
		v += x
	}
	return v
}

// Tokens 返回计数（分词器模式：文本 token + 每条消息开销 × 条数 + 每请求开销 + 工具等固定开销）。
func (c *Counter) Tokens() int64 {
	if c.tk != nil {
		c.tkDrain()
	}
	if c.tk != nil {
		v := c.tkN + c.tkMsg*c.coef.Tokenizer.PerMessage + c.tkFmt + int64(math.Round(c.extra))
		if c.based {
			v += c.coef.Tokenizer.Base
		}
		return max(0, v)
	}
	v := c.raw()
	if v <= 0 {
		return 0
	}
	return int64(math.Round(v))
}

// UncalibratedPPM 是超出拟合覆盖范围的没拟合分量占比（ppm，与拟合时判定样本的口径相同，见 fit.go excess）。
// 没有拟合信息或还在等拟合时为 0。
func (c *Counter) UncalibratedPPM() int64 {
	if c.tk != nil {
		return 0
	}
	f := c.coef.Fit
	if f == nil || f.Status == "" || f.Status == FitPending || f.Status == FitError {
		return 0
	}
	total := c.raw()
	if total <= 0 {
		return 0
	}
	contrib := c.Contrib()
	e := 0.0
	share := func(name string, v float64) {
		if f.Has(name) {
			return
		}
		e += max(0, v/total-float64(f.Covered[name])/1e6)
	}
	for i, name := range Comps {
		share(name, contrib[i])
	}
	if c.based {
		share(CompBase, max(0, c.coef.Base))
	}
	return int64(math.Round(e * 1e6))
}

// Calibrated 报告这次计数能不能用来判定上游虚报：
//
//	用真实分词器数的 → 能；但有样本没覆盖、格式开销说不准的内容（工具消息、历史工具调用）→ 不能；
//	选中了分词器但加载或计数出错、或输入超过 LimitBytes 改用了字符估算 → 不能；
//	字符估算 → 一律不能：不论基线有没有拟合信息（等拟合、拟合出错、degraded、insufficient、升级前拟合的 ok，
//	以及完全没有基线、Fit 为 nil 的模型），字符估算只兜底计数与筛查、只记录，判罚只认真实分词器。
//
// limitPPM 已不起作用（升级前按没拟合分量占比降级用），保留参数是为了不改调用方。
func (c *Counter) Calibrated(limitPPM int64) bool {
	_ = limitPPM
	if c.tk != nil {
		return !c.unsure
	}
	return false
}

// CountMessages 按网关数 chat 请求的口径数一组纯文本消息（拟合样本用）：每个请求 Base，每条消息 PerMessage + 文本。
func CountMessages(c Coef, texts ...string) *Counter {
	cnt := NewCounter(c)
	cnt.AddBase()
	for _, t := range texts {
		cnt.Message()
		cnt.Add(t)
	}
	return cnt
}
