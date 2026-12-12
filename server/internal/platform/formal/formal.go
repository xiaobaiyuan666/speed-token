// Package formal 将历史配置的说明文字转换为面向管理员的文案。
//
// 系统设置的说明（system_settings.description）、导入单备注等是迁移或运维写入的，原文里带着设计文档的编号
// 和草稿措辞。
// 只处理展示副本，保留数据库中的原始说明。
// Clean 仅适用于系统说明，不能用于模型名或用户输入。
package formal

import (
	"regexp"
	"strings"
)

// ref 匹配历史配置中残留的文档编号和章节引用。
const ref = `(?:` +
	`00\s*[ADZ]\d{1,3}(?:（[^（）]{1,6}）)?` +
	`|[ADZ]\d{1,3}(?:（[^（）]{1,6}）)?` +
	`|T-[A-Z]{1,2}\d{1,3}` +
	`|V\d{1,2}(?:/V\d{1,2})*` +
	`|0[1-9]\s+\d+(?:\.\d+)*` +
	`|方案(?:\s*第\s*\d+\s*节|\s*\d+(?:\.\d+)+)` +
	`|docs/[0-9A-Za-z_\-./\p{Han}]+(?:\s+\d+(?:\.\d+)*)?` +
	`|《00-统一口径》\s*[ADZ]?\d*` +
	`)(?:\s*第\s*\d+(?:、\d+)*\s*[条节项])*(?:第\s*\d+\s*条)?`

var (
	// 开头的编号前缀（可多个，用空格、「/」「、」隔开，后面可跟冒号）；P14 这类页面编号、12.3 这类章节号只在开头去。
	prefixRe = regexp.MustCompile(`^(?:\s*(?:` + ref + `|P\d{1,3}|\d+(?:\.\d+)+)\s*(?:[/、]\s*)?)+[：:]?\s*`)
	// 正文里独立出现的编号（前后不是字母数字）；可带前导「见」「照」「按」与后随的冒号。
	inlineRe = regexp.MustCompile(`(?:[见照按依]\s*)?(?:` + ref + `)(?:\s*[/、]\s*(?:` + ref + `))*(?:\s*[：:]\s*)?`)
	// 括号里只剩章节号（「（10.2）」「（8.2 规则 2）」），或括号开头是「照 6.3：」这类章节引用
	sectionOnlyRe = regexp.MustCompile(`（\s*\d+\.\d+(?:\s*规则\s*\d+)?\s*）`)
	sectionLeadRe = regexp.MustCompile(`（\s*(?:照\s*)?\d+\.\d+\s*[：:]\s*`)
	sinceRe       = regexp.MustCompile(`(?:00\s*)?[ADZ]\d{1,3}(?:（[^（）]{1,6}）)?\s*起默认`)
	readmeRe      = regexp.MustCompile(`[，；]?\s*见\s*server/README[^）；。]*`)

	// 草稿措辞
	bossDateRe   = regexp.MustCompile(`老板\s*\d{4}-\d{2}-\d{2}\s*(?:确认|拍板)`)
	pendingParen = regexp.MustCompile(`待老板确认（([^（）]*)）后打开`)
	pendingWhat  = regexp.MustCompile(`待老板确认([^，。；（）]+?)后打开`)
	gatewayDef   = regexp.MustCompile(`(\d+)\s*为网关代码默认值`)
	envRe        = regexp.MustCompile(`\s?(?:环境变量\s*)?ST_[A-Z0-9_]+\*?`)
	// 待专业人士确认的括注与分句（「（税务处理需税务师确认）」「；…是工作假设，以税务师确认为准」）：对管理员是内部备忘，不显示
	expertParen  = regexp.MustCompile(`（[^（）]*(?:税务师|律师|会计师)[^（）]*）`)
	expertClause = regexp.MustCompile(`[，；][^，；。（）]*(?:工作假设|(?:税务师|律师|会计师)[^，；。（）]*确认)[^；。（）]*`)
)

// 固定替换（按顺序）
var phrases = []struct{ from, to string }{
	{"默认值，待老板确认", ""},
	{"工作假设，待老板确认", ""},
	{"待老板确认后打开", "经确认后启用"},
	{"，待老板确认（", "（"},
	{"待老板确认", ""},
	{"平台佣金与自营收入同一税率是工作假设，", "平台佣金与自营收入暂按同一税率，"},
	{"是工作假设，", "暂按此口径，"},
	{"方案写 30 天；", ""},
	{"工作假设", ""},
	{"（待律师、税务师复核）", ""},
	{"（待律师复核）", ""},
	{"文档只说「有默认限速」，", ""},
	{"；键名由底座定", ""},
	{"，web 构建参数 VITE_* 只作回落", ""},
	{"统一社会信用代码、住所、联系方式待填。", ""},
	{"，1a 简化", ""},
	{"代码默认值", "系统默认值"},
	{"，pricing.weights 每 5 分钟应用", "，每 5 分钟生效"},
	{"；worker 经 outbox 发送，", "；系统异步发送，"},
	{"（比例为示意）", ""},
	{"，示意）", "）"},
	{"，示例）", "）"},
	{"（示意）", ""},
	{"（示例）", ""},
	{"，示意", ""},
	{"（时效为示例）", ""},
}

var cleanups = []struct{ from, to string }{
	{"（）", ""}, {"()", ""}, {"（；", "（"}, {"（，", "（"}, {"（、", "（"}, {"（：", "（"},
	{"；）", "）"}, {"，）", "）"}, {"、）", "）"}, {"：）", "）"}, {" ）", "）"}, {"（ ", "（"},
	{"；；", "；"}, {"，，", "，"}, {"；，", "；"}, {"，；", "；"}, {"。。", "。"}, {"；。", "。"}, {"，。", "。"},
	{"。；", "。"}, {"。，", "。"}, {"：；", "："}, {"：，", "："}, {"  ", " "}, {"（/", "（"}, {"/）", "）"},
	{" ；", "；"}, {" ，", "，"}, {" 。", "。"}, {" ：", "："}, {"： ", "："}, {"； ", "；"}, {"， ", "，"},
}

// Clean 返回去掉内部编号、草稿措辞后的说明文字。不含这些内容的原样返回。
func Clean(s string) string {
	if s == "" {
		return s
	}
	out := s
	out = bossDateRe.ReplaceAllString(out, "")
	out = sinceRe.ReplaceAllString(out, "默认")
	out = readmeRe.ReplaceAllString(out, "")
	out = pendingParen.ReplaceAllString(out, "经确认后启用（$1）")
	out = pendingWhat.ReplaceAllString(out, "${1}确定后启用")
	out = gatewayDef.ReplaceAllString(out, "默认 $1")
	for _, p := range phrases {
		out = strings.ReplaceAll(out, p.from, p.to)
	}
	out = envRe.ReplaceAllString(out, "服务器环境配置")
	out = expertParen.ReplaceAllString(out, "")
	out = expertClause.ReplaceAllString(out, "")
	out = prefixRe.ReplaceAllString(out, "")
	out = replaceBounded(out)
	out = sectionOnlyRe.ReplaceAllString(out, "")
	out = sectionLeadRe.ReplaceAllString(out, "（")
	for i := 0; i < 3; i++ {
		for _, c := range cleanups {
			out = strings.ReplaceAll(out, c.from, c.to)
		}
	}
	out = strings.TrimSpace(out)
	out = strings.TrimLeft(out, "；，、：。 ")
	out = strings.TrimRight(out, "；，、： ")
	return out
}

// replaceBounded 去掉正文里的编号，只在编号前后都不是 ASCII 字母数字时去（避免误伤 deepseek-v3、qwen3-a22b 这类名字；
// 独立出现的「A100」这类与口径编号同形的词会被当成编号，所以只用于说明类文字）。
func replaceBounded(s string) string {
	idx := inlineRe.FindAllStringIndex(s, -1)
	if len(idx) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range idx {
		st, en := m[0], m[1]
		if st > 0 && isAlnum(s[st-1]) || en < len(s) && isAlnum(s[en]) && !endsWithSep(s[st:en]) {
			continue
		}
		b.WriteString(s[last:st])
		last = en
	}
	b.WriteString(s[last:])
	return b.String()
}

func endsWithSep(m string) bool {
	m = strings.TrimRight(m, " ")
	return strings.HasSuffix(m, "：") || strings.HasSuffix(m, ":")
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '-' || c == '.'
}

// HasInternalRef 报告文字里是否还有内部编号或草稿措辞（测试与自检用）。
func HasInternalRef(s string) bool {
	return checkRe.MatchString(s)
}

var checkRe = regexp.MustCompile(`00\s*[ADZ]\d|(?:^|[^A-Za-z0-9_\-])[ADZ]\d{1,3}(?:[^A-Za-z0-9]|$)|T-[A-Z]{1,2}\d|docs/|待老板|老板|待律师|工作假设|示意|（示例）|ST_[A-Z]{2,}|《00-统一口径》|方案\s*(?:第\s*\d|\d+\.\d)|(?:^|[^0-9.])0[1-9]\s+\d+\.\d`)
