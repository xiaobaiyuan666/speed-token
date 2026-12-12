package egress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"speedtoken/server/internal/platform/netguard"
)

// 生产里 api / probe 解析不了外部域名，地址检查经 egress 的 /_resolve 解析（netguard.EgressResolver）。
func TestResolveEndpoint(t *testing.T) {
	p := New(Options{Hosts: staticHosts{}, Resolver: &seqResolver{answers: [][]netip.Addr{{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("2606:2800::1")}}}})
	srv := httptest.NewServer(p)
	defer srv.Close()
	er, err := netguard.NewEgressResolver(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ips, err := er.LookupNetIP(context.Background(), "ip4", "up.example.com")
	if err != nil || len(ips) != 1 || ips[0].String() != "93.184.216.34" {
		t.Fatalf("%v %v", ips, err)
	}
	for _, bad := range []string{"", "localhost", "1.2.3.4", "a.com:443", "a b.com"} {
		r, _ := http.Get(srv.URL + "/_resolve?host=" + bad)
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("%q -> %d", bad, r.StatusCode)
		}
		r.Body.Close()
	}
	if _, err := er.LookupIPAddr(context.Background(), "localhost"); err == nil {
		t.Fatal("bad host 应报错")
	}
}
