package catalog

import (
	"regexp"
	"strings"

	"speedtoken/server/internal/platform/httpx"
)

// RefLabelMaxRunes 是参考价对外来源（短标签）的最大字数。
const RefLabelMaxRunes = 40

// 对外来源不得含网址：协议头、www.、或「xx.com/xx.cn/…」这类域名。
var reRefLabelURL = regexp.MustCompile(`(?i)(https?://|www\.|[a-z0-9-]+\.(com|cn|ai|io|net|org|dev)\b)`)

// refLabelTodoWords 是对外来源里不允许出现的待办字样（前台曾印出「与官方价页核对后再改」）。
var refLabelTodoWords = []string{"核对", "再改", "待", "TODO", "todo", "FIXME", "TBD"}

// CheckRefLabel 校验参考价对外来源（短标签）：最长 40 字，不含网址与待办字样。
// 取价页地址、取价方式、待核对事项写进内部备注 ref_note（仅管理端可见）。空串视为未填，不报错。
func CheckRefLabel(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if len([]rune(s)) > RefLabelMaxRunes {
		return httpx.BadRequest("对外来源最长 40 字，只写短标签（例如「DeepSeek 官网」）；取价页地址、取价方式写进内部备注")
	}
	if reRefLabelURL.MatchString(s) {
		return httpx.BadRequest("对外来源不能含网址，网址请写进内部备注")
	}
	for _, w := range refLabelTodoWords {
		if strings.Contains(s, w) {
			return httpx.BadRequest("对外来源不能含「" + w + "」等待办字样，待核对事项请写进内部备注")
		}
	}
	return nil
}
