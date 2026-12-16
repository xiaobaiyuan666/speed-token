package apikey

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 路由偏好补齐（Key 级接口、合并口径）与跨模型回退链的校验。

func TestMergePrefsKeyOverridesAccount(t *testing.T) {
	i64 := func(v int64) *int64 { return &v }
	str := func(s string) *string { return &s }
	yes := true
	no := false
	acctEx := []RouteSeller{{SellerID: 1, Via: "aaaaaa"}, {SellerID: 2, Via: "bbbbbb"}}
	acct := &RoutePrefs{ExcludeSellers: &acctEx, MaxPriceIn: i64(5), Sort: str(SortPrice), NoRetention: &yes,
		ModelCaps: &map[string]PriceCap{"m": {In: 1, Out: 2}}}

	e := MergePrefs(acct, nil)
	if !e.ExcludeSellers[1] || !e.ExcludeSellers[2] || e.MaxIn != 5 || e.MaxOut != 0 || e.Sort != SortPrice || !e.NoRetention || e.NoTraining {
		t.Fatalf("account only: %+v", e)
	}
	if in, out := e.CapFor("m"); in != 1 || out != 2 {
		t.Fatalf("model cap: %d %d", in, out)
	}
	if in, out := e.CapFor("other"); in != 5 || out != 0 {
		t.Fatalf("global cap: %d %d", in, out)
	}
	// Key 级出现的项（含 0、false、空数组）覆盖账号级；没出现的沿用
	empty := []RouteSeller{}
	key := &RoutePrefs{ExcludeSellers: &empty, MaxPriceIn: i64(0), NoRetention: &no}
	e = MergePrefs(acct, key)
	if len(e.ExcludeSellers) != 0 || e.MaxIn != 0 || e.NoRetention || e.Sort != SortPrice {
		t.Fatalf("key override: %+v", e)
	}
	if e := MergePrefs(nil, nil); e.Sort != SortBalanced || len(e.ExcludeSellers) != 0 {
		t.Fatalf("default: %+v", e)
	}
	// 库里坏数据按没设处理
	if ParseRoutePrefs([]byte(`{bad`)) != nil || ParseRoutePrefs([]byte(`{}`)) != nil || ParseRoutePrefs(nil) != nil {
		t.Fatal("lenient parse")
	}
}

func TestKeyRoutePrefsAPI(t *testing.T) {
	f := newTfx(t)
	f.model("m1")
	uid, ck, csrf := f.user()
	seller, _, _ := f.user()
	a := f.listing("m1", seller, 0, enum.ListingListed, false)
	a2 := f.listing("m1", seller, 0, enum.ListingListed, false) // 同一卖家的另一个挂牌：合并成一条
	own := f.listing("m1", uid, 0, enum.ListingListed, false)

	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "k", "disclosure_ack": true}, ck, csrf)
	if r.Status != 201 {
		t.Fatalf("create: %d %s", r.Status, r.Body)
	}
	kid := decode[CreatedDTO](t, r.Body).ID
	path := "/api/console/buy/keys/" + kid + "/route-prefs"

	v := decode[KeyPrefsDTO](t, f.call("GET", path, nil, ck, "").Body)
	if v.Key.AllowSellers != nil || v.Effective.AllowSellers != nil || v.Key.Sort != nil || v.Effective.Sort == nil || *v.Effective.Sort != SortBalanced || len(v.Effective.ExcludeSellers) != 0 {
		t.Fatalf("empty: %+v", v)
	}
	if r := f.call("PUT", path, map[string]any{}, ck, csrf); r.Status != 400 {
		t.Fatalf("empty put: %d", r.Status)
	}
	for _, bad := range []map[string]any{
		{"sort": "fast"},
		{"max_price_in_micros_per_m": -1},
		{"exclude_sellers": []string{"zzzzzz"}},
		{"exclude_sellers": []string{own.Short}},
		{"allow_sellers": []string{own.Short}},
		{"allow_sellers": []string{"zzzzzz"}},
		{"allow_sellers": []string{" "}},
		{"allow_sellers": "invalid"},
		{"model_caps": []map[string]any{{"model_code": "nope", "in_micros_per_m": 1}}},
		{"no_training": "yes"},
		{"vendor_caps": map[string]int64{"nope": 500000}},
		{"vendor_caps": map[string]int64{"v": 120000}},
	} {
		if r := f.call("PUT", path, bad, ck, csrf); r.Status != 400 {
			t.Fatalf("bad %v accepted: %d %s", bad, r.Status, r.Body)
		}
	}
	r = f.call("PUT", path, map[string]any{"exclude_sellers": []string{a.Short, a2.Ext}, "sort": "ttft", "no_training": true,
		"model_caps":  []map[string]any{{"model_code": "m1", "in_micros_per_m": 100, "out_micros_per_m": 0}},
		"vendor_caps": map[string]int64{"v": 600000}}, ck, csrf)
	if r.Status != 200 {
		t.Fatalf("put: %d %s", r.Status, r.Body)
	}
	v = decode[KeyPrefsDTO](t, r.Body)
	if len(v.Key.ExcludeSellers) != 1 || v.Key.ExcludeSellers[0].Ref != a.Short || *v.Key.Sort != "ttft" || !*v.Key.NoTraining ||
		len(v.Key.ModelCaps) != 1 || v.Key.ModelCaps[0].In != 100 || v.Key.VendorCaps["v"] != 600000 || v.Effective.VendorCaps["v"] != 600000 {
		t.Fatalf("view: %s", r.Body)
	}
	if strings.Contains(r.Body, "seller_id") {
		t.Fatalf("seller id must not leak: %s", r.Body)
	}
	// 放行名单用挂牌短码或公开 ID 指定卖家，返回时只展示第一条引用。
	r = f.call("PUT", path, map[string]any{"allow_sellers": []string{a2.Ext, a.Short}}, ck, csrf)
	v = decode[KeyPrefsDTO](t, r.Body)
	if r.Status != 200 || strings.Contains(r.Body, "seller_id") || len(v.Key.AllowSellers) != 1 ||
		v.Key.AllowSellers[0].Ref != a2.Short || len(v.Effective.AllowSellers) != 1 {
		t.Fatalf("allow: %d %s", r.Status, r.Body)
	}
	// Key 列表的路由摘要标出这把 Key 单独设了路由偏好（路由配置页据此数「设了单独路由的 Key」）
	keyPrefsInList := func() bool {
		l := decode[struct {
			Items []KeyDTO `json:"items"`
		}](t, f.call("GET", "/api/console/buy/keys", nil, ck, "").Body)
		for _, it := range l.Items {
			if it.ID == kid {
				return it.RouteSummary.KeyPrefs
			}
		}
		t.Fatalf("key %s not in list", kid)
		return false
	}
	if !keyPrefsInList() {
		t.Fatal("key_prefs should be true after put")
	}
	// 账号级（routing_prefs）只在 Key 没设的项上生效
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO routing_prefs (user_id, route_source, route_prefs) VALUES ($1, 1, '{"sort":"price","max_price_out":7}')`, uid); err != nil {
		t.Fatal(err)
	}
	v = decode[KeyPrefsDTO](t, f.call("GET", path, nil, ck, "").Body)
	if *v.Effective.Sort != "ttft" || *v.Effective.MaxPriceOut != 7 || *v.Account.Sort != "price" {
		t.Fatalf("merge: %+v", v.Effective)
	}
	// 部分更新：null 改回沿用账号级，其他项不动
	v = decode[KeyPrefsDTO](t, f.call("PUT", path, map[string]any{"sort": nil}, ck, csrf).Body)
	if v.Key.Sort != nil || *v.Effective.Sort != "price" || len(v.Key.ExcludeSellers) != 1 || len(v.Key.AllowSellers) != 1 {
		t.Fatalf("partial: %+v", v)
	}
	// 空数组会关闭智能路由，null 才恢复继承。
	v = decode[KeyPrefsDTO](t, f.call("PUT", path, map[string]any{"allow_sellers": []string{}}, ck, csrf).Body)
	if v.Key.AllowSellers == nil || len(v.Key.AllowSellers) != 0 || v.Effective.AllowSellers == nil || len(v.Effective.AllowSellers) != 0 {
		t.Fatalf("empty allow: %+v", v)
	}
	v = decode[KeyPrefsDTO](t, f.call("PUT", path, map[string]any{"allow_sellers": nil}, ck, csrf).Body)
	if v.Key.AllowSellers != nil || v.Effective.AllowSellers != nil {
		t.Fatalf("unset allow: %+v", v)
	}
	// reset
	v = decode[KeyPrefsDTO](t, f.call("PUT", path, map[string]any{"reset": true}, ck, csrf).Body)
	if v.Key.ExcludeSellers != nil || v.Key.NoTraining != nil {
		t.Fatalf("reset: %+v", v.Key)
	}
	if keyPrefsInList() {
		t.Fatal("key_prefs should be false after reset")
	}
	var n int
	_ = f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'api_key.route_prefs'`).Scan(&n)
	if n < 3 {
		t.Fatalf("audit: %d", n)
	}
}

func TestKeyRoutesFallbackModels(t *testing.T) {
	f := newTfx(t)
	f.model("m1")
	f.model("m2")
	f.model("m3")
	f.model("m4")
	if _, err := f.pool.Exec(f.ctx, `UPDATE models_catalog SET kind = $1 WHERE model_code = 'm4'`, enum.ModelEmbedding); err != nil {
		t.Fatal(err)
	}
	_, ck, csrf := f.user()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "k", "disclosure_ack": true}, ck, csrf)
	kid := decode[CreatedDTO](t, r.Body).ID
	path := "/api/console/buy/keys/" + kid + "/routes"
	put := func(fb []string) res {
		return f.call("PUT", path, map[string]any{"routes": []map[string]any{{"model_code": "m1", "fallback_models": fb, "targets": []any{}}}}, ck, csrf)
	}
	for _, bad := range [][]string{{"m1"}, {"m2", "m2"}, {"m2", "m3", "m2"}, {"nope"}, {"m4"}} {
		if r := put(bad); r.Status != 400 {
			t.Fatalf("bad fallback %v accepted: %d %s", bad, r.Status, r.Body)
		}
	}
	// 只配回退链（没有挂牌）也可以
	r = put([]string{"m2", "m3"})
	if r.Status != 200 {
		t.Fatalf("put: %d %s", r.Status, r.Body)
	}
	v := decode[RoutesDTO](t, r.Body)
	if len(v.Routes) != 1 || strings.Join(v.Routes[0].FallbackModels, ",") != "m2,m3" {
		t.Fatalf("view: %s", r.Body)
	}
	// 挂牌和回退链都没有：400
	if r := put(nil); r.Status != 400 {
		t.Fatalf("empty: %d", r.Status)
	}
	// 不在 Key 的可用模型范围内
	r = f.call("PATCH", "/api/console/buy/keys/"+kid, map[string]any{"model_scope": []string{"m1", "m2"}}, ck, csrf)
	if r.Status != 200 {
		t.Fatalf("patch scope: %d %s", r.Status, r.Body)
	}
	if r := put([]string{"m3"}); r.Status != 400 || !strings.Contains(r.Body, "可用模型范围") {
		t.Fatalf("scope: %d %s", r.Status, r.Body)
	}
}

// 稳定优先与折扣上限的合并口径（Key 级出现即覆盖，空对象 = 不限；10 折及非法比例不生效）。
func TestMergePrefsVendorCapsStable(t *testing.T) {
	stable := SortStable
	acctCaps := map[string]int64{"DeepSeek": 500_000, "智谱": VendorCapNone, "坏": 10}
	acct := &RoutePrefs{VendorCaps: &acctCaps, Sort: &stable}
	e := MergePrefs(acct, nil)
	if e.Sort != SortStable || e.VendorCapFor("DeepSeek") != 500_000 || e.VendorCapFor("智谱") != 0 || e.VendorCapFor("坏") != 0 || len(e.VendorCaps) != 1 {
		t.Fatalf("account: %+v", e)
	}
	empty := map[string]int64{}
	if e := MergePrefs(acct, &RoutePrefs{VendorCaps: &empty}); len(e.VendorCaps) != 0 || e.Sort != SortStable {
		t.Fatalf("key empty overrides: %+v", e)
	}
	keyCaps := map[string]int64{"智谱": 300_000}
	if e := MergePrefs(acct, &RoutePrefs{VendorCaps: &keyCaps}); e.VendorCapFor("DeepSeek") != 0 || e.VendorCapFor("智谱") != 300_000 {
		t.Fatalf("key replaces whole map: %+v", e)
	}
	if p := ParseRoutePrefs([]byte(`{"vendor_caps":{}}`)); p == nil || p.VendorCaps == nil {
		t.Fatal("empty vendor_caps is a set value")
	}
}
