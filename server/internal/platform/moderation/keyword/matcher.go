package keyword

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// 词条分类（content_safety_words.category CHECK 同步），即命中标签（写 content_hits.labels）。
const (
	CatPolitics   = "politics"
	CatPorn       = "porn"
	CatViolence   = "violence"
	CatContraband = "contraband"
	CatFraud      = "fraud"
	CatOther      = "other"
)

// Categories 是全部分类（顺序即界面顺序）。
var Categories = []string{CatPolitics, CatPorn, CatViolence, CatContraband, CatFraud, CatOther}

// CategoryLabels 是分类的中文名（管理端词库页、命中记录标签列）。
var CategoryLabels = map[string]string{
	CatPolitics: "涉政有害", CatPorn: "色情低俗", CatViolence: "暴力恐怖", CatContraband: "违禁违法", CatFraud: "诈骗欺诈", CatOther: "其他",
}

// ValidCategory 报告分类代码是否合法。
func ValidCategory(c string) bool { return slices.Contains(Categories, c) }

// MaxWordChars 是一个词规范化后的最多字数（content_safety_words.word 的长度约束）。
const MaxWordChars = 64

// Word 是一个词条。Text 原样或已规范化都行（Build 会再规范化一次，Normalize 幂等）。
type Word struct {
	Text     string
	Category string
}

// Hit 是一次命中。Start、End 是命中文本在原文里的字节区间 [Start, End)：从第一个匹配字符的来源字符开头，
// 到最后一个匹配字符的来源字符结尾（中间被去掉的分隔符也在区间里）。Word 是规范化后的词条（不是原文片段）。
type Hit struct {
	Word     string
	Category string
	Start    int
	End      int
}

// Matcher 是建好的 Aho-Corasick 自动机（按规范化后的字符匹配）。建好后只读，可并发使用；nil 等于空词表。
type Matcher struct {
	nodes    []acNode
	words    []Word // 规范化后、去重后的词条（下标即 acNode.word）
	wordLen  []int  // 每个词的字数
	maxRunes int
}

type acNode struct {
	next  map[rune]int32
	fail  int32
	dict  int32 // 沿失败链最近的「有词结尾」节点；-1 = 没有
	word  int32 // 在这里结尾的词；-1 = 没有
	depth int32 // 从根到这里的字数
}

// Build 建自动机。每个词先 Normalize；规范化后为空或超过 MaxWordChars 字的跳过；规范化后重复的只留第一个（分类取第一个）。
func Build(words []Word) *Matcher {
	m := &Matcher{nodes: []acNode{{fail: 0, dict: -1, word: -1}}}
	seen := map[string]bool{}
	for _, w := range words {
		t := Normalize(w.Text)
		n := utf8.RuneCountInString(t)
		if n == 0 || n > MaxWordChars || seen[t] {
			continue
		}
		seen[t] = true
		cur := int32(0)
		for _, r := range t {
			nx, ok := m.nodes[cur].next[r]
			if !ok {
				nx = int32(len(m.nodes))
				m.nodes = append(m.nodes, acNode{dict: -1, word: -1, depth: m.nodes[cur].depth + 1})
				if m.nodes[cur].next == nil {
					m.nodes[cur].next = map[rune]int32{}
				}
				m.nodes[cur].next[r] = nx
			}
			cur = nx
		}
		m.nodes[cur].word = int32(len(m.words))
		m.words = append(m.words, Word{Text: t, Category: w.Category})
		m.wordLen = append(m.wordLen, n)
		m.maxRunes = max(m.maxRunes, n)
	}
	// 按层（BFS）算失败链与输出链
	queue := make([]int32, 0, len(m.nodes))
	for _, c := range m.nodes[0].next {
		queue = append(queue, c)
	}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		for r, v := range m.nodes[u].next {
			f := m.nodes[u].fail
			for f != 0 && m.nodes[f].next[r] == 0 {
				f = m.nodes[f].fail
			}
			if x, ok := m.nodes[f].next[r]; ok && x != v {
				m.nodes[v].fail = x
			}
			fl := m.nodes[v].fail
			if m.nodes[fl].word >= 0 {
				m.nodes[v].dict = fl
			} else {
				m.nodes[v].dict = m.nodes[fl].dict
			}
			queue = append(queue, v)
		}
	}
	return m
}

// Len 返回词条数（去重后）。
func (m *Matcher) Len() int {
	if m == nil {
		return 0
	}
	return len(m.words)
}

// MaxWordRunes 返回最长词的字数（规范化后）；空词表为 0。流式窗口按它定（Stream 只需记住最近 MaxWordRunes 个规范化字符）。
func (m *Matcher) MaxWordRunes() int {
	if m == nil {
		return 0
	}
	return m.maxRunes
}

// step 从状态 s 读入规范化字符 r，返回新状态。
func (m *Matcher) step(s int32, r rune) int32 {
	for {
		if x, ok := m.nodes[s].next[r]; ok {
			return x
		}
		if s == 0 {
			return 0
		}
		s = m.nodes[s].fail
	}
}

// emit 对在状态 s 结尾的每个词调用 f(词下标)：先最长的，再沿输出链变短。
func (m *Matcher) emit(s int32, f func(w int32)) {
	if m.nodes[s].word >= 0 {
		f(m.nodes[s].word)
	}
	for d := m.nodes[s].dict; d >= 0; d = m.nodes[d].dict {
		f(m.nodes[d].word)
	}
}

// Match 返回 text 里的全部命中（含重叠、互相包含的词），按结尾位置排序，同一结尾先长后短。没有命中返回 nil。
func (m *Matcher) Match(text string) []Hit {
	if m.Len() == 0 || text == "" {
		return nil
	}
	spans := normalizeSpans(nil, text, 0)
	var hits []Hit
	s := int32(0)
	for i, nr := range spans {
		s = m.step(s, nr.r)
		m.emit(s, func(w int32) {
			hits = append(hits, Hit{Word: m.words[w].Text, Category: m.words[w].Category, Start: spans[i-m.wordLen[w]+1].start, End: nr.end})
		})
	}
	return hits
}

// HitCategories 返回命中里出现过的分类（去重、排序），作为 Verdict.Labels。
func HitCategories(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		if !slices.Contains(out, h.Category) {
			out = append(out, h.Category)
		}
	}
	slices.Sort(out)
	return out
}

// ParseLines 解析批量导入的文本（管理端「词库 › 批量导入」）：每行一个词，可在行尾用制表符或英文逗号带分类
// （分类代码或中文名，如「xxx,contraband」「xxx\t违禁违法」）；不带分类的用 defCategory。空行和 # 开头的行跳过。
// 返回解析出的词条（Text 未规范化）和出错的行号（从 1 起：分类不认识、规范化后为空或超长）。
func ParseLines(text, defCategory string) (words []Word, bad []int) {
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		word, cat := line, defCategory
		if j := strings.LastIndexAny(line, "\t,"); j > 0 {
			word, cat = strings.TrimSpace(line[:j]), categoryOf(strings.TrimSpace(line[j+1:]))
		}
		n := utf8.RuneCountInString(Normalize(word))
		if !ValidCategory(cat) || n == 0 || n > MaxWordChars {
			bad = append(bad, i+1)
			continue
		}
		words = append(words, Word{Text: word, Category: cat})
	}
	return words, bad
}

// categoryOf 把分类代码或中文名换成代码；不认识的原样返回（由 ValidCategory 拒绝）。
func categoryOf(s string) string {
	for code, label := range CategoryLabels {
		if s == label {
			return code
		}
	}
	return strings.ToLower(s)
}
