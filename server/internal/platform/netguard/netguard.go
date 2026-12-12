// Package netguard 是上游地址的禁止网段清单。asset 的上架预检、verification 的地址复查与
// 建连兜底、egress（上游出站代理）的建连校验共用这一份，避免三处各写一份。
//
// 开发机的代理工具用 198.18.0.0/15 做 fake-IP DNS（所有公网域名都解析到这个保留段），开发开关 ST_DEV_ALLOW_FAKE_IP=1
// 时由 cmd 在启动时调 SetDevAllowed 放行；只在非生产环境生效（config.DevFlag），生产环境恒为空。
package netguard

import (
	"net/netip"
	"sync/atomic"
)

// forbidden 是禁止网段：回环、私网、链路本地（含 169.254.169.254 元数据地址）、CGNAT、0/8、组播与保留段、
// 文档与基准测试段、IPv4 映射与转换的 IPv6、唯一本地、链路本地、6to4、Teredo 等。
var forbidden = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
		"::/128", "::1/128", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32",
		"2002::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// FakeIPPrefix 是开发机代理工具的 fake-IP 段。
var FakeIPPrefix = netip.MustParsePrefix("198.18.0.0/15")

var devAllowed atomic.Pointer[[]netip.Prefix]

// SetDevAllowed 设置开发环境放行的网段（只由 cmd 在 ST_DEV_ALLOW_FAKE_IP=1 且非生产时调用；测试里用完传 nil 复原）。
func SetDevAllowed(p []netip.Prefix) {
	if len(p) == 0 {
		devAllowed.Store(nil)
		return
	}
	cp := append([]netip.Prefix(nil), p...)
	devAllowed.Store(&cp)
}

// DevAllowed 返回当前的开发放行网段（生产环境为空）。
func DevAllowed() []netip.Prefix {
	if p := devAllowed.Load(); p != nil {
		return *p
	}
	return nil
}

// Prefixes 返回禁止网段的副本（展示与测试用）。
func Prefixes() []netip.Prefix { return append([]netip.Prefix(nil), forbidden...) }

// Forbidden 判断一个地址是否落在禁止网段。IPv4 映射的 IPv6（::ffff:a.b.c.d）一律拒绝，调用方要放行纯 IPv4 时先 Unmap。
func Forbidden(a netip.Addr) bool {
	if !a.IsValid() {
		return true
	}
	a = a.WithZone("")
	if a.Is4In6() {
		return true
	}
	for _, p := range DevAllowed() {
		if p.Contains(a) {
			return false
		}
	}
	for _, p := range forbidden {
		if p.Contains(a) {
			return true
		}
	}
	return !a.IsGlobalUnicast()
}

// ForbiddenOrPlatform 在 Forbidden 之外，命中平台自己的出口 IP 也拒绝（防止把平台挂成上游形成回环）。
func ForbiddenOrPlatform(a netip.Addr, platformIPs []netip.Addr) bool {
	if Forbidden(a) {
		return true
	}
	u := a.WithZone("").Unmap()
	for _, p := range platformIPs {
		if p.Unmap() == u {
			return true
		}
	}
	return false
}
