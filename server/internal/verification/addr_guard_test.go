package verification

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// 建连时兜底：ValidateAddress 通过后 DNS 重绑定到回环地址，直连客户端必须在拨号时拒绝，且不把 Key 发出去。
func TestDirectClientRejectsRebindToLoopback(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
	}))
	defer srv.Close()
	cl := newDirectClient("", nil, 5*time.Second, nil)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer sk-seller")
	_, err := cl.Do(req)
	if err == nil || !errors.Is(err, errForbiddenDial) {
		t.Fatalf("want errForbiddenDial, got %v", err)
	}
	if hit {
		t.Fatal("request reached loopback server")
	}
}

func TestDirectProbeForbiddenAtDial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	s := &Service{}
	res, reason, _ := s.directProbe(context.Background(), addrAsset{baseURL: srv.URL, upstreamModel: "m"}, "k", params{ConnectTimeoutSecs: 1})
	if res != addrForbidden || reason != ReasonForbiddenIP {
		t.Fatalf("got %v %q", res, reason)
	}
}

func TestDialGuard(t *testing.T) {
	g := dialGuard([]netip.Addr{netip.MustParseAddr("93.184.216.34")})
	for _, a := range []string{"127.0.0.1:443", "169.254.169.254:443", "10.0.0.1:443", "[::1]:443", "[2002::1]:443",
		"[64:ff9b:1::1]:443", "[fec0::1]:443", "[::ffff:127.0.0.1]:443", "93.184.216.34:443", "bad"} {
		if g("tcp", a, nil) == nil {
			t.Errorf("%s should be rejected", a)
		}
	}
	if err := g("tcp", "8.8.8.8:443", nil); err != nil {
		t.Errorf("8.8.8.8 rejected: %v", err)
	}
}

// 与 asset 的禁止网段统一，并有 !IsGlobalUnicast 兜底。
func TestForbiddenIPParity(t *testing.T) {
	for _, s := range []string{"2002::1", "64:ff9b:1::5", "fec0::1", "fe80::1%en0", "0.0.0.0", "::"} {
		if !ForbiddenIP(netip.MustParseAddr(s), nil) {
			t.Errorf("%s should be forbidden", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "2606:4700::1111"} {
		if ForbiddenIP(netip.MustParseAddr(s), nil) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestAddressRecheckRequiresProxyOutsideDev(t *testing.T) {
	s := &Service{RequireEgressProxy: true}
	if _, err := s.AddressRecheck(context.Background()); err == nil {
		t.Fatal("want error when proxy required but missing")
	}
}
