package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 买家追踪号与用量标签。
//
//   - 追踪号：买家自带的 X-Request-Id。只留可打印 ASCII（0x21–0x7E，空格也去掉），最长 128 个字符，超长截断；清洗后为空当没带。
//     平台自己的请求 ID 仍是 X-ST-Request-Id（httpx.RequestMeta 生成，不信任客户端同名头），两者互不替代。
//   - 用量标签：X-ST-Tag 优先；没带时取请求体顶层 "user"（OpenAI chat / responses 的标准字段；/v1/messages 也认，
//     另外 Anthropic 的 metadata.user_id 作为最后兜底，但只认短的、看着是人起的名字：不超过 32 个字符、不含 UUID 或 16 位以上
//     十六进制串、不含 session / account 字样——Claude Code 等客户端每个会话发一串 user_<64hex>_account_<uuid>_session_<uuid>，
//     当标签会刷出无数无意义的标签，也是用户标识）。去掉控制字符与首尾空白、非法 UTF-8，最长 64 个字符。
//   - 都不转发上游：请求头走白名单（attempt 只拷 Accept、anthropic-*），X-ST-Tag / X-Request-Id 天然不出网关；
//     请求体的 user、metadata 在 stripKeys 里，buildBody 照旧删掉。
//   - 只写进 request_meters → usage_records，供买家本人在用量页筛选、分组、按追踪号查；卖家视角不给。

const (
	maxClientRequestID = 128
	maxUsageTag        = 64
	maxMetadataTag     = 32 // metadata.user_id 兜底只认这么短的
	headerUsageTag     = "X-ST-Tag"
	headerClientReqID  = "X-Request-Id"
)

// sanitizeClientRequestID 清洗买家自带的追踪号。
func sanitizeClientRequestID(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxClientRequestID; i++ {
		if c := s[i]; c >= 0x21 && c <= 0x7e {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// sanitizeUsageTag 清洗用量标签：允许中文等 Unicode，去控制字符与格式字符（零宽、方向控制），
// 连续空白压成一个空格，最长 64 个字符（按 rune 计）。
func sanitizeUsageTag(s string) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	n := 0
	space := false
	for _, r := range s {
		if n >= maxUsageTag {
			break
		}
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			continue
		}
		if space {
			if n+1 >= maxUsageTag {
				break
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// metadataTagOK 判断 metadata.user_id 能不能当用量标签兜底：短、不像会话 / 账号 ID。
func metadataTagOK(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > maxMetadataTag {
		return false
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "session") || strings.Contains(low, "account") {
		return false
	}
	run := 0
	for i := 0; i < len(low); i++ {
		c := low[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c == '-' && run > 0 {
			run++
			if run >= 16 {
				return false
			}
		} else {
			run = 0
		}
	}
	return true
}

// buyerTrack 从请求头与请求体取追踪号与标签（body 可为 nil：读请求体之前的拒绝只认请求头）。
func buyerTrack(r *http.Request, body map[string]json.RawMessage) (clientReqID, tag string) {
	if r != nil {
		clientReqID = sanitizeClientRequestID(r.Header.Get(headerClientReqID))
		tag = sanitizeUsageTag(r.Header.Get(headerUsageTag))
	}
	if tag == "" && body != nil {
		var u string
		if raw, ok := body["user"]; ok && json.Unmarshal(raw, &u) == nil {
			tag = sanitizeUsageTag(u)
		}
		if tag == "" {
			if raw, ok := body["metadata"]; ok {
				var md struct {
					UserID string `json:"user_id"`
				}
				if json.Unmarshal(raw, &md) == nil && metadataTagOK(md.UserID) {
					tag = sanitizeUsageTag(md.UserID)
				}
			}
		}
	}
	return clientReqID, tag
}
