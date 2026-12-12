// Package keyword 是内容安全第一层：平台敏感词库。
//
// 网关进程内做多模式匹配（Aho-Corasick，不引新依赖），输入、输出都查，免费、始终开（只受总开关 content_safety_enabled 控制）；
// 流式输出用 Stream 同步检查每个增量，命中的词不会完整到达买家。词表在 content_safety_words（运营导入，平台不内置），
// Checker 每 60 秒从库里重新加载。词库层不会失败（加载出错时沿用上一版词表），失败策略只作用于护栏层。
//
// 明文只在内存里：Hit.Word 是词表里的规范化词条，网关只把 Hit.Category 写进 content_hits.labels，
// Word 与命中位置不落库、不进日志与指标标签。
package keyword

import (
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Normalize 返回文本的规范化形式（词条入库和匹配都用它，两边一致才能匹配）。逐个字符处理，规则按顺序：
//
//  1. NFKC（对单个字符做，不跨字符组合）：全角 ASCII → 半角（「ＡＢＣ１２３」→「ABC123」），全角空格 → 空格，
//     兼容字符展开（「①」→「1」、「ﬁ」→「fi」、「㎏」→「kg」），半角片假名 → 全角。
//  2. 小写（unicode.ToLower）：「ABC」→「abc」。
//  3. 去掉分隔类字符（Dropped）：空白（含全角空格、换行、制表）、控制与格式字符（零宽空格 U+200B、零宽连接、BOM、软连字符）、
//     全部标点（- _ . , ; : ! ? ' " ( ) [ ] { } / \ @ # % & * ·、。 ！ ？ 「」 《》 …… —— 等），
//     数学符号（+ = < > | ~ ¬ ±）、修饰符号（^ ` ¨）、其他符号（★ ☆ ● ♥ 表情等）。
//     保留：字母（含汉字）、数字、组合附加符号、货币符号（¥ $ €）。
//
// 例：Normalize("ＳＴ-moderation_ ＨＩＴ") == "stmoderationhit"，Normalize("测★试 词") == "测试词"。
func Normalize(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		out = appendNorm(out, r)
	}
	return string(out)
}

// Dropped 报告规范化时这个字符（NFKC、小写之后）是否被当作分隔符去掉。
func Dropped(r rune) bool {
	if unicode.IsSpace(r) || unicode.IsPunct(r) {
		return true
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Sm, unicode.Sk, unicode.So, unicode.Zl, unicode.Zp, unicode.Zs)
}

// appendNorm 把一个原文字符规范化后追加到 out（可能 0 个、1 个或多个字符）。
func appendNorm(out []rune, r rune) []rune {
	if r < utf8.RuneSelf { // ASCII 快路径：NFKC 不变
		if r >= 'A' && r <= 'Z' {
			return append(out, r+('a'-'A'))
		}
		if Dropped(r) {
			return out
		}
		return append(out, r)
	}
	var buf [utf8.UTFMax]byte
	n := utf8.EncodeRune(buf[:], r)
	for _, x := range norm.NFKC.String(string(buf[:n])) {
		x = unicode.ToLower(x)
		if !Dropped(x) {
			out = append(out, x)
		}
	}
	return out
}

// normRune 是规范化后的一个字符和它在原文里的来源（字节区间 [start, end)，是产生它的那个原文字符）。
// 一个原文字符展开成多个规范化字符时（「㎏」→「kg」），它们的来源相同；被去掉的分隔符不产生 normRune。
type normRune struct {
	r          rune
	start, end int
}

// normalizeSpans 规范化 s，并记录每个规范化字符的来源字节区间（相对 s，再加 base）。
func normalizeSpans(dst []normRune, s string, base int) []normRune {
	var tmp [8]rune
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:]) // 非法 UTF-8 字节按 1 字节的 U+FFFD
		for _, x := range appendNorm(tmp[:0], r) {
			dst = append(dst, normRune{r: x, start: base + i, end: base + i + w})
		}
		i += w
	}
	return dst
}
