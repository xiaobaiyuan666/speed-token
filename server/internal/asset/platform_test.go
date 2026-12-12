package asset_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing/upcost"
)

const sub2Token = "tok-sub2-access-very-secret"

// fakeSub2 是最小的 Sub2API：设置公开接口（识别）、可用分组、建 Key、/v1/models（分组 Key 鉴权）。
type fakeSub2 struct {
	mu     sync.Mutex
	srv    *httptest.Server
	seq    int
	tokens []string // 收到的访问令牌（只为断言令牌只用于上游）
}

func newFakeSub2(t *testing.T) *fakeSub2 {
	f := &fakeSub2{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch r.URL.Path {
		case "/api/v1/settings/public":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"site_name":"Mock Sub2API"}}`))
		case "/api/v1/groups/available":
			f.mu.Lock()
			f.tokens = append(f.tokens, bearer)
			f.mu.Unlock()
			if bearer != sub2Token {
				w.WriteHeader(401)
				_, _ = w.Write([]byte(`{"code":401,"message":"token expired at 10.0.0.9"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":[
				{"id":1,"name":"Claude-Max【满血】","description":"官方直供 10.0.0.9","platform":"anthropic","rate_multiplier":1.3},
				{"id":2,"name":"ChatGPT-Pro","description":"","platform":"openai","rate_multiplier":0.15},
				{"id":3,"name":"Gemini","platform":"gemini","rate_multiplier":1}]}`))
		case "/api/v1/keys":
			if r.Method != http.MethodPost || bearer != sub2Token {
				w.WriteHeader(401)
				return
			}
			var in struct {
				Name    string `json:"name"`
				GroupID int64  `json:"group_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			f.mu.Lock()
			f.seq++
			n := f.seq
			f.mu.Unlock()
			if in.GroupID == 99 {
				w.WriteHeader(500)
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"id":` + itoaT(n) + `,"key":"sk-sub2-g` + itoaT(int(in.GroupID)) + `-` + itoaT(n) + `","name":"` + in.Name + `"}}`))
		case "/v1/models":
			key := bearer
			if key == "" {
				key = r.Header.Get("X-Api-Key")
			}
			if !strings.HasPrefix(key, "sk-sub2-") && !strings.HasPrefix(key, "sk-manual-") {
				w.WriteHeader(401)
				return
			}
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"claude-sonnet-4-20250514"},{"id":"gpt-4o-2024-08-06"},{"id":"my-custom-model"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func itoaT(n int) string { b, _ := json.Marshal(n); return string(b) }

func devHosts(t *testing.T, srvs ...*httptest.Server) {
	m := map[string]string{}
	for _, s := range srvs {
		m[strings.TrimPrefix(s.URL, "http://")] = ""
	}
	asset.SetDevHosts(m)
	t.Cleanup(func() { asset.SetDevHosts(nil) })
}

func runDiscovery(t *testing.T, k *testkit.Kit) {
	t.Helper()
	for i := 0; i < 5; i++ {
		if err := asset.RunDiscovery(context.Background(), k.D); err != nil {
			t.Fatal(err)
		}
	}
}

func m(t *testing.T, r testkit.Resp, status int) map[string]any {
	t.Helper()
	if r.Status != status {
		t.Fatalf("status %d want %d: %s", r.Status, status, r.Body)
	}
	return r.M(t)
}

func TestPlatformImportMethodB(t *testing.T) {
	k := newKit(t)
	f := newFakeSub2(t)
	devHosts(t, f.srv)
	base := f.srv.URL
	s := k.Seller(enum.KYCEnterprise)
	k.Exec(`UPDATE models_catalog SET cost_basis_usd_in = 3000000, cost_basis_usd_out = 15000000, cost_basis_source = '官网', cost_basis_date = '2026-11-20'
		WHERE model_code = 'claude-sonnet-4'`)
	k.Exec(`UPDATE models_catalog SET cost_basis_usd_in = 2500000, cost_basis_usd_out = 10000000, cost_basis_usd_cache_read = 1250000,
		cost_basis_usd_cache_write = 2500000, cost_basis_source = '官网', cost_basis_date = '2026-11-20' WHERE model_code = 'gpt-4o'`)

	// 第一步：校验
	for _, bad := range []map[string]any{
		{"name": "DemoCloud", "base_url": base, "recharge_fx": "1", "sync_consent": true},                                               // 加价必填
		{"name": "DemoCloud", "base_url": base, "recharge_fx": "0", "markup_percent": "10", "sync_consent": true},                       // 汇率 > 0
		{"name": "DemoCloud", "base_url": base, "recharge_fx": "1", "markup_percent": "1000.1"},                                         // 加价上限
		{"name": "DemoCloud", "base_url": base, "recharge_fx": "1", "markup_percent": "10", "sync_mode": "auto"},                        // 未授权不能开同步
		{"name": "官方渠道", "base_url": base, "recharge_fx": "1", "markup_percent": "10"},                                                  // 名称冒用
		{"name": "DemoCloud", "base_url": "https://10.0.0.1", "recharge_fx": "1", "markup_percent": "10"},                               // 地址
		{"name": "DemoCloud", "base_url": base, "recharge_fx": "1.0000001", "markup_percent": "10", "sync_consent": false},              // 汇率精度
		{"name": "DemoCloud", "base_url": base, "recharge_fx": "1", "markup_percent": "10", "platform_type": "x", "sync_consent": true}, // 类型
	} {
		if r := s.Do("POST", "/api/console/sell/platforms", bad); r.Status != 400 {
			t.Fatalf("bad %v: %d %s", bad, r.Status, r.Body)
		}
	}
	r := s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "DemoCloud", "base_url": base, "use_proxy": false,
		"recharge_fx": "1", "markup_percent": "10", "sync_consent": true})
	cp := m(t, r, 200)
	plat := cp["platform"].(map[string]any)
	det := cp["detect"].(map[string]any)
	if det["platform_type"] != "sub2api" || det["group_read_supported"] != true || det["error"] != nil || plat["sync_mode"] != "auto" ||
		plat["status"] != "draft" || plat["markup_ppm"].(float64) != 100_000 || plat["recharge_fx"] != "1" || plat["fee_rate_ppm"].(float64) != 80_000 ||
		plat["sync_consent_at"] == nil || plat["sync_enabled"] != true {
		t.Fatalf("create %s", r.Body)
	}
	pid := plat["id"].(string)
	pidN, _ := ids.Parse(ids.SupplierPlatform, pid)
	// 出站允许名单：24 小时内建的平台主机（source platform），供 api 识别与读分组
	al := k.Anon().Do("GET", "/internal/egress/allowlist", nil)
	if al.Status != 200 || !strings.Contains(string(al.Body), `"source":"platform"`) {
		t.Fatalf("allowlist %s", al.Body)
	}
	// 同一主机再导入：409 带已有平台 ID
	r = s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "again", "base_url": base, "recharge_fx": "1", "markup_percent": "5"})
	if r.Status != 409 || r.M(t)["platform_id"] != pid || r.Code() != "conflict" {
		t.Fatalf("dup %d %s", r.Status, r.Body)
	}
	// 别的卖家看不到
	other := k.Seller(enum.KYCEnterprise)
	if r := other.Do("GET", "/api/console/sell/platforms/"+pid, nil); r.Status != 404 {
		t.Fatalf("isolation %d", r.Status)
	}

	// 方式 B 读分组：令牌错 422（不回显上游原文），对 200
	if r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups/read", map[string]any{"access_token": "wrong"}); r.Status != 422 ||
		strings.Contains(string(r.Body), "10.0.0.9") {
		t.Fatalf("bad token %d %s", r.Status, r.Body)
	}
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups/read", map[string]any{"access_token": sub2Token})
	var rg struct {
		Groups []struct {
			Ref           int64   `json:"ref"`
			Name          string  `json:"name"`
			Protocol      *string `json:"protocol"`
			PublishedMult *string `json:"published_mult"`
			Supported     bool    `json:"supported"`
		} `json:"groups"`
	}
	if r.Status != 200 {
		t.Fatalf("read %d %s", r.Status, r.Body)
	}
	r.Decode(t, &rg)
	if len(rg.Groups) != 3 || !rg.Groups[0].Supported || *rg.Groups[0].Protocol != "anthropic" || *rg.Groups[0].PublishedMult != "1.3" ||
		*rg.Groups[1].PublishedMult != "0.15" || rg.Groups[2].Supported || rg.Groups[2].Protocol != nil {
		t.Fatalf("groups %s", r.Body)
	}

	// 方式 B 建 Key：分组名不合规、上游建 Key 失败的行单独报错；成功的 Key 不回传
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups/from-upstream", map[string]any{"access_token": sub2Token, "groups": []any{
		map[string]any{"ref": 1, "name": "Claude-Max", "note": "满血版", "protocol": "anthropic", "published_mult": "1.3"},
		map[string]any{"ref": 2, "name": "ChatGPT-Pro", "protocol": "openai", "published_mult": "0.15"},
		map[string]any{"ref": 3, "name": "官方直连", "protocol": "openai"},
		map[string]any{"ref": 99, "name": "坏分组", "protocol": "openai"},
	}})
	if r.Status != 200 || strings.Contains(string(r.Body), "sk-sub2-") || strings.Contains(string(r.Body), sub2Token) {
		t.Fatalf("from-upstream %d %s", r.Status, r.Body)
	}
	var cg struct {
		Groups []struct {
			OK      bool    `json:"ok"`
			AssetID *string `json:"asset_id"`
			TaskID  *string `json:"task_id"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"groups"`
	}
	r.Decode(t, &cg)
	if len(cg.Groups) != 4 || !cg.Groups[0].OK || !cg.Groups[1].OK || cg.Groups[2].OK || cg.Groups[3].OK || cg.Groups[0].TaskID == nil ||
		!strings.Contains(cg.Groups[2].Error.Message, "官方") || cg.Groups[3].Error.Message != "上游返回错误" {
		t.Fatalf("groups result %s", r.Body)
	}
	maxAID, gptAID := *cg.Groups[0].AssetID, *cg.Groups[1].AssetID
	maxN, _ := ids.Parse(ids.Asset, maxAID)
	// 资产：平台字段、公布倍率、来源 2 的变动记录；平台余额 Key 缺省为第一个分组
	var gname string
	var proto int16
	var mult *int64
	if err := k.D.DB.QueryRow(k.Ctx(), `SELECT group_name, protocol, cost_mult_ppm FROM assets WHERE id = $1`, maxN).Scan(&gname, &proto, &mult); err != nil ||
		gname != "Claude-Max" || proto != enum.ProtocolAnthropic || mult == nil || *mult != 1_300_000 {
		t.Fatalf("asset %q %d %v %v", gname, proto, mult, err)
	}
	if n := k.Count(`SELECT count(*) FROM upstream_cost_changes WHERE asset_id = $1 AND source = 2 AND new_mult_ppm = 1300000`, maxN); n != 1 {
		t.Fatalf("published change %d", n)
	}
	if n := k.Count(`SELECT count(*) FROM supplier_platforms WHERE id = $1 AND balance_key_asset_id = $2`, pidN, maxN); n != 1 {
		t.Fatal("balance key default")
	}
	// Key 只存密文，能用 probe 权限解开；令牌、Key 原文不进审计
	key, err := asset.OpenUpstreamKey(k.Ctx(), k.D.DB, k.D.Opener, maxN, false)
	if err != nil || !strings.HasPrefix(string(key), "sk-sub2-g1-") {
		t.Fatalf("key %v", err)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE after::text LIKE '%sk-sub2-%' OR after::text LIKE '%` + sub2Token + `%' OR after::text LIKE '%10.0.0.9%'`); n != 0 {
		t.Fatalf("secret in audit %d", n)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action IN ('supplier_platform.groups_read', 'supplier_platform.keys_create', 'supplier_platform.create')`); n != 3 {
		t.Fatalf("platform audit %d", n)
	}
	// 卖家资产 DTO 带平台字段，管理端不带
	ad := m(t, s.Do("GET", "/api/console/sell/assets/"+maxAID, nil), 200)
	if ad["platform_id"] != pid || ad["platform_name"] != "DemoCloud" || ad["group_name"] != "Claude-Max" || ad["group_note"] != "满血版" ||
		!strings.Contains(ad["name"].(string), "DemoCloud · Claude-Max") {
		t.Fatalf("asset dto %v", ad)
	}
	sup := k.Staff(enum.RoleSuper)
	if adm := m(t, sup.Do("GET", "/api/admin/assets/"+maxAID, nil), 200); adm["platform_id"] != nil || strings.Contains(string(sup.Do("GET", "/api/admin/assets/"+maxAID, nil).Body), "group_name") {
		t.Fatalf("admin dto must not change %v", adm)
	}

	// 预览：发现未完成时 pending_n > 0
	pv := m(t, s.Do("GET", "/api/console/sell/platforms/"+pid+"/import-preview", nil), 200)
	if pv["pending_n"].(float64) != 2 {
		t.Fatalf("pending %v", pv["pending_n"])
	}
	runDiscovery(t, k)
	r = s.Do("GET", "/api/console/sell/platforms/"+pid+"/import-preview", nil)
	var prev struct {
		PendingN int      `json:"pending_n"`
		Notes    []string `json:"notes"`
		Groups   []struct {
			AssetID    string `json:"asset_id"`
			TaskStatus string `json:"task_status"`
			MultPPM    int64  `json:"mult_ppm"`
			MultSource string `json:"mult_source"`
			Rows       []struct {
				UpstreamModel  string  `json:"upstream_model"`
				ModelCode      *string `json:"model_code"`
				Listable       bool    `json:"listable"`
				CatalogMissing bool    `json:"catalog_missing"`
				Cost           struct {
					In *int64 `json:"in"`
				} `json:"cost"`
				Suggest *struct {
					In         int64 `json:"price_in_micros_per_m"`
					Out        int64 `json:"price_out_micros_per_m"`
					CacheRead  int64 `json:"price_cache_read_micros_per_m"`
					CacheWrite int64 `json:"price_cache_write_micros_per_m"`
				} `json:"suggest"`
				CacheKnown   bool     `json:"cache_known"`
				CacheDefault bool     `json:"cache_supported_default"`
				Warnings     []string `json:"warnings"`
				MarginPPM    *int64   `json:"margin_ppm"`
			} `json:"rows"`
		} `json:"groups"`
	}
	if r.Status != 200 {
		t.Fatalf("preview %d %s", r.Status, r.Body)
	}
	r.Decode(t, &prev)
	if prev.PendingN != 0 || len(prev.Groups) != 2 || len(prev.Notes) != 2 || prev.Groups[0].TaskStatus != "done" || prev.Groups[0].MultSource != "published" {
		t.Fatalf("preview %s", r.Body)
	}
	g1 := prev.Groups[0]
	if len(g1.Rows) != 3 {
		t.Fatalf("rows %s", r.Body)
	}
	var claudeRow, gptRow, customRow = g1.Rows[0], g1.Rows[1], g1.Rows[2]
	for _, row := range g1.Rows {
		switch {
		case row.ModelCode == nil:
			customRow = row
		case *row.ModelCode == "claude-sonnet-4":
			claudeRow = row
		default:
			gptRow = row
		}
	}
	// 用 upcost 复算建议价（Claude：3 / 15 美元 × 1.3 × 汇率 1 × 1.1 ÷ (1 − 8%)）
	cIn, _ := upcost.TargetPrice(3_900_000, 100_000, 80_000)
	cOut, _ := upcost.TargetPrice(19_500_000, 100_000, 80_000)
	if claudeRow.Suggest == nil || claudeRow.Suggest.In != cIn || claudeRow.Suggest.Out != cOut || cIn != 4_663_100 || !claudeRow.Listable ||
		claudeRow.CacheKnown || claudeRow.CacheDefault || claudeRow.Suggest.CacheRead != cIn || !containsStr(claudeRow.Warnings, "cache_unknown") ||
		claudeRow.MarginPPM == nil || *claudeRow.MarginPPM < 99_000 {
		t.Fatalf("claude row %+v", claudeRow)
	}
	// Anthropic 分组下的 GPT 不能上架；缓存基准价齐全时缓存也给建议价
	if gptRow.Listable || !gptRow.CacheKnown || !gptRow.CacheDefault || gptRow.Suggest == nil || gptRow.Suggest.CacheRead == gptRow.Suggest.In {
		t.Fatalf("gpt row %+v", gptRow)
	}
	if !customRow.CatalogMissing || customRow.Suggest != nil || !containsStr(customRow.Warnings, "cost_unknown") {
		t.Fatalf("custom row %+v", customRow)
	}

	// 提交：一个分组成功，另一个分组模型不合规（只在该分组结果里报错）
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/submit", map[string]any{"accept_terms": true, "terms_version": "2026-11-21", "groups": []any{
		map[string]any{"asset_id": maxAID, "listings": []any{map[string]any{"model_code": "claude-sonnet-4", "upstream_model": "claude-sonnet-4-20250514",
			"price_in_micros_per_m": cIn, "price_out_micros_per_m": cOut, "cache_supported": false}}},
		map[string]any{"asset_id": gptAID, "listings": []any{map[string]any{"model_code": "no-such-model", "upstream_model": "x",
			"price_in_micros_per_m": 1_000_000, "price_out_micros_per_m": 1_000_000}}},
	}})
	sub := m(t, r, 200)
	sg := sub["groups"].([]any)
	g0, g2 := sg[0].(map[string]any), sg[1].(map[string]any)
	ls := g0["listings"].([]any)
	if g0["ok"] != true || len(ls) != 1 || ls[0].(map[string]any)["status"] != "verifying" || g2["ok"] != false || g2["error"] == nil ||
		sub["platform"].(map[string]any)["status"] != "active" {
		t.Fatalf("submit %s", r.Body)
	}
	lidS := ls[0].(map[string]any)["listing_id"].(string)
	lidN := lid(t, lidS)
	// 预览带 has_active_listings：已提交（验真中）的分组为真，未提交的为假（确认页据此默认只勾选未提交的分组）
	pva := m(t, s.Do("GET", "/api/console/sell/platforms/"+pid+"/import-preview", nil), 200)
	for _, x := range pva["groups"].([]any) {
		g := x.(map[string]any)
		if want := g["asset_id"] == maxAID; g["has_active_listings"] != want || g["submitted_before"] != want {
			t.Fatalf("has_active_listings / submitted_before %v", g)
		}
	}
	if n := k.Count(`SELECT count(*) FROM listings WHERE asset_id = (SELECT id FROM assets WHERE id = $1) AND status = $2`, maxN, enum.ListingVerifying); n != 1 {
		t.Fatalf("verifying %d", n)
	}

	// 成本页签：验真中的挂牌有成本与建议价；按建议价改价跳过（not_live）
	cost := m(t, s.Do("GET", "/api/console/sell/assets/"+maxAID+"/cost", nil), 200)
	cl := cost["listings"].([]any)[0].(map[string]any)
	if cost["platform_id"] != pid || cost["group_name"] != "Claude-Max" || cost["mult"].(map[string]any)["mult"] != "1.3" ||
		cost["mult"].(map[string]any)["source"] != "published" || cl["follow"] != true || cl["suggest"] == nil || cl["cost"] == nil ||
		cl["status"] != "verifying" {
		t.Fatalf("cost %v", cost)
	}
	ap := m(t, s.Do("POST", "/api/console/sell/assets/"+maxAID+"/cost/apply-suggestion", map[string]any{"listing_ids": []string{lidS}}), 200)
	if res := ap["results"].([]any)[0].(map[string]any); res["action"] != "skipped" || res["reason"] != "not_live" {
		t.Fatalf("apply not live %v", ap)
	}
	// 非平台资产：成本接口 404
	plain := quickAsset(t, k, s, base, "sk-manual-plain-1")
	if r := s.Do("GET", "/api/console/sell/assets/"+plain.AssetID+"/cost", nil); r.Status != 404 || !strings.Contains(r.Message(), "不属于上游平台") {
		t.Fatalf("non-platform %d %s", r.Status, r.Body)
	}

	// 上架（模拟验真与审核完成），再手动把倍率调到 1.2 → 按建议价降价，审计带 upstream_change_id
	k.Exec(`UPDATE listings SET status = $2, verify_status = 1, listed_at = now() WHERE id = $1`, lidN, enum.ListingListed)
	if r := s.Do("PUT", "/api/console/sell/assets/"+maxAID+"/cost", map[string]any{"mult": "0"}); r.Status != 400 {
		t.Fatalf("bad mult %d", r.Status)
	}
	cost = m(t, s.Do("PUT", "/api/console/sell/assets/"+maxAID+"/cost", map[string]any{"mult": "1.2"}), 200)
	if mv := cost["mult"].(map[string]any); mv["mult"] != "1.2" || mv["source"] != "seller" || mv["manual"] != true {
		t.Fatalf("manual %v", mv)
	}
	ap = m(t, s.Do("POST", "/api/console/sell/assets/"+maxAID+"/cost/apply-suggestion", map[string]any{}), 200)
	res := ap["results"].([]any)[0].(map[string]any)
	wantIn, _ := upcost.TargetPrice(3_600_000, 100_000, 80_000)
	if res["action"] != "submitted" || res["kind"] != "decrease" || res["version"].(map[string]any)["price_in_micros_per_m"].(float64) != float64(wantIn) {
		t.Fatalf("apply %v", ap)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.price_change' AND object_id = $1 AND after->>'upstream_change_id' LIKE 'ucc_%'`, lidS); n != 1 {
		t.Fatalf("price change audit %d", n)
	}
	// 已是建议价：同价跳过
	k.Clock.Advance(2 * 60 * 1e9)
	ap = m(t, s.Do("POST", "/api/console/sell/assets/"+maxAID+"/cost/apply-suggestion", map[string]any{}), 200)
	if res := ap["results"].([]any)[0].(map[string]any); res["action"] != "skipped" || res["reason"] != "same_price" {
		t.Fatalf("same %v", ap)
	}
	// 恢复同步值：没有观测值时回到导入时公布的 1.3
	cost = m(t, s.Do("PUT", "/api/console/sell/assets/"+maxAID+"/cost", map[string]any{"reset": true}), 200)
	if mv := cost["mult"].(map[string]any); mv["mult"] != "1.3" || mv["source"] != "published" || mv["manual"] != false {
		t.Fatalf("reset %v", mv)
	}
	hist := m(t, s.Do("GET", "/api/console/sell/assets/"+maxAID+"/cost-history?page=1&page_size=20", nil), 200)
	items := hist["items"].([]any)
	if hist["total"].(float64) != 3 || items[0].(map[string]any)["source"] != "reset" || items[1].(map[string]any)["source"] != "seller" {
		t.Fatalf("history %v", hist)
	}

	// 改加价：响应带改价预览（涨价）；批量改价提交
	pr := m(t, s.Do("PATCH", "/api/console/sell/platforms/"+pid, map[string]any{"markup_percent": "20", "balance_alert_usd": "5"}), 200)
	rp := pr["reprice_preview"].([]any)
	if len(rp) != 1 || rp[0].(map[string]any)["kind"] != "increase" || pr["platform"].(map[string]any)["balance_alert_usd_nano"].(float64) != 5e9 {
		t.Fatalf("patch %v", pr)
	}
	if r := s.Do("PATCH", "/api/console/sell/platforms/"+pid, map[string]any{"name": "DemoCloud"}); r.Status != 200 || r.M(t)["reprice_preview"] != nil {
		t.Fatalf("patch without price change %s", r.Body)
	}
	rr := m(t, s.Do("POST", "/api/console/sell/platforms/"+pid+"/reprice", map[string]any{"listing_ids": []string{lidS}}), 200)
	if res := rr["results"].([]any)[0].(map[string]any); res["action"] != "submitted" || res["kind"] != "increase" {
		t.Fatalf("reprice %v", rr)
	}
	// 关闭授权：同步方式同时关闭
	if p := m(t, s.Do("PATCH", "/api/console/sell/platforms/"+pid, map[string]any{"sync_consent": false}), 200)["platform"].(map[string]any); p["sync_mode"] != "off" || p["sync_consent_at"] != nil {
		t.Fatalf("consent off %v", p)
	}
	if r := s.Do("PATCH", "/api/console/sell/platforms/"+pid, map[string]any{"sync_mode": "auto"}); r.Status != 400 {
		t.Fatalf("sync without consent %d", r.Status)
	}

	// 跟随开关
	fu := m(t, s.Do("PUT", "/api/console/sell/listings/"+lidS+"/follow-upstream", map[string]any{"enabled": false}), 200)
	if fu["follow_upstream_cost"] != false || k.Count(`SELECT count(*) FROM listings WHERE id = $1 AND NOT follow_upstream_cost`, lidN) != 1 {
		t.Fatalf("follow %v", fu)
	}

	// 验真未通过：单独计入 rejected / rejected_n，不改原有计数（total 不含驳回）
	k.Exec(`UPDATE listings SET status = $2 WHERE id = $1`, lidN, enum.ListingRejected)
	pdr := m(t, s.Do("GET", "/api/console/sell/platforms/"+pid, nil), 200)
	gl := pdr["groups"].([]any)[0].(map[string]any)["listings"].(map[string]any)
	if pp := pdr["platform"].(map[string]any); pp["rejected_n"].(float64) != 1 || pp["listed_n"].(float64) != 0 ||
		gl["rejected"].(float64) != 1 || gl["total"].(float64) != 0 || gl["listed"].(float64) != 0 {
		t.Fatalf("rejected counts %v", pdr)
	}
	if pv := m(t, s.Do("GET", "/api/console/sell/platforms/"+pid+"/import-preview", nil), 200); pv["groups"].([]any)[0].(map[string]any)["has_active_listings"] != false ||
		pv["groups"].([]any)[0].(map[string]any)["submitted_before"] != true {
		t.Fatalf("rejected is not active but submitted before %v", pv)
	}
	k.Exec(`UPDATE listings SET status = $2 WHERE id = $1`, lidN, enum.ListingListed)

	// 平台详情
	pd := m(t, s.Do("GET", "/api/console/sell/platforms/"+pid, nil), 200)
	gs := pd["groups"].([]any)
	if len(gs) != 2 || pd["platform"].(map[string]any)["listed_n"].(float64) != 1 || pd["platform"].(map[string]any)["rejected_n"].(float64) != 0 || pd["balance"].(map[string]any)["state"] != "unknown" ||
		gs[0].(map[string]any)["listings"].(map[string]any)["listed"].(float64) != 1 || gs[0].(map[string]any)["last_change"] == nil {
		t.Fatalf("detail %v", pd)
	}

	// 整体暂停 / 恢复
	po := m(t, s.Do("POST", "/api/console/sell/platforms/"+pid+"/pause", nil), 200)
	pgs := po["groups"].([]any)
	if po["platform"].(map[string]any)["status"] != "paused" || pgs[0].(map[string]any)["ok"] != true || pgs[1].(map[string]any)["ok"] != false ||
		k.Count(`SELECT count(*) FROM listings WHERE id = $1 AND status = $2 AND pause_reason = 'seller'`, lidN, enum.ListingPaused) != 1 {
		t.Fatalf("pause %v", po)
	}
	po = m(t, s.Do("POST", "/api/console/sell/platforms/"+pid+"/resume", nil), 200)
	if po["platform"].(map[string]any)["status"] != "active" || po["groups"].([]any)[0].(map[string]any)["ok"] != true ||
		k.Count(`SELECT count(*) FROM asset_probe_tasks WHERE asset_id = $1 AND purpose = 2`, maxN) != 1 {
		t.Fatalf("resume %v", po)
	}

	// 超管读取：运营 403，超管不带理由 400，带理由 200 且写审计
	ops := k.Staff(enum.RoleOperator)
	if r := ops.Do("GET", "/api/admin/assets/"+maxAID+"/upstream-cost?reason=例行抽查成本", nil); r.Status != 403 {
		t.Fatalf("ops %d", r.Status)
	}
	if r := sup.Do("GET", "/api/admin/assets/"+maxAID+"/upstream-cost", nil); r.Status != 400 {
		t.Fatalf("no reason %d", r.Status)
	}
	av := m(t, sup.Do("GET", "/api/admin/assets/"+maxAID+"/upstream-cost?reason=例行抽查成本", nil), 200)
	if len(av["history"].([]any)) != 3 || k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'upstream_cost.admin_view' AND after->>'reason' = '例行抽查成本'`) != 1 {
		t.Fatalf("admin view %v", av)
	}

	// 降幅异常：B2 写的变动记录挂在资产上；卖家确认后清掉
	ucc := ids.New()
	k.Exec(`INSERT INTO upstream_cost_changes (id, asset_id, platform_id, seller_id, source, old_mult_ppm, old_peak_ppm, new_mult_ppm, new_peak_ppm, anomaly,
		detected_at, confirmed_at) VALUES ($1, $2, $3, $4, 3, 1300000, 1000000, 500000, 1000000, true, now(), now())`, ucc, maxN, pidN, s.ID)
	k.Exec(`UPDATE assets SET cost_anomaly_change_id = $2 WHERE id = $1`, maxN, ucc)
	uccS := ids.Format(ids.UpstreamCostChange, ucc)
	if c := m(t, s.Do("GET", "/api/console/sell/assets/"+maxAID+"/cost", nil), 200); c["anomaly_change_id"] != uccS {
		t.Fatalf("anomaly %v", c["anomaly_change_id"])
	}
	if r := s.Do("POST", "/api/console/sell/assets/"+maxAID+"/cost/ack-anomaly", map[string]any{"change_id": "ucc_bogus"}); r.Status != 400 {
		t.Fatalf("bad change id %d", r.Status)
	}
	if c := m(t, s.Do("POST", "/api/console/sell/assets/"+maxAID+"/cost/ack-anomaly", map[string]any{"change_id": uccS}), 200); c["anomaly_change_id"] != nil ||
		k.Count(`SELECT count(*) FROM upstream_cost_changes WHERE id = $1 AND anomaly_ack_at IS NOT NULL`, ucc) != 1 ||
		k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'upstream_cost.anomaly_ack'`) != 1 {
		t.Fatalf("ack %v", c)
	}

	// 还有在售或暂停的挂牌：不能删除
	if r := s.Do("DELETE", "/api/console/sell/platforms/"+pid, nil); r.Status != 409 {
		t.Fatalf("delete live %d", r.Status)
	}
	// 列表
	if l := m(t, s.Do("GET", "/api/console/sell/platforms", nil), 200)["items"].([]any); len(l) != 1 {
		t.Fatalf("list %v", l)
	}
	if strings.Contains(strings.Join(f.tokens, ","), "sk-") {
		t.Fatal("token mix-up")
	}
}

func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// 方式 A 粘贴 Key、平台级改地址（全部分组重新检测）、删除平台。
func TestPlatformImportMethodAAndBase(t *testing.T) {
	k := newKit(t)
	f := newFakeSub2(t)
	f2 := newFakeSub2(t)
	devHosts(t, f.srv, f2.srv)
	s := k.Seller(enum.KYCEnterprise)
	r := s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "relayX", "base_url": f.srv.URL, "recharge_fx": "7.2",
		"markup_percent": "0", "platform_type": "generic", "sync_consent": false})
	cp := m(t, r, 200)
	pid := cp["platform"].(map[string]any)["id"].(string)
	if cp["detect"].(map[string]any)["platform_type"] != "generic" || cp["platform"].(map[string]any)["sync_mode"] != "off" ||
		cp["platform"].(map[string]any)["recharge_fx_ppm"].(float64) != 7_200_000 {
		t.Fatalf("create %s", r.Body)
	}
	// 方式 B 只对 Sub2API：409
	if r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups/read", map[string]any{"access_token": sub2Token}); r.Status != 409 {
		t.Fatalf("method b on generic %d", r.Status)
	}
	if r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"groups": []any{}}); r.Status != 400 {
		t.Fatalf("empty %d", r.Status)
	}
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"groups": []any{
		map[string]any{"name": "默认分组", "api_key": "sk-manual-aaa-1", "protocol": "openai", "mult": "0.8"},
		map[string]any{"name": "第二组", "api_key": "sk-manual-aaa-1", "protocol": "openai"},        // Key 重复
		map[string]any{"name": "第三组", "api_key": "sk-manual-bbb-2", "protocol": "gemini"},        // 协议
		map[string]any{"name": "加微信 abc123", "api_key": "sk-manual-ccc-3", "protocol": "openai"}, // 联系方式
		map[string]any{"name": "第五组", "api_key": "sk-manual-ddd-4", "protocol": "anthropic", "mult": "101"},
		map[string]any{"name": "第六组", "api_key": "sk-manual-eee-5", "protocol": "anthropic", "note": "长上下文"},
	}})
	var res struct {
		Groups []struct {
			OK        bool    `json:"ok"`
			AssetID   *string `json:"asset_id"`
			KeyMasked *string `json:"key_masked"`
			Error     *struct {
				Code string `json:"code"`
			} `json:"error"`
		} `json:"groups"`
	}
	if r.Status != 200 || strings.Contains(string(r.Body), "sk-manual") {
		t.Fatalf("method a %d %s", r.Status, r.Body)
	}
	r.Decode(t, &res)
	okv := []bool{true, false, false, false, false, true}
	for i, g := range res.Groups {
		if g.OK != okv[i] {
			t.Fatalf("row %d ok=%v %s", i, g.OK, r.Body)
		}
	}
	if *res.Groups[0].KeyMasked != "****aa-1" && !strings.HasPrefix(*res.Groups[0].KeyMasked, "****") {
		t.Fatalf("mask %v", *res.Groups[0].KeyMasked)
	}
	a1, a2 := *res.Groups[0].AssetID, *res.Groups[5].AssetID
	a1N, _ := ids.Parse(ids.Asset, a1)
	// 同一个 Key 再加一次：该行 409，其他行不受影响
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"groups": []any{
		map[string]any{"name": "重复", "api_key": "sk-manual-aaa-1", "protocol": "openai"}}})
	if g := m(t, r, 200)["groups"].([]any)[0].(map[string]any); g["ok"] != false || g["error"].(map[string]any)["code"] != "conflict" {
		t.Fatalf("dup key %s", r.Body)
	}
	runDiscovery(t, k)

	// 改地址：两个分组都是草稿 → 直接改并重新检测；平台记新地址
	if r := s.Do("PUT", "/api/console/sell/platforms/"+pid+"/base", map[string]any{}); r.Status != 400 {
		t.Fatalf("empty base %d", r.Status)
	}
	r = s.Do("PUT", "/api/console/sell/platforms/"+pid+"/base", map[string]any{"base_url": f2.srv.URL})
	bo := m(t, r, 200)
	if bo["platform"].(map[string]any)["base_url"] != f2.srv.URL || len(bo["groups"].([]any)) != 2 || bo["groups"].([]any)[1].(map[string]any)["ok"] != true {
		t.Fatalf("base %s", r.Body)
	}
	var bu string
	if err := k.D.DB.QueryRow(k.Ctx(), `SELECT base_url FROM assets WHERE id = $1`, a1N).Scan(&bu); err != nil || bu != f2.srv.URL {
		t.Fatalf("asset base %q %v", bu, err)
	}
	if n := k.Count(`SELECT count(*) FROM asset_probe_tasks WHERE asset_id = $1 AND status = 1`, a1N); n != 1 {
		t.Fatalf("reprobe %d", n)
	}
	_ = a2
	// 去掉代理：平台没配代理 → 400
	if r := s.Do("PUT", "/api/console/sell/platforms/"+pid+"/base", map[string]any{"proxy": nil}); r.Status != 400 {
		t.Fatalf("clear none %d", r.Status)
	}
	// 没有在售挂牌：可以删除；分组资产与平台解除关联
	if r := s.Do("DELETE", "/api/console/sell/platforms/"+pid, nil); r.Status != 204 {
		t.Fatalf("delete %d %s", r.Status, r.Body)
	}
	if n := k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND platform_id IS NULL`, a1N); n != 1 {
		t.Fatal("detach")
	}
	if r := s.Do("GET", "/api/console/sell/platforms/"+pid, nil); r.Status != 404 {
		t.Fatalf("deleted %d", r.Status)
	}
	// 删除后可以重新导入同一主机
	if r := s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "relayX", "base_url": f2.srv.URL, "recharge_fx": "1", "markup_percent": "0",
		"platform_type": "generic"}); r.Status != 200 {
		t.Fatalf("recreate %d %s", r.Status, r.Body)
	}
}

func TestCheckGroupName(t *testing.T) {
	for name, ok := range map[string]bool{"claude-Max【满血】": true, "默认": true, "a": true, "": false, "官方直连": false, "直连线路": false,
		"Official": false, "加微信 abc": false, strings.Repeat("长", 25): false, strings.Repeat("长", 24): true} {
		if (asset.CheckGroupName(name) == "") != ok {
			t.Fatalf("%q ok=%v", name, ok)
		}
	}
}

// 平台配出站代理：识别跳过；方式 A 当场提交代理明文，按每个分组资产各封一份；平台只存展示字段；
// 之后新增分组必须带同一个代理；有在售挂牌的分组改地址走变更验真，同时改代理在该分组报错。
func TestPlatformProxyAndPendingBase(t *testing.T) {
	k, kr, _ := proxyKit(t)
	f := newFakeSub2(t)
	f2 := newFakeSub2(t)
	devHosts(t, f.srv, f2.srv)
	s := k.Seller(enum.KYCEnterprise)
	cp := m(t, s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "proxied", "base_url": f.srv.URL, "use_proxy": true,
		"recharge_fx": "1", "markup_percent": "10", "sync_consent": true}), 200)
	pid := cp["platform"].(map[string]any)["id"].(string)
	if cp["detect"].(map[string]any)["platform_type"] != "generic" || cp["detect"].(map[string]any)["group_read_supported"] != false {
		t.Fatalf("detect skipped %v", cp)
	}
	proxy := map[string]any{"url": "http://pu:secret-pw@devproxy:3128"}
	r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"proxy": proxy, "groups": []any{
		map[string]any{"name": "甲", "api_key": "sk-manual-p1", "protocol": "openai"},
		map[string]any{"name": "乙", "api_key": "sk-manual-p2", "protocol": "openai"},
	}})
	if r.Status != 200 || strings.Contains(string(r.Body), "secret-pw") {
		t.Fatalf("groups %d %s", r.Status, r.Body)
	}
	gs := r.M(t)["groups"].([]any)
	a1, _ := ids.Parse(ids.Asset, gs[0].(map[string]any)["asset_id"].(string))
	a2, _ := ids.Parse(ids.Asset, gs[1].(map[string]any)["asset_id"].(string))
	for _, aid := range []int64{a1, a2} {
		c := readProxyCols(t, k, aid)
		if c.Scheme == nil || *c.Host != "devproxy" || !c.UserSet {
			t.Fatalf("asset proxy %+v", c)
		}
		if a := openSealed(t, kr, aid, c.Sealed); a.Host != "devproxy" || a.Port != 3128 {
			t.Fatalf("sealed %+v", a)
		}
	}
	pd := m(t, s.Do("GET", "/api/console/sell/platforms/"+pid, nil), 200)["platform"].(map[string]any)
	if pv, _ := pd["proxy"].(map[string]any); pv == nil || pv["host"] != "devproxy" || pv["auth_configured"] != true {
		t.Fatalf("platform proxy %v", pd)
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE after::text LIKE '%secret-pw%'`); n != 0 {
		t.Fatal("proxy secret in audit")
	}
	// 新增分组不带代理 → 400；带不同代理 → 400
	if r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"groups": []any{
		map[string]any{"name": "丙", "api_key": "sk-manual-p3", "protocol": "openai"}}}); r.Status != 400 {
		t.Fatalf("missing proxy %d", r.Status)
	}
	if r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"proxy": map[string]any{"url": "http://devproxy:3129"}, "groups": []any{
		map[string]any{"name": "丙", "api_key": "sk-manual-p3", "protocol": "openai"}}}); r.Status != 400 {
		t.Fatalf("other proxy %d", r.Status)
	}
	// 分组甲有在售挂牌：改地址 + 去掉代理 → 甲走待生效换地址、代理在甲的结果里报错；乙是草稿，两项都直接生效
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, listed_at)
		VALUES ($1, $2, $3, 'gpt-4o', 'gpt-4o', 1, 2, 'pxl001', $4, 1, now())`, ids.New(), a1, s.ID, enum.ListingListed)
	r = s.Do("PUT", "/api/console/sell/platforms/"+pid+"/base", map[string]any{"base_url": f2.srv.URL, "proxy": nil})
	bo := m(t, r, 200)
	g := bo["groups"].([]any)
	if g[0].(map[string]any)["ok"] != false || !strings.Contains(g[0].(map[string]any)["error"].(map[string]any)["message"].(string), "验真结束后") ||
		g[1].(map[string]any)["ok"] != true || bo["platform"].(map[string]any)["base_url"] != f2.srv.URL || bo["platform"].(map[string]any)["proxy"] == nil {
		t.Fatalf("base %s", r.Body)
	}
	if c := readProxyCols(t, k, a2); c.Scheme != nil {
		t.Fatalf("draft proxy not cleared %+v", c)
	}
	// 甲的换地址已提交为待生效变更（换地址验真），正式代理不动
	var pk *int16
	if err := k.D.DB.QueryRow(k.Ctx(), `SELECT pending_kind FROM assets WHERE id = $1`, a1).Scan(&pk); err != nil || pk == nil || *pk != enum.ReviewAddressChange {
		t.Fatalf("a1 pending %v %v", pk, err)
	}
	if c := readProxyCols(t, k, a1); c.Scheme == nil {
		t.Fatal("a1 formal proxy must stay")
	}
}
