// Package signals 是 identity_signals 采集的最小公共部分。
//
// 从 account 下沉出来、只依赖 platform，让 asset（上游主机名）这类不能 import account 的模块也能写信号
// （account → kyc → asset，asset 再 import account 会成环）。account.RecordSignal 是本包 Record 的别名。
// 原值不落库，只存 crypto.Hasher 的 HMAC；同一用户同一信号只一行，再次出现时更新 last_seen_at。
package signals

import (
	"context"
	"net/netip"
	"strings"
	"time"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// HashKindAccountNo 是账户号（付款账户、收款账户）哈希的 kind。risk 关联比对要跨列比对
// recharge_orders.payer_account_hash、identity_signals kind=3 与 payout_accounts.account_no_hash，三处必须同一个 kind。
const HashKindAccountNo = "account_no"

// Label 是各类信号做 HMAC 时的类别标签。登录 IP 与调用 IP 用同一标签，便于人工抽查时对照；付款账户用 HashKindAccountNo。
func Label(kind int16) string {
	switch kind {
	case enum.SignalDevice:
		return "device"
	case enum.SignalLoginIP, enum.SignalCallIP:
		return "ip"
	case enum.SignalPayAccount:
		return HashKindAccountNo
	case enum.SignalUpstreamHost:
		return "upstream_host"
	case enum.SignalIPPrefix:
		return "ip_prefix"
	case enum.SignalUA:
		return "user_agent"
	case enum.SignalPhone:
		return "phone"
	}
	return "other"
}

// Record 记录一条关联比对信号（raw 是原值：IP、设备标识、付款账号、上游主机名、网段、UA、手机号）；hasher 为 nil 或原值为空时跳过。
// 原值只用来算 HMAC，不落库；value_hint 只存脱敏提示（Hint，例如网段的前两段、UA 的浏览器与系统、手机号后 4 位）。
func Record(ctx context.Context, q db.Querier, hasher *crypto.Hasher, userID int64, kind int16, raw string, now time.Time) error {
	raw = Normalize(kind, raw)
	if hasher == nil || raw == "" || userID == 0 {
		return nil
	}
	var hint any
	if h := Hint(kind, raw); h != "" {
		hint = h
	}
	_, err := q.Exec(ctx, `INSERT INTO identity_signals (id, user_id, kind, value_hash, value_hint, first_seen_at, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, $6, $6)
		ON CONFLICT (user_id, kind, value_hash) DO UPDATE SET last_seen_at = GREATEST(identity_signals.last_seen_at, EXCLUDED.last_seen_at),
		  value_hint = COALESCE(identity_signals.value_hint, EXCLUDED.value_hint)`,
		ids.New(), userID, kind, hasher.Hash(Label(kind), raw), hint, now)
	return err
}

// Hash 返回某类信号规范化后的 HMAC（与 Record 写库的值相同）；原值无效时返回空串。员工绑定手机号、证件号时用它比对。
func Hash(hasher *crypto.Hasher, kind int16, raw string) string {
	raw = Normalize(kind, raw)
	if hasher == nil || raw == "" {
		return ""
	}
	return hasher.Hash(Label(kind), raw)
}

// IPPrefix 返回 IP 所在网段（IPv4 /24、IPv6 /64），例如 "203.0.113.0/24"；无效 IP 返回空串。
func IPPrefix(raw string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	a = a.Unmap()
	bits := 64
	if a.Is4() {
		bits = 24
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return ""
	}
	return p.String()
}

// UADigest 把 User-Agent 归成「浏览器 主版本 / 系统」摘要（同一台电脑同一个浏览器的摘要相同；小版本升级不变），
// 认不出时退回去掉数字后的前 120 个字符。空 UA 返回空串。
func UADigest(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}
	l := strings.ToLower(ua)
	osName := ""
	for _, o := range []struct{ k, v string }{{"windows", "Windows"}, {"iphone", "iOS"}, {"ipad", "iPadOS"}, {"android", "Android"},
		{"mac os x", "macOS"}, {"macintosh", "macOS"}, {"cros", "ChromeOS"}, {"linux", "Linux"}} {
		if strings.Contains(l, o.k) {
			osName = o.v
			break
		}
	}
	browser := ""
	for _, b := range []struct{ k, v string }{{"edg/", "Edge"}, {"opr/", "Opera"}, {"micromessenger/", "WeChat"}, {"firefox/", "Firefox"},
		{"chrome/", "Chrome"}, {"crios/", "Chrome"}, {"version/", "Safari"}} {
		if i := strings.Index(l, b.k); i >= 0 {
			v := l[i+len(b.k):]
			if j := strings.IndexAny(v, ". ;)"); j >= 0 {
				v = v[:j]
			}
			browser = b.v + " " + v
			break
		}
	}
	if browser != "" && osName != "" {
		return browser + " / " + osName
	}
	var sb strings.Builder
	for _, r := range ua {
		if r >= '0' && r <= '9' {
			continue
		}
		sb.WriteRune(r)
		if sb.Len() >= 120 {
			break
		}
	}
	return sb.String()
}

// Hint 是写进 value_hint 的脱敏提示（管理端「关联账户」页展示用）；不保存足以还原原值的内容。
func Hint(kind int16, norm string) string {
	switch kind {
	case enum.SignalIPPrefix:
		// 只留前两段：203.0.*.*/24；IPv6 留前两组
		if strings.Contains(norm, ":") {
			parts := strings.SplitN(norm, ":", 3)
			if len(parts) >= 2 {
				return parts[0] + ":" + parts[1] + ":*/64"
			}
			return ""
		}
		parts := strings.SplitN(norm, ".", 3)
		if len(parts) >= 2 {
			return parts[0] + "." + parts[1] + ".*.*/24"
		}
	case enum.SignalUA:
		if len(norm) > 60 {
			return norm[:60]
		}
		return norm
	case enum.SignalPhone:
		if len(norm) >= 7 {
			return norm[:3] + "****" + norm[len(norm)-4:]
		}
	}
	return ""
}

// Normalize 规范化原值（IP 去 IPv4 映射、主机名小写去尾点、设备标识截断）；无效 IP 返回空串。
func Normalize(kind int16, raw string) string {
	raw = strings.TrimSpace(raw)
	switch kind {
	case enum.SignalLoginIP, enum.SignalCallIP:
		a, err := netip.ParseAddr(raw)
		if err != nil {
			return ""
		}
		return a.Unmap().String()
	case enum.SignalUpstreamHost:
		return strings.ToLower(strings.TrimSuffix(raw, "."))
	case enum.SignalDevice:
		if len(raw) > 128 {
			raw = raw[:128]
		}
		// 前端生成的设备 ID 是随机串：太短或带奇怪字符的（例如 "undefined"、"null"）不算，避免把大量账号误并到一起
		if len(raw) < 8 || raw == "undefined" || strings.Trim(raw, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
			return ""
		}
	case enum.SignalIPPrefix:
		if _, err := netip.ParsePrefix(raw); err != nil {
			return ""
		}
	case enum.SignalPhone:
		raw = strings.TrimPrefix(strings.TrimPrefix(raw, "+86"), "86")
		if len(raw) != 11 {
			return ""
		}
	}
	return raw
}
