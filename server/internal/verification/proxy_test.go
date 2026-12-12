package verification

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
)

// 卖家出站代理在验真侧的三件事：loadListingFor 的待生效分支（M3）、V0-2 对代理地址的准入检查、
// 每日地址复查对配了代理的资产经 egress 反代发请求并检查代理地址。

func newVersionRow(t *testing.T, f *fixture, no int) int64 {
	t.Helper()
	vid := ids.New()
	mustExec(t, f.pool, `INSERT INTO asset_versions (id, asset_id, version_no, snapshot) VALUES ($1, $2, $3, '{}')`, vid, f.assetID, no)
	return vid
}

func TestLoadListingPendingBranch(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE assets SET proxy_scheme = 1, proxy_host = 'proxy-a.example.net', proxy_port = 3128, proxy_user_set = true, proxy_sealed = '\x01'
		WHERE id = $1`, f.assetID)
	other := newVersionRow(t, f, 1)

	l, err := loadListingFor(ctx, pool, f.listingID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if l.Pending || l.BaseURL != "https://relay.example.com" || l.Proxy == nil || l.Proxy.Host != "proxy-a.example.net" || !l.Proxy.HasAuth() {
		t.Fatalf("formal %+v proxy %+v", l, l.Proxy)
	}

	// 换代理（kind 5）：报告的版本等于 pending_version_id 时取待生效代理；别的版本（例行抽检、旧报告）取正式代理
	vid := newVersionRow(t, f, 2)
	mustExec(t, pool, `UPDATE assets SET pending_kind = 5, pending_version_id = $2, pending_proxy_scheme = 3, pending_proxy_host = 'proxy-b.example.net',
		pending_proxy_port = 1080, pending_proxy_sealed = '\x02' WHERE id = $1`, f.assetID, vid)
	l, _ = loadListingFor(ctx, pool, f.listingID, &vid)
	if !l.Pending || l.Proxy == nil || l.Proxy.Host != "proxy-b.example.net" || l.Proxy.Scheme != proxyaddr.SOCKS5 || l.Proxy.HasAuth() {
		t.Fatalf("pending proxy %+v", l.Proxy)
	}
	l, _ = loadListingFor(ctx, pool, f.listingID, &other)
	if l.Pending || l.Proxy == nil || l.Proxy.Host != "proxy-a.example.net" {
		t.Fatalf("other version must read formal %+v", l.Proxy)
	}

	// 待生效是「去掉代理」：验真不走代理
	mustExec(t, pool, `UPDATE assets SET pending_proxy_scheme = NULL, pending_proxy_host = NULL, pending_proxy_port = NULL, pending_proxy_sealed = NULL,
		pending_proxy_clear = true WHERE id = $1`, f.assetID)
	if l, _ = loadListingFor(ctx, pool, f.listingID, &vid); !l.Pending || l.Proxy != nil {
		t.Fatalf("cleared proxy %+v", l.Proxy)
	}

	// 换地址（kind 4）：待生效地址，代理沿用正式配置
	mustExec(t, pool, `UPDATE assets SET pending_kind = 4, pending_proxy_clear = false, pending_base_url = 'https://new.example.com/v1',
		pending_base_host = 'new.example.com', pending_base_port = 443 WHERE id = $1`, f.assetID)
	l, _ = loadListingFor(ctx, pool, f.listingID, &vid)
	if !l.Pending || l.BaseURL != "https://new.example.com/v1" || l.Proxy == nil || l.Proxy.Host != "proxy-a.example.net" {
		t.Fatalf("address change %+v proxy %+v", l.BaseURL, l.Proxy)
	}
	if l, _ = loadListing(ctx, pool, f.listingID); l.Pending || l.BaseURL != "https://relay.example.com" {
		t.Fatalf("loadListing must read formal %s", l.BaseURL)
	}
}

func TestCheckProxyAddress(t *testing.T) {
	ctx := context.Background()
	pub := proxyaddr.Policy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("93.184.216.34")}}}
	cases := []struct {
		pol  proxyaddr.Policy
		a    proxyaddr.Addr
		want string
	}{
		{pub, proxyaddr.Addr{Scheme: proxyaddr.HTTP, Host: "proxy.example.net", Port: 3128}, ""},
		{pub, proxyaddr.Addr{Scheme: proxyaddr.HTTP, Host: "10.0.0.1", Port: 3128}, ReasonProxyForbidden},
		{proxyaddr.Policy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}},
			proxyaddr.Addr{Scheme: proxyaddr.SOCKS5, Host: "rebind.example.net", Port: 1080}, ReasonProxyForbidden},
		{pub, proxyaddr.Addr{Scheme: proxyaddr.HTTP, Host: "proxy.example.net", Port: 22}, ReasonProxyInvalid},
		{pub, proxyaddr.Addr{Scheme: 9, Host: "proxy.example.net", Port: 3128}, ReasonProxyInvalid},
		{proxyaddr.Policy{Resolver: stubResolver{}}, proxyaddr.Addr{Scheme: proxyaddr.HTTPS, Host: "nx.example.net", Port: 443}, ReasonProxyUnresolved},
		{proxyaddr.Policy{DevHosts: map[string]bool{"devproxy": true}}, proxyaddr.Addr{Scheme: proxyaddr.HTTP, Host: "devproxy", Port: 3128}, ""},
	}
	for _, c := range cases {
		d, reason := checkProxy(ctx, c.pol, c.a)
		if reason != c.want {
			t.Errorf("%s: reason %q want %q (%v)", c.a.String(), reason, c.want, d)
		}
	}
	if d, _ := checkProxy(ctx, pub, proxyaddr.Addr{Scheme: proxyaddr.HTTP, Host: "proxy.example.net", Port: 3128, User: "-"}); d["auth_configured"] != true ||
		d["resolved_ips"].([]string)[0] != "93.184.216.34" {
		t.Fatalf("detail %v", d)
	}
}

// 换代理的变更验真（trigger=change、ScopeQuick）读待生效代理：新代理指向内网 → V0-2 失败（原因 proxy_forbidden）。
func TestChangeVerificationChecksPendingProxy(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	fp := &fakeProber{prices: f.prices}
	baselineForFake(t, pool, f.model, 0, 100000)
	s, _ := newTestService(t, pool, fp)
	s.ProxyPolicy = proxyaddr.Policy{Resolver: publicResolver}
	mustExec(t, pool, `UPDATE assets SET proxy_scheme = 1, proxy_host = 'proxy-a.example.net', proxy_port = 3128, proxy_sealed = '\x01' WHERE id = $1`, f.assetID)
	vid := newVersionRow(t, f, 1)
	mustExec(t, pool, `UPDATE assets SET pending_kind = 5, pending_version_id = $2, pending_proxy_scheme = 1, pending_proxy_host = '10.1.2.3',
		pending_proxy_port = 3128, pending_proxy_sealed = '\x02' WHERE id = $1`, f.assetID, vid)
	id, err := StartChangeVerification(ctx, pool, f.listingID, vid, f.sellerID, ChangeProxy)
	if err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r, err := getReport(ctx, pool, id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Scope != ScopeQuick || r.Verdict == nil || *r.Verdict != enum.VerdictFail {
		t.Fatalf("scope %v verdict %v", r.Scope, r.Verdict)
	}
	if g := r.Items.Groups[GroupAddress]; g.Status != StFail || g.Reason != ReasonProxyForbidden {
		t.Fatalf("address group %+v", g)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingListed {
		t.Fatal("变更验真失败不影响在售（旧配置继续服务）")
	}

	// 正式配置的代理是公网地址：抽检 / 重新验真（不带待生效版本）V0-2 通过，并在明细里带代理
	id2, err := Start(ctx, pool, StartInput{ListingID: f.listingID, Trigger: enum.TriggerManual, Scope: ScopeQuick, RequestedByType: enum.ActorSystem})
	if err != nil {
		t.Fatal(err)
	}
	runAll(t, s)
	r2, _ := getReport(ctx, pool, id2)
	if g := r2.Items.Groups[GroupAddress]; g.Status != StPass {
		t.Fatalf("formal proxy address group %+v", g)
	}
}

type reverseRT struct {
	urls   []string
	reason string
	status int
}

func (rt *reverseRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.urls = append(rt.urls, req.URL.String())
	h := http.Header{}
	if rt.reason != "" {
		h.Set("X-ST-Egress-Reason", rt.reason)
	}
	st := rt.status
	if st == 0 {
		st = 200
	}
	return &http.Response{StatusCode: st, Header: h, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func TestAddressRecheckWithProxy(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	f := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE assets SET base_url = 'https://relay.example.com/api', proxy_scheme = 2, proxy_host = 'proxy-a.example.net', proxy_port = 8443,
		proxy_sealed = '\x01', proxy_rev = 4 WHERE id = $1`, f.assetID)
	s, _ := newTestService(t, pool, &fakeProber{})
	rt := &reverseRT{}
	s.DirectTransport = rt
	s.ReverseBase = "http://127.0.0.1:14751"
	s.ProxyPolicy = proxyaddr.Policy{Resolver: publicResolver}
	if n, err := s.AddressRecheck(ctx); err != nil || n != 1 {
		t.Fatalf("recheck %d %v", n, err)
	}
	want := "http://127.0.0.1:14751/x/" + ids.Format(ids.Asset, f.assetID) + "/f4/api/v1/chat/completions" // 槽位段带 proxy_rev
	if len(rt.urls) != 1 || rt.urls[0] != want {
		t.Fatalf("经 egress 反代（f 槽位）：%v want %s", rt.urls, want)
	}
	if st, _, _, _ := f.listing(t); st != enum.ListingListed {
		t.Fatal("ok paused")
	}

	// egress 判代理连不上：只记 unreachable，不暂停（交给探活规则）
	mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now() - interval '25 hours'`)
	rt.reason, rt.status = "proxy_unreachable", 502
	if _, err := s.AddressRecheck(ctx); err != nil {
		t.Fatal(err)
	}
	var result int16
	_ = pool.QueryRow(ctx, `SELECT result FROM verification_address_checks WHERE asset_id = $1`, f.assetID).Scan(&result)
	if st, _, _, _ := f.listing(t); st != enum.ListingListed || result != addrUnreachable {
		t.Fatalf("proxy unreachable: listing %d result %d", st, result)
	}

	// egress 把上游 3xx 改写成 502（upstream_redirect）：与上游重定向同档，暂停
	mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now() - interval '25 hours'`)
	rt.reason = "upstream_redirect"
	if _, err := s.AddressRecheck(ctx); err != nil {
		t.Fatal(err)
	}
	if st, reason, _, _ := f.listing(t); st != enum.ListingPaused || reason != enum.PauseAddress {
		t.Fatalf("redirect via proxy: %d %s", st, reason)
	}

	// 代理地址解析到内网：不发请求，暂停（与上游地址不安全同档）
	f2 := newFixture(t, pool, enum.ListingListed, nil, nil)
	mustExec(t, pool, `UPDATE assets SET proxy_scheme = 1, proxy_host = 'evil-proxy.example.net', proxy_port = 3128, proxy_sealed = '\x01' WHERE id = $1`, f2.assetID)
	s.ProxyPolicy = proxyaddr.Policy{Resolver: stubResolver{addrs: []netip.Addr{netip.MustParseAddr("169.254.169.254")}}}
	mustExec(t, pool, `UPDATE verification_address_checks SET checked_at = now()`)
	n := len(rt.urls)
	if _, err := s.AddressRecheck(ctx); err != nil {
		t.Fatal(err)
	}
	if st, reason, _, _ := f2.listing(t); st != enum.ListingPaused || reason != enum.PauseAddress || len(rt.urls) != n {
		t.Fatalf("forbidden proxy: %d %s requests %d→%d", st, reason, n, len(rt.urls))
	}
	var detail *string
	_ = pool.QueryRow(ctx, `SELECT detail FROM verification_address_checks WHERE asset_id = $1`, f2.assetID).Scan(&detail)
	if detail == nil || *detail != ReasonProxyForbidden {
		t.Fatalf("detail %v", detail)
	}
}
