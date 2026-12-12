// Package enginecost 是模型引擎 LiteLLM 自带价格表（model_prices_and_context_window，MIT）的平台侧副本与收录规则。
//
// data/litellm-<版本>.json.gz 是与生产引擎同一版本的价格表，只保留 12 家官方直供厂商的条目与用得到的字段；
// 升级引擎版本时从对应版本的 LiteLLM 价目表重新生成并改 EngineVersion（测试核对与 compose 里的镜像版本一致）。
// 收录规则（过滤、别名合并、字段映射）与内置目录样例一致。
// 测试核对本包的结果与第一次导入的 deploy/prod/init-import.catalog.json 一致。
package enginecost

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"speedtoken/server/internal/admin/initimport"
)

// EngineVersion 是内置价格表对应的引擎版本（与 deploy/docker-compose.yml 的 litellm 镜像一致）。
const EngineVersion = "1.108.5"

//go:embed data/litellm-1.108.5.json.gz
var raw []byte

// FxRate 是参考价汇率：美元价 × 7.1 折人民币参考价。
const FxRate = "7.1"

type provider struct {
	vendor, origin string
	prefixes       []string
}

var providers = map[string]provider{
	"anthropic":   {"Anthropic", "overseas", []string{"claude-"}},
	"openai":      {"OpenAI", "overseas", []string{"gpt-", "o1", "o3", "o4"}},
	"gemini":      {"Google", "overseas", []string{"gemini-"}},
	"xai":         {"xAI", "overseas", []string{"grok-"}},
	"mistral":     {"Mistral AI", "overseas", []string{"mistral-", "ministral-", "magistral-", "codestral-", "devstral-", "pixtral-", "open-mistral-"}},
	"cohere_chat": {"Cohere", "overseas", []string{"command-"}},
	"deepseek":    {"DeepSeek", "domestic", []string{"deepseek-"}},
	"dashscope":   {"阿里云", "domestic", []string{"qwen", "qwq"}},
	"moonshot":    {"月之暗面", "domestic", []string{"kimi-", "moonshot-"}},
	"zai":         {"智谱", "domestic", []string{"glm-"}},
	"minimax":     {"MiniMax", "domestic", []string{"minimax-"}},
	"volcengine":  {"字节跳动", "domestic", []string{"doubao-"}},
}

var (
	reExclude = regexp.MustCompile(`(?i)(^ft:|audio|realtime|tts|transcribe|search|image|computer-use|deep-research|robotics|lyria|voxtral|` +
		`omni|gemma|learnlm|gemini-exp|-exp\b|experimental|container|-fim|customtools|vibe-cli|^labs-|` +
		`rosalind|cyber|daybreak|^chat-latest$|-gv2$|code-agent)`)
	reLegacy = regexp.MustCompile(`^(gpt-3\.5|gpt-4$|gpt-4-|gpt-4-turbo|o1$|o1-20|o1-pro|moonshot-v1-|mistral-tiny$|mistral-small$|mistral-medium$|` +
		`command-r-|command-r7b|command-r-plus|deepseek-coder$|deepseek-r1$|deepseek-v3$)`)
	reDated   = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2}|\d{6}|\d{4}|\d{2}-\d{4})$`)
	reDashNum = regexp.MustCompile(`^(.*-\d+)-(\d+)$`)
	reClaude2 = regexp.MustCompile(`^(claude-[a-z]+-\d+)-(\d+)$`)
)

// Entry 是价格表的一条（只取用得到的字段）。
type Entry struct {
	Provider    string   `json:"litellm_provider"`
	Mode        string   `json:"mode"`
	In          float64  `json:"input_cost_per_token"`
	Out         float64  `json:"output_cost_per_token"`
	CacheRead   *float64 `json:"cache_read_input_token_cost"` // nil = 价格表没写；0 = 明确不收费
	CacheWrite  *float64 `json:"cache_creation_input_token_cost"`
	MaxIn       int64    `json:"max_input_tokens"`
	MaxOut      int64    `json:"max_output_tokens"`
	MaxTokens   int64    `json:"max_tokens"`
	Tools       bool     `json:"supports_function_calling"`
	Vision      bool     `json:"supports_vision"`
	Reasoning   bool     `json:"supports_reasoning"`
	Deprecation string   `json:"deprecation_date"`
	Tiered      []tier   `json:"tiered_pricing"`
	tierCap     int64
}

type tier struct {
	In        float64   `json:"input_cost_per_token"`
	Out       float64   `json:"output_cost_per_token"`
	CacheRead *float64  `json:"cache_read_input_token_cost"`
	Range     []float64 `json:"range"`
}

var (
	loadOnce sync.Once
	table    map[string]Entry
	loadErr  error
)

// Table 返回内置价格表（解压一次）。
func Table() (map[string]Entry, error) {
	loadOnce.Do(func() {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			loadErr = err
			return
		}
		b, err := io.ReadAll(zr)
		if err != nil {
			loadErr = err
			return
		}
		loadErr = json.Unmarshal(b, &table)
	})
	return table, loadErr
}

// Skipped 是没收的条目与原因。
type Skipped struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// Candidate 是一个按规则整理出的规范模型。
type Candidate struct {
	Model     initimport.ModelIn `json:"model"`
	SourceKey string             `json:"source_key"` // 取价的价格表条目
	Responses bool               `json:"responses_only"`
	// 美元 / 百万 token（展示与比价用；与 Model.CostBasisUSD* 相同）
	USDIn, USDOut, USDCacheRead, USDCacheWrite string
}

// Result 是整理结果：Fresh 为目录里没有的；AliasAdds 为目录里已有模型要补的别名（模型代码 → 别名）；Known 为与目录已有模型对上的候选（比价用）。
type Result struct {
	Fresh     []Candidate          `json:"fresh"`
	Known     map[string]Candidate `json:"known"` // 目录模型代码 → 价格表候选
	AliasAdds map[string][]string  `json:"alias_adds"`
	Skipped   []Skipped            `json:"skipped"`
}

// Build 解析价格表，归并模型和别名。taken 是目录里已有的名字（模型名与别名）→ 模型代码；claudeCodes 是目录里已有的 Claude 模型（补点号别名用）。
func Build(t map[string]Entry, taken map[string]string, date time.Time) Result {
	res := Result{Known: map[string]Candidate{}, AliasAdds: map[string][]string{}}
	adds := map[string]map[string]bool{}
	addAlias := func(code string, names ...string) {
		for _, n := range names {
			if _, ok := taken[n]; ok {
				continue
			}
			if adds[code] == nil {
				adds[code] = map[string]bool{}
			}
			adds[code][n] = true
		}
	}
	for n, c := range taken {
		if n == c && strings.HasPrefix(c, "claude-") {
			addAlias(c, dotAliases(c)...)
		}
	}

	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type rawEntry struct {
		key string
		e   Entry
	}
	rawm := map[string]rawEntry{}
	day := date.UTC().Truncate(24 * time.Hour)
	for _, k := range keys {
		e := t[k]
		p, ok := providers[e.Provider]
		if !ok || (e.Mode != "chat" && e.Mode != "responses") {
			continue
		}
		name := strings.ToLower(stripPrefix(k))
		if !hasPrefix(name, p.prefixes) {
			res.Skipped = append(res.Skipped, Skipped{k, "不是该厂商主线对话模型（转售的其他厂商模型、工具型条目）"})
			continue
		}
		if reExclude.MatchString(name) {
			res.Skipped = append(res.Skipped, Skipped{k, "专用 / 实验 / 微调 / 受限条目"})
			continue
		}
		if reLegacy.MatchString(name) {
			res.Skipped = append(res.Skipped, Skipped{k, "已下线或老旧型号"})
			continue
		}
		if e.Deprecation != "" && len(e.Deprecation) >= 10 {
			if d, err := time.Parse("2006-01-02", e.Deprecation[:10]); err == nil && !d.After(day) {
				res.Skipped = append(res.Skipped, Skipped{k, "已于 " + e.Deprecation[:10] + " 下线"})
				continue
			}
		}
		if e.In == 0 && e.Out == 0 {
			if len(e.Tiered) == 0 || e.Tiered[0].In == 0 || len(e.Tiered[0].Range) < 2 {
				res.Skipped = append(res.Skipped, Skipped{k, "价格表没有单价"})
				continue
			}
			t0 := e.Tiered[0]
			e.In, e.Out, e.CacheRead, e.tierCap = t0.In, t0.Out, t0.CacheRead, int64(t0.Range[1])
		}
		if prev, ok := rawm[name]; !ok || strings.Contains(prev.key, "/") {
			rawm[name] = rawEntry{k, e}
		}
	}

	names := make([]string, 0, len(rawm))
	for n := range rawm {
		names = append(names, n)
	}
	sort.Strings(names)
	baseOf := func(n string) (string, bool) {
		if m := reDashNum.FindStringSubmatch(n); m != nil && !strings.HasPrefix(n, "claude-") {
			if _, ok := rawm[m[1]+"."+m[2]]; ok {
				return m[1] + "." + m[2], true
			}
			if _, ok := rawm[m[1]]; ok && m[2] == "0" {
				return m[1], true
			}
		}
		if strings.HasSuffix(n, "-latest") {
			b := strings.TrimSuffix(n, "-latest")
			if _, ok := rawm[b]; ok {
				return b, true
			}
			for _, x := range names {
				if x != n && reDated.ReplaceAllString(x, "") == b {
					return b, true
				}
			}
			if strings.HasPrefix(n, "gemini-") {
				return "", false
			}
			return n, true
		}
		return reDated.ReplaceAllString(n, ""), true
	}
	groups := map[string][]string{}
	for _, n := range names {
		b, ok := baseOf(n)
		if !ok {
			res.Skipped = append(res.Skipped, Skipped{rawm[n].key, "滚动指针（-latest）"})
			continue
		}
		groups[b] = append(groups[b], n)
	}
	codes := make([]string, 0, len(groups))
	for c := range groups {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	ds := date.UTC().Format("2006-01-02")
	for _, code := range codes {
		members := groups[code]
		src := code
		if _, ok := rawm[code]; !ok {
			var pick []string
			for _, m := range members {
				if !strings.HasSuffix(m, "-latest") {
					pick = append(pick, m)
				}
			}
			if len(pick) == 0 {
				pick = members
			}
			sort.Strings(pick)
			src = pick[len(pick)-1]
		}
		re := rawm[src]
		var aliases []string
		for _, m := range members {
			if m != code {
				aliases = append(aliases, m)
			}
		}
		aliases = append(aliases, dotAliases(code)...)
		for _, m := range append([]string(nil), aliases...) {
			b := reDated.ReplaceAllString(m, "")
			if tail := m[len(b):]; tail != "" {
				for _, d := range dotAliases(b) {
					aliases = append(aliases, d+tail)
				}
			}
		}
		aliases = uniq(aliases, code)

		c := candidate(code, aliases, re.key, re.e, ds)
		hit, ok := taken[code]
		if !ok {
			for _, a := range aliases {
				if h, ok2 := taken[a]; ok2 {
					hit, ok = h, true
					break
				}
			}
		}
		if ok {
			addAlias(hit, append([]string{code}, aliases...)...)
			res.Known[hit] = c
			continue
		}
		res.Fresh = append(res.Fresh, c)
	}
	for code, set := range adds {
		var l []string
		for n := range set {
			if n != code {
				l = append(l, n)
			}
		}
		if len(l) > 0 {
			sort.Strings(l)
			res.AliasAdds[code] = l
		}
	}
	return res
}

func candidate(code string, aliases []string, key string, e Entry, date string) Candidate {
	p := providers[e.Provider]
	pin, pout := usdPerM(e.In), usdPerM(e.Out)
	src := fmt.Sprintf("模型引擎 LiteLLM 价格表（引擎版本 v%s，条目 %s；%s 导出）", EngineVersion, key, date)
	if p.origin == "domestic" {
		src += "；国际站美元价，国内官网人民币价可能不同，运营可在「模型与价格」改为国内官网价"
	}
	m := initimport.ModelIn{ModelCode: code, Aliases: aliases, DisplayName: DisplayName(code), Vendor: p.vendor, Origin: p.origin,
		RefPriceIn: cny(pin), RefPriceOut: cny(pout), RefCurrency: "USD", RefFxRate: FxRate, RefSource: src + "；美元价按参考价汇率 7.1 折算", RefDate: date,
		CostBasisUSDIn: &pin, CostBasisUSDOut: &pout, CostBasisSource: src, CostBasisDate: date, CountMethod: "ratio"}
	c := Candidate{SourceKey: key, Responses: e.Mode == "responses", USDIn: pin, USDOut: pout}
	var comments []string
	if e.CacheRead != nil {
		v := usdPerM(*e.CacheRead)
		r := cny(v)
		m.RefPriceCacheRead, m.CostBasisUSDCacheRead, c.USDCacheRead = &r, &v, v
	}
	if e.CacheWrite != nil {
		v := usdPerM(*e.CacheWrite)
		r := cny(v)
		m.RefPriceCacheWrite, m.CostBasisUSDCacheWrite, c.USDCacheWrite = &r, &v, v
	}
	if e.CacheRead == nil && e.CacheWrite == nil {
		comments = append(comments, "价格表没有缓存单价：缓存读写按输入价计（导入缺省）")
	}
	ctx := e.MaxIn
	if ctx == 0 {
		ctx = e.MaxTokens
	}
	if e.tierCap > 0 && ctx > 0 {
		ctx = min(ctx, e.tierCap)
		comments = append(comments, fmt.Sprintf("分档计价：取第一档（≤%d 输入 token）单价，上下文按这一档上限保守填", e.tierCap))
	}
	if ctx > 0 {
		v := int32(ctx)
		m.ContextLength = &v
	}
	if e.MaxOut > 0 {
		v := e.MaxOut
		if ctx > 0 {
			v = min(v, ctx)
		}
		x := int32(v)
		m.MaxOutputTokens = &x
	}
	m.Capabilities = map[string]bool{"stream": true, "tools": e.Tools, "vision": e.Vision, "messages_native": e.Provider == "anthropic"}
	if strings.HasPrefix(code, "deepseek-") {
		m.CountMethod, m.Tokenizer = "tokenizer", "deepseek_v3"
	}
	if len(comments) > 0 {
		b, _ := json.Marshal(strings.Join(comments, "；"))
		m.Comment = b
	}
	c.Model = m
	return c
}

func stripPrefix(k string) string {
	if i := strings.Index(k, "/"); i >= 0 {
		return k[i+1:]
	}
	return k
}

func hasPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func dotAliases(code string) []string {
	if m := reClaude2.FindStringSubmatch(code); m != nil {
		return []string{m[1] + "." + m[2]}
	}
	return nil
}

func uniq(in []string, drop string) []string {
	seen := map[string]bool{drop: true}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// usdPerM：美元 / token → 美元 / 百万 token，四舍五入到 4 位小数（与 Python Decimal(str(v)) 同一口径）。
func usdPerM(v float64) string {
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64))
	if !ok {
		return "0"
	}
	return round4(r.Mul(r, big.NewRat(1_000_000, 1)))
}

func cny(usd string) string {
	r, ok := new(big.Rat).SetString(usd)
	if !ok {
		return "0"
	}
	fx, _ := new(big.Rat).SetString(FxRate)
	return round4(r.Mul(r, fx))
}

// round4 四舍五入（远离零）到 4 位小数，去掉末尾的 0。
func round4(r *big.Rat) string {
	x := new(big.Rat).Mul(r, big.NewRat(10000, 1))
	n := new(big.Int).Quo(new(big.Int).Add(new(big.Int).Mul(x.Num(), big.NewInt(2)), x.Denom()), new(big.Int).Mul(x.Denom(), big.NewInt(2)))
	s := new(big.Rat).SetFrac(n, big.NewInt(10000)).FloatString(4)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if s == "" || s == "-0" {
		return "0"
	}
	return s
}

// DisplayName 按模型代码生成展示名（与内置目录样例一致）。
func DisplayName(code string) string {
	if m := regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable|mythos)-(\d+)(?:-(\d+))?$`).FindStringSubmatch(code); m != nil {
		v := m[2]
		if m[3] != "" {
			v += "." + m[3]
		}
		return "Claude " + strings.ToUpper(m[1][:1]) + m[1][1:] + " " + v
	}
	if strings.HasPrefix(code, "gpt-") {
		parts := strings.Split(code[4:], "-")
		s := "GPT-" + parts[0]
		for _, p := range parts[1:] {
			s += " " + capFirst(p)
		}
		return s
	}
	if regexp.MustCompile(`^o\d`).MatchString(code) {
		return code
	}
	special := map[string]string{"glm": "GLM", "qwq": "QwQ", "deepseek": "DeepSeek", "minimax": "MiniMax", "kimi": "Kimi", "grok": "Grok",
		"gemini": "Gemini", "doubao": "Doubao", "command": "Command", "vl": "VL", "pro": "Pro", "max": "Max"}
	var out []string
	for _, w := range regexp.MustCompile(`[-_]`).Split(code, -1) {
		lw := strings.ToLower(w)
		switch {
		case special[lw] != "":
			out = append(out, special[lw])
		case strings.HasPrefix(lw, "qwen"):
			out = append(out, "Qwen"+w[4:])
		case strings.HasPrefix(lw, "minimax"):
			out = append(out, "MiniMax"+w[7:])
		default:
			out = append(out, capFirst(w))
		}
	}
	return strings.Join(out, " ")
}

func capFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
