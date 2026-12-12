// Package signing 是协议签署、单独同意记录共用的小工具：校验前端提交的摘要 / 同意文本版本，取请求的 IP 与 UA。
// account（用户协议、敏感个人信息同意）、kyc（卖家协议）、procurement（平台采购协议）都写签署记录，放在这里免得互相依赖。
package signing

import (
	"context"
	"net/netip"
	"regexp"
	"strings"

	"speedtoken/server/internal/platform/httpx"
)

var versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// SummaryVersion 校验页面展示的协议摘要版本：空串返回 nil；否则 1–32 位字母、数字、点、下划线、横线。
func SummaryVersion(s string) (*string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if !versionRe.MatchString(s) {
		return nil, httpx.BadRequest("summary_version 1–32 位，只含字母、数字、点、下划线、横线")
	}
	return &s, nil
}

// IPUA 取请求上下文里的客户端 IP（合法地址才取）与 UA；取不到为 nil（写库时为 NULL）。
func IPUA(ctx context.Context) (ip, ua any) {
	meta := httpx.MetaFrom(ctx)
	if meta == nil {
		return nil, nil
	}
	if a, err := netip.ParseAddr(meta.ClientIP); err == nil {
		ip = a.String()
	}
	if meta.UserAgent != "" {
		ua = meta.UserAgent
	}
	return ip, ua
}
