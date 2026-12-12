package asset

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// 资产名称、简介的检查：名称 2–30 字、简介不超过 200 字；
// 禁止联系方式（手机号、邮箱、微信 / QQ、网址）；名称禁止冒用上游品牌（如「XX 官方」）。
// 没有接入第三方敏感词服务，这里只做规则匹配；命中返回给卖家的固定文案。

var (
	rePhone    = regexp.MustCompile(`(?:\+?86[- ]?)?1[3-9]\d[- ]?\d{4}[- ]?\d{4}`)
	reEmail    = regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}`)
	reURL      = regexp.MustCompile(`(?i)(https?://|www\.|[a-z0-9-]+\.(com|cn|net|org|io|ai|top|xyz|cc|me|vip|shop|site|app|dev)\b)`)
	reIM       = regexp.MustCompile(`(?i)(微信|weixin|wechat|v信|vx|威信|qq|扣扣|telegram|tg[:：]|电报|whatsapp|飞机号|加我|联系我)`)
	reOfficial = regexp.MustCompile(`(?i)(官方|official|官网|直营|授权代理)`)
)

// HasContact 判断文本里是否有联系方式。
func HasContact(s string) bool {
	norm := strings.NewReplacer("　", " ", "：", ":").Replace(s)
	return rePhone.MatchString(norm) || reEmail.MatchString(norm) || reURL.MatchString(norm) || reIM.MatchString(norm)
}

// CheckName 校验资产名称。
func CheckName(name string) string {
	n := utf8.RuneCountInString(strings.TrimSpace(name))
	switch {
	case n < 2 || n > 30:
		return "资产名称 2–30 字"
	case HasContact(name):
		return "资产名称不能包含联系方式"
	case reOfficial.MatchString(name):
		return "资产名称不能冒用上游品牌或自称官方"
	}
	return ""
}

// CheckSummary 校验简介（可为空）。
func CheckSummary(s string) string {
	switch {
	case utf8.RuneCountInString(s) > 200:
		return "简介不超过 200 字"
	case HasContact(s):
		return "简介不能包含联系方式"
	}
	return ""
}

// reGroupOfficial 是分组名禁用词：在资产名称的品牌冒用词之外，分组名另禁「直连」。
var reGroupOfficial = regexp.MustCompile(`(?i)(官方|official|官网|直营|授权代理|直连)`)

// CheckGroupName 校验上游平台的分组名（卖家确认的名字）：1–24 字、无联系方式、不含「官方 / official / 官网 / 直营 / 授权代理 / 直连」。
func CheckGroupName(name string) string {
	n := utf8.RuneCountInString(strings.TrimSpace(name))
	switch {
	case n < 1 || n > 24:
		return "分组名 1–24 字"
	case HasContact(name):
		return "分组名不能包含联系方式"
	case reGroupOfficial.MatchString(name):
		return "分组名不能含「官方」「官网」「直营」「授权代理」「直连」等字样"
	}
	return ""
}
