package tokenizer

import (
	"errors"
	"fmt"

	"github.com/dlclark/regexp2"
)

// 预切分。正则与官方逐字相同，只做了 regexp2（.NET 语法）需要的等价改写：
//   - cl100k_base 的占有量词（tiktoken 0.9 起为了性能改用 ?+ ++ *+ {1,3}+）改写成原子组 (?>…)，匹配结果相同；
//   - 「\s++$」里的 $ 改成 \z：Rust 的 $（不开多行）只匹配文本末尾，.NET 的 $ 还会匹配末尾换行之前。
var patterns = map[string]string{
	O200kBase: `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+`,
	// 官方：'(?i:[sdmt]|ll|ve|re)|[^\r\n\p{L}\p{N}]?+\p{L}++|\p{N}{1,3}+| ?[^\s\p{L}\p{N}]++[\r\n]*+|\s++$|\s*[\r\n]|\s+(?!\S)|\s
	CL100kBase: `'(?i:[sdmt]|ll|ve|re)|(?>[^\r\n\p{L}\p{N}]?)(?>\p{L}+)|(?>\p{N}{1,3})| ?(?>[^\s\p{L}\p{N}]+)(?>[\r\n]*)|(?>\s+)\z|\s*[\r\n]|\s+(?!\S)|\s`,
}

type splitter interface {
	// split 把 rs 切成若干段，按顺序回调每段的 [a, b)（rune 下标）。
	split(rs []rune, emit func(a, b int)) error
}

func compile(p string) (*regexp2.Regexp, error) {
	re, err := regexp2.Compile(p, regexp2.None)
	if err != nil {
		return nil, fmt.Errorf("tokenizer: 正则 %q: %w", p, err)
	}
	re.MatchTimeout = matchTimeout
	return re, nil
}

// regexSplitter 是 tiktoken 的预切分：正则的每个匹配是一段，匹配之间的字符丢弃（这几套正则能匹配任何字符，实际不会有间隙）。
type regexSplitter struct{ re *regexp2.Regexp }

func newRegexSplitter(p string) (*regexSplitter, error) {
	re, err := compile(p)
	if err != nil {
		return nil, err
	}
	return &regexSplitter{re: re}, nil
}

func (s *regexSplitter) split(rs []rune, emit func(a, b int)) error {
	return eachMatch(s.re, rs, func(a, b int) { emit(a, b) })
}

func eachMatch(re *regexp2.Regexp, rs []rune, f func(a, b int)) error {
	m, err := re.FindRunesMatch(rs)
	for m != nil {
		if m.Length == 0 { // 防御：这几套正则不会空匹配
			return errors.New("tokenizer: empty match")
		}
		f(m.Index, m.Index+m.Length)
		m, err = re.FindNextMatch(m)
	}
	if err != nil {
		return ErrTimeout
	}
	return nil
}

// seqSplitter 是 HF 的 Sequence[Split(Isolated)…]：每一级对上一级切出的每一段再切，匹配与匹配之间的间隙都保留为单独一段。
type seqSplitter struct{ res []*regexp2.Regexp }

func newSeqSplitter(ps []string) (*seqSplitter, error) {
	s := &seqSplitter{}
	for _, p := range ps {
		re, err := compile(p)
		if err != nil {
			return nil, err
		}
		s.res = append(s.res, re)
	}
	return s, nil
}

func (s *seqSplitter) split(rs []rune, emit func(a, b int)) error {
	return s.level(0, rs, 0, emit)
}

func (s *seqSplitter) level(k int, rs []rune, off int, emit func(a, b int)) error {
	if len(rs) == 0 {
		return nil
	}
	if k == len(s.res) {
		emit(off, off+len(rs))
		return nil
	}
	var inner error
	pos := 0
	err := eachMatch(s.res[k], rs, func(a, b int) {
		if inner != nil {
			return
		}
		if a > pos {
			inner = s.level(k+1, rs[pos:a], off+pos, emit)
		}
		if inner == nil {
			inner = s.level(k+1, rs[a:b], off+a, emit)
		}
		pos = b
	})
	if err != nil {
		return err
	}
	if inner != nil {
		return inner
	}
	if pos < len(rs) {
		return s.level(k+1, rs[pos:], off+pos, emit)
	}
	return nil
}
