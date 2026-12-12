package asset_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/sealbox"
)

// 卖家自配出站代理：上架第一步配代理、发现任务经 egress 反代、
// 换代理三种情形（草稿直接改 / 审核中 409 / 在售走待生效 + 快速验真）、去掉代理、凭证不进响应与审计、
// deployment 的 api_base 随槽位切换、换代理后补充重提不复用旧报告。

const (
	proxyUser = "alice-user"
	proxyPass = "s3cret-proxy-pw"
)

// fakeEgress 模拟 egress 反代（ST_EGRESS_REVERSE_BASE_LOCAL）：记录请求路径（槽位段带路由版本号）；
// fail 非空时按 egress 的方式回 502 + X-ST-Egress-Reason。
type fakeEgress struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []egressHit
	fail string
}

type egressHit struct{ Path, Auth string }

func newFakeEgress(t *testing.T) *fakeEgress {
	fe := &fakeEgress{}
	fe.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fe.mu.Lock()
		fe.hits = append(fe.hits, egressHit{Path: r.URL.Path, Auth: r.Header.Get("Authorization")})
		fail := fe.fail
		fe.mu.Unlock()
		if fail != "" {
			w.Header().Set("X-ST-Egress-Reason", fail)
			http.Error(w, "egress reverse: "+fail, http.StatusBadGateway)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/v1/models") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-4o-2024-08-06"}]}`))
	}))
	t.Cleanup(fe.srv.Close)
	return fe
}

func (fe *fakeEgress) last() egressHit {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	if len(fe.hits) == 0 {
		return egressHit{}
	}
	return fe.hits[len(fe.hits)-1]
}

func (fe *fakeEgress) count() int {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	return len(fe.hits)
}

func (fe *fakeEgress) setFail(r string) {
	fe.mu.Lock()
	fe.fail = r
	fe.mu.Unlock()
}

// proxyKit 是配了 egress 公钥与反代地址的测试环境；返回能解封的私钥（扮演 egress）。
func proxyKit(t *testing.T) (*testkit.Kit, *sealbox.Keyring, *fakeEgress) {
	k := newKit(t)
	priv, pub, err := sealbox.GenerateKey("t1")
	if err != nil {
		t.Fatal(err)
	}
	kr, err := sealbox.ParseKeyring(priv)
	if err != nil {
		t.Fatal(err)
	}
	fe := newFakeEgress(t)
	k.D.Config.EgressSealPublic = pub
	k.D.Config.EgressReverseBaseLocal = fe.srv.URL
	k.D.Config.EgressReverseBaseEngine = "http://egress:4751"
	asset.SetDevProxyHosts(map[string]bool{"devproxy": true})
	t.Cleanup(func() { asset.SetDevProxyHosts(nil) })
	return k, kr, fe
}

type proxyCols struct {
	Scheme  *int16
	Host    *string
	Port    *int
	UserSet bool
	Sealed  []byte
	Rev     int
	PKind   *int16
	PScheme *int16
	PHost   *string
	PSealed []byte
	PClear  bool
}

func readProxyCols(t *testing.T, k *testkit.Kit, assetID int64) proxyCols {
	t.Helper()
	var c proxyCols
	if err := k.D.DB.QueryRow(context.Background(), `SELECT proxy_scheme, proxy_host, proxy_port, proxy_user_set, proxy_sealed, proxy_rev,
		pending_kind, pending_proxy_scheme, pending_proxy_host, pending_proxy_sealed, pending_proxy_clear FROM assets WHERE id = $1`, assetID).
		Scan(&c.Scheme, &c.Host, &c.Port, &c.UserSet, &c.Sealed, &c.Rev, &c.PKind, &c.PScheme, &c.PHost, &c.PSealed, &c.PClear); err != nil {
		t.Fatal(err)
	}
	return c
}

// openSealed 扮演 egress 解封，确认密文确实是这份代理配置、且绑定了资产。
func openSealed(t *testing.T, kr *sealbox.Keyring, assetID int64, sealed []byte) proxyaddr.Addr {
	t.Helper()
	pt, err := kr.Open(sealed, proxyaddr.SealAAD(ids.Format(ids.Asset, assetID)))
	if err != nil {
		t.Fatalf("egress 解不开：%v", err)
	}
	a, err := proxyaddr.ParseSecret(pt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kr.Open(sealed, proxyaddr.SealAAD(ids.Format(ids.Asset, assetID+1))); err == nil {
		t.Fatal("密文挪到别的资产上不应解得开")
	}
	return a
}

// noSecrets 断言凭证没有出现在响应、审计与资产版本快照里。
func noSecrets(t *testing.T, k *testkit.Kit, bodies ...[]byte) {
	t.Helper()
	for _, b := range bodies {
		if strings.Contains(string(b), proxyPass) || strings.Contains(string(b), proxyUser) {
			t.Fatalf("响应里出现了代理凭证：%s", b)
		}
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE COALESCE(before::text, '') || COALESCE(after::text, '') LIKE ANY ($1)`,
		[]string{"%" + proxyPass + "%", "%" + proxyUser + "%"}); n != 0 {
		t.Fatalf("审计里出现了代理凭证：%d 条", n)
	}
	if n := k.Count(`SELECT count(*) FROM asset_versions WHERE snapshot::text LIKE ANY ($1)`, []string{"%" + proxyPass + "%", "%" + proxyUser + "%"}); n != 0 {
		t.Fatalf("资产版本快照里出现了代理凭证：%d 条", n)
	}
}

func TestProxyQuickProbeAndDiscovery(t *testing.T) {
	k, kr, fe := proxyKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-proxy-1")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)

	// 代理地址准入：内网、端口、类型不对 → 400，文案不回显输入（里面可能有密码）
	for _, bad := range []map[string]any{
		{"url": "http://u:pw-leak-1@10.0.0.1:3128"},
		{"url": "http://u:pw-leak-1@203.0.113.10:22"},
		{"url": "socks4://u:pw-leak-1@devproxy:1080"},
		{"url": "http://devproxy:3128", "host": "x"},
		{"scheme": "http", "host": "localhost", "port": 3128, "username": "u", "password": "pw-leak-1"},
	} {
		r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-proxy-1", "proxy": bad})
		if r.Status != 400 || strings.Contains(string(r.Body), "pw-leak") {
			t.Fatalf("bad proxy %v: %d %s", bad, r.Status, r.Body)
		}
	}
	if k.Count(`SELECT count(*) FROM assets`) != 0 {
		t.Fatal("代理不合规时不应建资产")
	}

	// 第一步带代理：封装存库，响应只给类型、主机、端口与「已配置账号」
	r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-proxy-1",
		"proxy": map[string]any{"url": "http://" + proxyUser + ":" + proxyPass + "@devproxy:3128"}})
	if r.Status != 200 {
		t.Fatalf("probe %d %s", r.Status, r.Body)
	}
	var p struct {
		AssetID string           `json:"asset_id"`
		TaskID  string           `json:"task_id"`
		Proxy   *asset.ProxyView `json:"proxy"`
	}
	r.Decode(t, &p)
	if p.Proxy == nil || p.Proxy.Scheme != enum.ProxyScheme(enum.ProxyHTTP) || p.Proxy.Host != "devproxy" || p.Proxy.Port != 3128 || !p.Proxy.AuthConfigured {
		t.Fatalf("proxy view %s", r.Body)
	}
	aid := mustAsset(t, p.AssetID)
	c := readProxyCols(t, k, aid)
	if c.Scheme == nil || *c.Scheme != enum.ProxyHTTP || *c.Host != "devproxy" || *c.Port != 3128 || !c.UserSet || c.Rev != 1 || len(c.Sealed) == 0 {
		t.Fatalf("cols %+v", c)
	}
	if got := openSealed(t, kr, aid, c.Sealed); got.User != proxyUser || got.Pass != proxyPass || got.Host != "devproxy" || got.Port != 3128 {
		t.Fatalf("sealed %+v", got.String())
	}
	if k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'asset.create' AND after->>'proxy' = 'http://devproxy:3128 (auth)'`) != 1 {
		t.Fatal("审计应记脱敏的代理")
	}

	// 发现任务经 egress 反代（f 槽位 + 路由版本号 proxy_rev + 上游 base 的路径）；不走直连
	if err := asset.RunDiscovery(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	fe.mu.Lock()
	h := fe.hits[0] // 第一次是按资产协议（OpenAI）的模型列表请求；第二次顺带探测 Anthropic 原生（x-api-key）
	fe.mu.Unlock()
	if h.Path != "/x/"+p.AssetID+"/f1/v1/models" || h.Auth != "Bearer sk-proxy-1" {
		t.Fatalf("egress hit %+v", h)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+p.TaskID, nil)
	if res := r.M(t)["result"].(map[string]any); res["connectivity"] != "pass" || res["model_count"].(float64) != 1 {
		t.Fatalf("discovery %s", r.Body)
	}

	// 经代理失败：egress 回原因码 → 卖家看到代理类错误（固定文案）
	fe.setFail("proxy_auth_failed")
	r = s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-proxy-1", "asset_id": p.AssetID})
	if r.Status != 200 {
		t.Fatalf("reprobe %d %s", r.Status, r.Body)
	}
	if !strings.Contains(string(r.Body), `"host":"devproxy"`) {
		t.Fatalf("不传 proxy 的重新检测应沿用原代理：%s", r.Body)
	}
	tid := r.M(t)["task_id"].(string)
	if err := asset.RunDiscovery(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+tid, nil)
	res := r.M(t)["result"].(map[string]any)
	if res["connectivity"] != "fail" || res["error_category"] != "proxy_failed" || !strings.Contains(res["error_message"].(string), "账号或密码") {
		t.Fatalf("proxy failure %s", r.Body)
	}
	if c := readProxyCols(t, k, aid); c.Rev != 1 {
		t.Fatalf("沿用代理时 rev 不变：%d", c.Rev)
	}
	fe.setFail("")

	// 资产详情：代理视图 + 近 24 小时代理失败统计（egress 按路由写 asset_id、槽位与版本号）。
	// 只算 f 槽位、版本号等于当前 proxy_rev（1）的记录：p 槽位（待生效新代理）、别的版本号（换下来的旧代理）、没带槽位的旧记录都不算（审查问题 5）
	k.Exec(`INSERT INTO egress_denied_logs (id, host, reason, asset_id, route_slot, route_rev, created_at) VALUES
		($1, 'api.example.com', 'proxy_auth_failed', $2, 1, 1, now() - interval '2 hours'),
		($3, 'api.example.com', 'proxy_unreachable', $2, 1, 1, now() - interval '1 hour'), ($4, 'api.example.com', 'proxy_refused', $2, 1, 1, now() - interval '30 hours'),
		($5, 'api.example.com', 'host_not_allowed', $2, 1, 1, now()),
		($6, 'api.example.com', 'proxy_auth_failed', $2, 2, 123, now() - interval '10 minutes'),
		($7, 'api.example.com', 'proxy_refused', $2, 1, 0, now() - interval '10 minutes'),
		($8, 'api.example.com', 'proxy_refused', $2, NULL, NULL, now() - interval '10 minutes')`,
		ids.New(), aid, ids.New(), ids.New(), ids.New(), ids.New(), ids.New(), ids.New())
	r = s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil)
	var det struct {
		Proxy *asset.ProxyView `json:"proxy"`
	}
	r.Decode(t, &det)
	if det.Proxy == nil || det.Proxy.Failures24h == nil || *det.Proxy.Failures24h != 2 || det.Proxy.LastFailure == nil || *det.Proxy.LastFailure != "proxy_unreachable" {
		t.Fatalf("detail proxy %s", r.Body)
	}
	ops := k.Staff(enum.RoleOperator)
	r = ops.Do("GET", "/api/admin/assets/"+p.AssetID, nil)
	if r.Status != 200 || !strings.Contains(string(r.Body), `"failures_24h":2`) || !strings.Contains(string(r.Body), `"auth_configured":true`) {
		t.Fatalf("admin asset %d %s", r.Status, r.Body)
	}
	if r := ops.Do("GET", "/api/admin/assets", nil); r.Status != 200 || !strings.Contains(string(r.Body), `"host":"devproxy"`) {
		t.Fatalf("admin assets %d %s", r.Status, r.Body)
	}

	// 重新检测传 null：去掉代理（rev 递增），发现任务直连，不再经 egress
	n := fe.count()
	r = s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-proxy-1", "asset_id": p.AssetID, "proxy": nil})
	if r.Status != 200 || !strings.Contains(string(r.Body), `"proxy":null`) {
		t.Fatalf("clear %d %s", r.Status, r.Body)
	}
	if c := readProxyCols(t, k, aid); c.Scheme != nil || c.Sealed != nil || c.UserSet || c.Rev != 2 {
		t.Fatalf("cleared cols %+v", c)
	}
	if err := asset.RunDiscovery(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if fe.count() != n {
		t.Fatal("去掉代理后不应再经 egress")
	}

	// 官方端点也允许配代理（直挂官方 Key 需要境外出口是主要场景）
	k.Exec(`INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, status) VALUES ($1, 'OpenAI', '127.0.0.1', 1, 'https://127.0.0.1/v1', 'openai', $2)`,
		ids.New(), enum.EndpointEnabled)
	r = s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-official-2",
		"proxy": map[string]any{"scheme": "socks5h", "host": "devproxy", "port": 1080}})
	if r.Status != 200 || r.M(t)["source_tag"] != "official" || !strings.Contains(string(r.Body), `"scheme":"socks5"`) ||
		!strings.Contains(string(r.Body), `"auth_configured":false`) {
		t.Fatalf("official with proxy %d %s", r.Status, r.Body)
	}

	// 没配 egress 公钥：平台未开放代理（503），不建资产
	k.D.Config.EgressSealPublic = ""
	if r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"base_url": base, "api_key": "sk-3",
		"proxy": map[string]any{"url": "http://devproxy:3128"}}); r.Status != 503 {
		t.Fatalf("no seal key %d %s", r.Status, r.Body)
	}
	noSecrets(t, k)
}

func TestChangeProxyFlows(t *testing.T) {
	k, kr, fe := proxyKit(t)
	ctx := context.Background()
	s := k.Seller(enum.KYCEnterprise)
	setProxy := func(assetExt string, proxy any) (int, map[string]any, []byte) {
		r := s.Do("PUT", "/api/console/sell/assets/"+assetExt+"/proxy", map[string]any{"proxy": proxy})
		var m map[string]any
		_ = json.Unmarshal(r.Body, &m)
		return r.Status, m, r.Body
	}
	withAuth := map[string]any{"scheme": "https", "host": "devproxy", "port": 3129, "username": proxyUser, "password": proxyPass}

	// 草稿资产：直接改并重新检测（经新代理）
	srv := fakeUpstream(t, "sk-cp")
	base := devHost(t, srv)
	p := quickAsset(t, k, s, base, "sk-cp")
	draft := mustAsset(t, p.AssetID)
	if st, _, _ := setProxy(p.AssetID, nil); st != 400 {
		t.Fatalf("没有代理时去掉代理应 400：%d", st)
	}
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/proxy", map[string]any{}); r.Status != 400 {
		t.Fatalf("缺 proxy 字段应 400：%d", r.Status)
	}
	st, m, body := setProxy(p.AssetID, withAuth)
	if st != 200 || m["mode"] != "direct" || m["task_id"] == nil || m["proxy"] == nil {
		t.Fatalf("draft direct %d %s", st, body)
	}
	if c := readProxyCols(t, k, draft); c.Scheme == nil || *c.Scheme != enum.ProxyHTTPS || c.Rev != 1 || c.PKind != nil {
		t.Fatalf("draft cols %+v", c)
	}
	if err := asset.RunDiscovery(ctx, k.D); err != nil {
		t.Fatal(err)
	}
	if h := fe.last(); h.Path != "/x/"+p.AssetID+"/f1/v1/models" {
		t.Fatalf("重新检测应经新代理：%+v", h)
	}
	noSecrets(t, k, body)

	// 审核中：409
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}}); r.Status != 200 {
		t.Fatalf("put %d %s", r.Status, r.Body)
	}
	if r := s.Do("POST", "/api/console/sell/assets/"+p.AssetID+"/submit", map[string]any{"accept_terms": true}); r.Status != 200 {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	if st, _, body := setProxy(p.AssetID, nil); st != 409 {
		t.Fatalf("审核中应 409：%d %s", st, body)
	}

	// 在售资产：待生效 + 快速验真（不需要人工），验真流量走 p 槽位、正式流量照旧
	f := k.Listing(s.ID, "relay.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-time.Hour))
	ext := ids.Format(ids.Asset, f.AssetID)
	st, m, body = setProxy(ext, map[string]any{"url": "socks5://" + proxyUser + ":" + proxyPass + "@devproxy:1080"})
	if st != 200 || m["mode"] != "pending" || m["asset_version_id"] == nil || len(m["review_ids"].([]any)) != 1 {
		t.Fatalf("live pending %d %s", st, body)
	}
	c := readProxyCols(t, k, f.AssetID)
	if c.Scheme != nil || c.PKind == nil || *c.PKind != enum.ReviewProxyChange || c.PScheme == nil || *c.PScheme != enum.ProxySOCKS5 || len(c.PSealed) == 0 || c.Rev != 0 {
		t.Fatalf("pending cols %+v", c)
	}
	if got := openSealed(t, kr, f.AssetID, c.PSealed); got.Scheme != proxyaddr.SOCKS5 || got.Pass != proxyPass {
		t.Fatalf("pending sealed %s", got.String())
	}
	if k.Count(`SELECT count(*) FROM listing_reviews WHERE listing_id = $1 AND type = $2 AND status = $3`, f.ListingID, enum.ReviewProxyChange, enum.ReviewAwaitVerify) != 1 {
		t.Fatal("proxy_change 审核单")
	}
	if k.Count(`SELECT count(*) FROM verification_reports WHERE listing_id = $1 AND trigger = $2 AND scope = 2`, f.ListingID, enum.TriggerChange) != 1 {
		t.Fatal("换代理走快速验真（ScopeQuick）")
	}
	if st, _, _ := setProxy(ext, nil); st != 409 {
		t.Fatal("同一资产同时只允许一个待生效变更")
	}
	// 卖家详情：待生效变更里有新代理
	if r := s.Do("GET", "/api/console/sell/assets/"+ext, nil); !strings.Contains(string(r.Body), `"kind":"proxy_change"`) ||
		!strings.Contains(string(r.Body), `"scheme":"socks5"`) {
		t.Fatalf("detail pending %s", r.Body)
	}
	// egress 路由：只有 p 槽位（正式配置没有代理），版本号 = pending_version_id
	pv0 := pendingVer(t, k, f.AssetID)
	routes := egressRoutes(t, k)
	if rt, ok := routes[ext+"/p"+pv0]; !ok || rt.Origin != "https://relay.example.com:443" {
		t.Fatalf("routes %+v", routes)
	}
	for key := range routes {
		if strings.HasPrefix(key, ext+"/f") {
			t.Fatal("正式配置没有代理，不应有 f 槽位")
		}
	}
	// deployment：验真走 p 槽位（地址带版本号），正式仍直连
	l, _ := asset.GetListing(ctx, k.D.DB, f.ListingID, false)
	a, _ := asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if dep, err := asset.BuildSpecForTest(ctx, k.D, l, a, true, []byte("k")); err != nil || dep.LiteLLMParams.APIBase != "http://egress:4751/x/"+ext+"/p"+pv0+"/v1" {
		t.Fatalf("verify api_base %q %v", dep.LiteLLMParams.APIBase, err)
	}
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, false, []byte("k")); dep.LiteLLMParams.APIBase != "https://relay.example.com/v1" {
		t.Fatalf("formal api_base %q", dep.LiteLLMParams.APIBase)
	}

	// 快速验真通过 → 自动切换：待生效代理搬到正式列、proxy_rev + 1、挂牌入队 deployment.upsert
	outboxBefore := k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1 AND kind = 'deployment.upsert'`, ids.Format(ids.Listing, f.ListingID))
	simulateVerdict(t, k, f.ListingID, enum.VerdictPass, false)
	c = readProxyCols(t, k, f.AssetID)
	if c.Scheme == nil || *c.Scheme != enum.ProxySOCKS5 || !c.UserSet || c.Rev != 1 || c.PKind != nil || c.PSealed != nil || c.PScheme != nil {
		t.Fatalf("applied cols %+v", c)
	}
	if got := openSealed(t, kr, f.AssetID, c.Sealed); got.User != proxyUser {
		t.Fatal("搬列后正式密文照样解得开（AAD 不区分槽位）")
	}
	if k.Count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1 AND kind = 'deployment.upsert'`, ids.Format(ids.Listing, f.ListingID)) <= outboxBefore {
		t.Fatal("切换后应入队 deployment.upsert（api_base 变化）")
	}
	l, _ = asset.GetListing(ctx, k.D.DB, f.ListingID, false)
	a, _ = asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if l.Status != enum.ListingListed {
		t.Fatal("换代理期间挂牌保持在售")
	}
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, false, []byte("k")); dep.LiteLLMParams.APIBase != "http://egress:4751/x/"+ext+"/f1/v1" {
		t.Fatalf("formal api_base after apply %q", dep.LiteLLMParams.APIBase)
	}
	if rt, ok := egressRoutes(t, k)[ext+"/f1"]; !ok || rt.Rev != 1 {
		t.Fatal("生效后有 f 槽位")
	}
	if k.Count(`SELECT count(*) FROM egress_retired_routes WHERE asset_id = $1`, f.AssetID) != 0 {
		t.Fatal("原来没有代理，不留过渡期路由")
	}

	// 审查问题 1：换代理验真失败放弃后马上再提交，新的待生效变更版本号不同（pending_version_id），
	// api_base 与 p 路由都跟着变；egress 不会命中缓存里上一次（已放弃）的 p 路由
	if st, _, body := setProxy(ext, withAuth); st != 200 {
		t.Fatalf("change again %d %s", st, body)
	}
	pv1 := pendingVer(t, k, f.AssetID)
	a, _ = asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, true, []byte("k")); dep.LiteLLMParams.APIBase != "http://egress:4751/x/"+ext+"/p"+pv1+"/v1" {
		t.Fatalf("verify api_base %q", dep.LiteLLMParams.APIBase)
	}
	simulateVerdict(t, k, f.ListingID, enum.VerdictFail, false)
	if c := readProxyCols(t, k, f.AssetID); c.Rev != 1 || c.PKind != nil {
		t.Fatalf("discard keeps rev %+v", c)
	}
	if st, _, body := setProxy(ext, withAuth); st != 200 {
		t.Fatalf("resubmit %d %s", st, body)
	}
	pv2 := pendingVer(t, k, f.AssetID)
	routes = egressRoutes(t, k)
	if _, ok := routes[ext+"/p"+pv2]; pv2 == pv1 || !ok {
		t.Fatalf("再提交的 p 路由版本号应不同：%s %s %+v", pv1, pv2, routes)
	}
	if _, ok := routes[ext+"/p"+pv1]; ok {
		t.Fatal("已放弃的 p 路由不应还在表里")
	}
	a, _ = asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, true, []byte("k")); dep.LiteLLMParams.APIBase != "http://egress:4751/x/"+ext+"/p"+pv2+"/v1" {
		t.Fatalf("verify api_base after resubmit %q", dep.LiteLLMParams.APIBase)
	}
	// 待生效新代理的失败只算在待生效视图下，不算到正式代理名下（审查问题 5）
	k.Exec(`INSERT INTO egress_denied_logs (id, host, reason, asset_id, route_slot, route_rev, created_at) VALUES
		($1, 'relay.example.com', 'proxy_auth_failed', $2, 2, $3, now()), ($4, 'relay.example.com', 'proxy_auth_failed', $2, 2, $5, now())`,
		ids.New(), f.AssetID, mustInt(t, pv2), ids.New(), mustInt(t, pv1))
	var det struct {
		Proxy   *asset.ProxyView `json:"proxy"`
		Pending *struct {
			Proxy *asset.ProxyView `json:"proxy"`
		} `json:"pending_change"`
	}
	s.Do("GET", "/api/console/sell/assets/"+ext, nil).Decode(t, &det)
	if det.Proxy == nil || det.Proxy.Failures24h == nil || *det.Proxy.Failures24h != 0 {
		t.Fatalf("正式代理不应计入待生效代理的失败：%+v", det.Proxy)
	}
	if det.Pending == nil || det.Pending.Proxy == nil || det.Pending.Proxy.Failures24h == nil || *det.Pending.Proxy.Failures24h != 1 {
		t.Fatalf("待生效代理只算本次变更的失败：%+v", det.Pending)
	}
	simulateVerdict(t, k, f.ListingID, enum.VerdictFail, false)

	// 审查问题 2（情形 2）：配了代理的资产换地址生效 → proxy_rev + 1，正式 api_base 换成新版本号；
	// 旧版本号的 f 路由（旧 origin、旧 base_path）留作过渡期路由
	asset.SetTestResolver(fakeDNS{"relay.example.com": "93.184.216.34"})
	t.Cleanup(func() { asset.SetTestResolver(nil) })
	if r := s.Do("POST", "/api/console/sell/assets/"+ext+"/change-base-url", map[string]any{"base_url": "https://relay.example.com/api/v1"}); r.Status != 200 ||
		r.M(t)["full_review"] == true {
		t.Fatalf("change base url %d %s", r.Status, r.Body)
	}
	if rt, ok := egressRoutes(t, k)[ext+"/p"+pendingVer(t, k, f.AssetID)]; !ok || rt.BasePath != "/api/v1" {
		t.Fatal("换地址的待生效变更沿用正式代理走 p 槽位、origin 取新地址")
	}
	simulateVerdict(t, k, f.ListingID, enum.VerdictPass, false)
	if c := readProxyCols(t, k, f.AssetID); c.Rev != 2 || c.Scheme == nil {
		t.Fatalf("换地址生效后 proxy_rev 应加一：%+v", c)
	}
	a, _ = asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, false, []byte("k")); dep.LiteLLMParams.APIBase != "http://egress:4751/x/"+ext+"/f2/api/v1" {
		t.Fatalf("formal api_base after base url change %q", dep.LiteLLMParams.APIBase)
	}
	routes = egressRoutes(t, k)
	if rt, ok := routes[ext+"/f2"]; !ok || rt.BasePath != "/api/v1" {
		t.Fatalf("新 f 路由 %+v", routes)
	}
	if rt, ok := routes[ext+"/f1"]; !ok || rt.BasePath != "" { // 旧地址 https://relay.example.com（没有路径）
		t.Fatalf("旧 f 路由应留作过渡期路由 %+v", routes)
	}

	// 去掉代理：待生效「去掉」→ 没有 p 槽位，验真直连；验真失败 → 放弃，原代理继续服务
	st, m, body = setProxy(ext, nil)
	if st != 200 || m["mode"] != "pending" || m["proxy_cleared"] != true {
		t.Fatalf("clear pending %d %s", st, body)
	}
	if c := readProxyCols(t, k, f.AssetID); !c.PClear || c.PSealed != nil || c.Scheme == nil {
		t.Fatalf("clear cols %+v", c)
	}
	for key := range egressRoutes(t, k) {
		if strings.HasPrefix(key, ext+"/p") {
			t.Fatal("去掉代理的待生效配置不走代理，不应有 p 槽位")
		}
	}
	a, _ = asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, true, []byte("k")); dep.LiteLLMParams.APIBase != "https://relay.example.com/api/v1" {
		t.Fatalf("clear verify api_base %q", dep.LiteLLMParams.APIBase)
	}
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, false, []byte("k")); dep.LiteLLMParams.APIBase != "http://egress:4751/x/"+ext+"/f2/api/v1" {
		t.Fatalf("clear pending keeps formal proxy %q", dep.LiteLLMParams.APIBase)
	}
	simulateVerdict(t, k, f.ListingID, enum.VerdictFail, false)
	if c := readProxyCols(t, k, f.AssetID); c.PKind != nil || c.PClear || c.Scheme == nil || c.Rev != 2 {
		t.Fatalf("discarded cols %+v", c)
	}
	// 再去掉一次并通过：正式列清空、rev + 1
	if st, _, body := setProxy(ext, nil); st != 200 {
		t.Fatalf("clear again %d %s", st, body)
	}
	simulateVerdict(t, k, f.ListingID, enum.VerdictPass, false)
	if c := readProxyCols(t, k, f.AssetID); c.Scheme != nil || c.Sealed != nil || c.UserSet || c.Rev != 3 || c.PKind != nil {
		t.Fatalf("cleared cols %+v", c)
	}
	// 审查问题 2（情形 1）：在售资产去掉代理生效后，正式 deployment 改回直连；但 LiteLLM 多进程切换完成前，
	// 旧地址 /x/<资产>/f2 的正式流量仍有路由（过渡期），不会 404
	a, _ = asset.GetAsset(ctx, k.D.DB, f.AssetID, false)
	if dep, _ := asset.BuildSpecForTest(ctx, k.D, l, a, false, []byte("k")); dep.LiteLLMParams.APIBase != "https://relay.example.com/api/v1" {
		t.Fatalf("formal api_base after clear %q", dep.LiteLLMParams.APIBase)
	}
	routes = egressRoutes(t, k)
	if rt, ok := routes[ext+"/f2"]; !ok || rt.BasePath != "/api/v1" || rt.Origin != "https://relay.example.com:443" {
		t.Fatalf("去掉代理后旧 f 路由应保留过渡期：%+v", routes)
	}
	if _, ok := routes[ext+"/f3"]; ok {
		t.Fatal("去掉代理后不应有新的 f 路由")
	}
	// 过渡期：至少 10 分钟；挂牌引擎同步没追上时顺延；追上后过期；最长 1 小时
	k.Clock.Advance(11 * time.Minute)
	if _, ok := egressRoutes(t, k)[ext+"/f2"]; !ok {
		t.Fatal("引擎同步没追上时过渡期路由应顺延")
	}
	k.Exec(`UPDATE listings SET engine_synced_version = version WHERE asset_id = $1`, f.AssetID)
	if _, ok := egressRoutes(t, k)[ext+"/f2"]; ok {
		t.Fatal("引擎同步追上且过了最短保留期，过渡期路由应下架")
	}
	k.Exec(`UPDATE listings SET engine_synced_version = 0 WHERE asset_id = $1`, f.AssetID)
	if _, ok := egressRoutes(t, k)[ext+"/f2"]; !ok {
		t.Fatal("同步落后时仍在最长保留期内")
	}
	k.Clock.Advance(time.Hour)
	if _, ok := egressRoutes(t, k)[ext+"/f2"]; ok {
		t.Fatal("超过最长保留期应下架")
	}
	if k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'asset.proxy_change' AND object_id = $1`, ext) != 5 {
		t.Fatal("每次换代理写一条审计")
	}
	if k.Count(`SELECT count(*) FROM asset_versions WHERE asset_id = $1 AND snapshot->>'change' = 'proxy_change'`, f.AssetID) != 5 {
		t.Fatal("每次换代理生成一个资产版本")
	}
	noSecrets(t, k, body)
}

// 换过代理（含去掉）后补充重提：接入配置变了，不能复用换代理前的验真报告。
func TestProxyChangeBlocksReportReuse(t *testing.T) {
	k, _, _ := proxyKit(t)
	srv := fakeUpstream(t, "sk-ru")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-ru")
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{
		map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}}}); r.Status != 200 {
		t.Fatal(r.Status)
	}
	sub := "/api/console/sell/assets/" + p.AssetID + "/submit"
	r := s.Do("POST", sub, map[string]any{"accept_terms": true})
	l := lid(t, r.M(t)["listings"].([]any)[0].(map[string]any)["listing_id"].(string))
	simulateVerdict(t, k, l, enum.VerdictPass, false)
	rv, _ := activeReview(t, k, l)
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("POST", "/api/admin/reviews/"+rv+"/request-info", map[string]any{"opinion": "请补充"}); r.Status != 200 {
		t.Fatalf("request-info %d %s", r.Status, r.Body)
	}
	// 待补充（草稿）期间配了代理：直接改并重新检测
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/proxy", map[string]any{"proxy": map[string]any{"url": "http://devproxy:3128"}}); r.Status != 200 {
		t.Fatalf("proxy %d %s", r.Status, r.Body)
	}
	if err := asset.RunDiscovery(context.Background(), k.D); err != nil {
		t.Fatal(err)
	}
	r = s.Do("POST", sub, map[string]any{"accept_terms": true})
	if r.Status != 200 || !strings.Contains(string(r.Body), `"reused_report":false`) {
		t.Fatalf("换代理后不应复用报告：%d %s", r.Status, r.Body)
	}
}

type routeOut struct {
	Origin   string `json:"origin"`
	BasePath string `json:"base_path"`
	Rev      int64  `json:"rev"`
}

// pendingVer 返回资产的 pending_version_id（p 槽位的路由版本号）的十进制串。
func pendingVer(t *testing.T, k *testkit.Kit, assetID int64) string {
	t.Helper()
	var v *int64
	if err := k.D.DB.QueryRow(context.Background(), `SELECT pending_version_id FROM assets WHERE id = $1`, assetID).Scan(&v); err != nil || v == nil {
		t.Fatalf("pending_version_id: %v %v", v, err)
	}
	return strconv.FormatInt(*v, 10)
}

func mustInt(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func egressRoutes(t *testing.T, k *testkit.Kit) map[string]routeOut {
	t.Helper()
	r := k.Anon().Do("GET", "/internal/egress/routes", nil)
	if r.Status != 200 {
		t.Fatalf("routes %d %s", r.Status, r.Body)
	}
	var body struct {
		Routes []struct {
			Asset, Slot string
			routeOut
		} `json:"routes"`
	}
	r.Decode(t, &body)
	out := map[string]routeOut{} // 键：资产/槽位段（如 ast_…/f3、ast_…/p123）
	for _, x := range body.Routes {
		out[x.Asset+"/"+x.Slot+strconv.FormatInt(x.Rev, 10)] = x.routeOut
	}
	return out
}
