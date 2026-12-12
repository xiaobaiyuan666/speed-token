package asset

import (
	"net/netip"
	"testing"

	"speedtoken/server/internal/platform/netguard"
)

// 198.18.0.0/15 默认禁止；只有开发环境把它调 netguard.SetDevAllowed 后才放行，其他保留段不受影响。
func TestDevAllowedPrefixesOnlyFakeIP(t *testing.T) {
	fake := netip.MustParseAddr("198.18.0.213")
	if !ForbiddenIP(fake) {
		t.Fatal("198.18.x 默认必须禁止")
	}
	netguard.SetDevAllowed([]netip.Prefix{netguard.FakeIPPrefix})
	defer netguard.SetDevAllowed(nil)
	if ForbiddenIP(fake) {
		t.Fatal("开发放行后 198.18.x 应允许")
	}
	for _, s := range []string{"10.0.0.1", "127.0.0.1", "169.254.169.254", "192.168.1.1"} {
		if !ForbiddenIP(netip.MustParseAddr(s)) {
			t.Fatalf("%s 仍必须禁止", s)
		}
	}
}
