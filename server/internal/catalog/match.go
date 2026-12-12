package catalog

import (
	"context"
	"regexp"
	"sort"
	"strings"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// 上游模型名 → 平台统一模型名的匹配：各家上游（中转站、Sub2API、new-api 分组）对同一模型的写法不同，
// 平台目录只用统一标准名。匹配分三档：
//  1. exact：与模型名或别名相同（不分大小写）；
//  2. normalized：去掉写法差异后唯一对上——大小写、厂商前缀（anthropic/、openai/、bedrock 的 anthropic.）、方括号与括号里的标注
//     （【企业】、[Kiro]、(满血)）、末尾日期快照、-latest、版本号里的点与连字符（4.8 = 4-8）、下划线与空格；
//     对上多个模型时不算匹配（只给候选）；
//  3. 都对不上：按名称相近程度给最多 n 个候选，由卖家一键确认，不自动对应（-thinking、-fast 一类变体不擅自归并）；
//     同系列一个都没有时，去掉开头 1～2 段自定义前缀后完全对上的也作为候选。
// 上架后还有验真核对模型身份，对应错了会被验真拦下。

var (
	reBracket = regexp.MustCompile(`[\[【(（][^\]】)）]*[\]】)）]`)
	reVendorP = regexp.MustCompile(`^(anthropic|openai|google|meta|amazon|mistralai|deepseek-ai|qwen|zhipuai|moonshotai|x-ai|xai)[.:]`)
	reBedrock = regexp.MustCompile(`-v\d+(:\d+)?$`)
	reDate    = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2}|\d{6}|\d{2}-\d{4})$`)
	reDotNum  = regexp.MustCompile(`(\d)\.(\d)`)
	reSep     = regexp.MustCompile(`[\s_:]+`)
	reDashes  = regexp.MustCompile(`-{2,}`)
)

// NameKey 是模型名去掉写法差异后的比较键（见文件头第 2 档）。
func NameKey(s string) string {
	k := strings.ToLower(strings.TrimSpace(s))
	k = reBracket.ReplaceAllString(k, " ")
	if i := strings.LastIndex(k, "/"); i >= 0 {
		k = k[i+1:]
	}
	k = strings.TrimSpace(k)
	k = reVendorP.ReplaceAllString(k, "")
	k = reBedrock.ReplaceAllString(k, "")
	k = reSep.ReplaceAllString(k, "-")
	k = strings.TrimSuffix(k, "-latest")
	for {
		n := reDate.ReplaceAllString(k, "")
		if n == k {
			break
		}
		k = n
	}
	for reDotNum.MatchString(k) {
		k = reDotNum.ReplaceAllString(k, "$1-$2")
	}
	k = reDashes.ReplaceAllString(k, "-")
	return strings.Trim(k, "-.")
}

// MatchCandidate 是一个候选的平台模型。
type MatchCandidate struct {
	ModelCode   string `json:"model_code"`
	DisplayName string `json:"display_name"`
}

type matchModel struct {
	code, name, vendor string
	keys               []string // 模型名与各别名的比较键
}

// Matcher 是启用中模型目录的匹配索引（一次请求内复用）。
type Matcher struct {
	exact  map[string]string   // 小写模型名、别名 → 模型代码
	byKey  map[string][]string // 比较键 → 模型代码（去重）
	models []matchModel
}

// LoadMatcher 读启用中的模型建索引。
func LoadMatcher(ctx context.Context, q db.Querier) (*Matcher, error) {
	rows, err := q.Query(ctx, `SELECT model_code, aliases, display_name, vendor FROM models_catalog WHERE status = $1 ORDER BY model_code`, enum.CatalogEnabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := &Matcher{exact: map[string]string{}, byKey: map[string][]string{}}
	for rows.Next() {
		var mm matchModel
		var aliases []string
		if err := rows.Scan(&mm.code, &aliases, &mm.name, &mm.vendor); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, n := range append([]string{mm.code}, aliases...) {
			m.exact[strings.ToLower(n)] = mm.code
			k := NameKey(n)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			mm.keys = append(mm.keys, k)
			m.byKey[k] = appendUniq(m.byKey[k], mm.code)
		}
		m.models = append(m.models, mm)
	}
	return m, rows.Err()
}

func appendUniq(l []string, s string) []string {
	for _, x := range l {
		if x == s {
			return l
		}
	}
	return append(l, s)
}

// Match 返回对应的平台模型代码与匹配方式（"exact" | "normalized"）；对不上返回空串。
func (m *Matcher) Match(name string) (string, string) {
	if c, ok := m.exact[strings.ToLower(strings.TrimSpace(name))]; ok {
		return c, "exact"
	}
	if cs := m.byKey[NameKey(name)]; len(cs) == 1 {
		return cs[0], "normalized"
	}
	return "", ""
}

// Suggest 按名称相近程度给最多 n 个候选（同一系列才算：比较键第一段相同，如 claude、gpt、gemini、qwen3）。
func (m *Matcher) Suggest(name string, n int) []MatchCandidate {
	k := NameKey(name)
	if k == "" || n <= 0 {
		return nil
	}
	if cs := m.byKey[k]; len(cs) > 1 {
		// 去掉写法差异后对上多个：都列出来
		out := make([]MatchCandidate, 0, len(cs))
		for _, c := range cs {
			out = append(out, m.candidate(c))
			if len(out) == n {
				break
			}
		}
		return out
	}
	toks := strings.Split(k, "-")
	type scored struct {
		code  string
		score float64
	}
	var all []scored
	for _, mm := range m.models {
		best := 0.0
		for _, mk := range mm.keys {
			if s := similarity(toks, strings.Split(mk, "-")); s > best {
				best = s
			}
		}
		if best >= 0.5 {
			all = append(all, scored{mm.code, best})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].score != all[j].score {
			return all[i].score > all[j].score
		}
		return all[i].code < all[j].code
	})
	var out []MatchCandidate
	for _, s := range all {
		out = append(out, m.candidate(s.code))
		if len(out) == n {
			break
		}
	}
	if len(out) == 0 {
		// 上游在标准名前加了自家前缀（如 mock-gpt-4o、az-gpt-4o、cc-claude-sonnet-4-5）时系列对不上、一个候选都没有。
		// 去掉开头 1～2 段后与某个模型的比较键完全相同，就作为候选给出（只给候选、由卖家一键确认，不自动对应）。
		for drop := 1; drop <= 2 && drop < len(toks) && len(out) == 0; drop++ {
			for _, c := range m.byKey[strings.Join(toks[drop:], "-")] {
				out = append(out, m.candidate(c))
				if len(out) == n {
					break
				}
			}
		}
	}
	return out
}

func (m *Matcher) candidate(code string) MatchCandidate {
	for _, mm := range m.models {
		if mm.code == code {
			return MatchCandidate{ModelCode: code, DisplayName: mm.name}
		}
	}
	return MatchCandidate{ModelCode: code, DisplayName: code}
}

// similarity：第一段（系列）必须相同；按前缀一致的段数与共有段数打分（0～1）。
// claude-sonnet-4-5-thinking 与 claude-sonnet-4-5 → 前缀 4 段 → 高分；与 claude-opus-4-5 → 前缀 1 段、共有 3 段 → 低一些。
func similarity(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 || a[0] != b[0] {
		return 0
	}
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	inB := map[string]int{}
	for _, x := range b {
		inB[x]++
	}
	common := 0
	for _, x := range a {
		if inB[x] > 0 {
			inB[x]--
			common++
		}
	}
	total := float64(len(a) + len(b))
	return (2*float64(prefix) + float64(common)) / (total + float64(min(len(a), len(b))))
}
