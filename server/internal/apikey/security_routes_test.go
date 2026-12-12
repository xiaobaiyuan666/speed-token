package apikey

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// IP 白名单、单 Key 并发上限、自定义路由的校验、存储与展示。

func TestKeyAllowlistAndConcurrency(t *testing.T) {
	f := newTfx(t)
	_, ck, csrf := f.user()
	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "a", "disclosure_ack": true,
		"ip_allowlist":    []string{"10.1.2.3/8", "::ffff:192.0.2.9", "2001:db8::1/48", "198.51.100.1", "10.0.0.0/8", " "},
		"max_concurrency": 5}, ck, csrf)
	if r.Status != 201 {
		t.Fatalf("create: %d %s", r.Status, r.Body)
	}
	k := decode[CreatedDTO](t, r.Body)
	want := "10.0.0.0/8,192.0.2.9,2001:db8::/48,198.51.100.1"
	if strings.Join(k.IPAllowlist, ",") != want || k.MaxConcurrency == nil || *k.MaxConcurrency != 5 || len(k.CustomRouteModels) != 0 {
		t.Fatalf("created: %+v", k.KeyDTO)
	}
	var stored []string
	if err := f.pool.QueryRow(f.ctx, `SELECT ip_allowlist::text[] FROM api_keys WHERE id = $1`, mustParseKey(t, k.ID)).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Join(stored, ",") != "10.0.0.0/8,192.0.2.9/32,2001:db8::/48,198.51.100.1/32" {
		t.Fatalf("stored: %v", stored)
	}
	for name, body := range map[string]map[string]any{
		"zero-v4":   {"ip_allowlist": []string{"0.0.0.0/0"}},
		"zero-v6":   {"ip_allowlist": []string{"::/0"}},
		"bad-ip":    {"ip_allowlist": []string{"1.2.3.256"}},
		"bad-mask":  {"ip_allowlist": []string{"1.2.3.0/40"}},
		"zone":      {"ip_allowlist": []string{"fe80::1%en0"}},
		"too-many":  {"ip_allowlist": manyIPs(51)},
		"not-array": {"ip_allowlist": "1.2.3.4"},
		"conc-0":    {"max_concurrency": 0},
		"conc-big":  {"max_concurrency": 1001},
		"conc-str":  {"max_concurrency": "3"},
	} {
		if r := f.call("PATCH", "/api/console/buy/keys/"+k.ID, body, ck, csrf); r.Status != 400 {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
	}
	if r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "b", "max_concurrency": -1}, ck, csrf); r.Status != 400 {
		t.Fatalf("create bad conc: %d %s", r.Status, r.Body)
	}
	// 50 条正好可以
	r = f.call("PATCH", "/api/console/buy/keys/"+k.ID, map[string]any{"ip_allowlist": manyIPs(50), "max_concurrency": 1000}, ck, csrf)
	if r.Status != 200 || len(decode[KeyDTO](t, r.Body).IPAllowlist) != 50 {
		t.Fatalf("50 entries: %d %s", r.Status, r.Body)
	}
	// null / 空数组 = 不限
	r = f.call("PATCH", "/api/console/buy/keys/"+k.ID, map[string]any{"ip_allowlist": []string{}, "max_concurrency": nil}, ck, csrf)
	d := decode[KeyDTO](t, r.Body)
	if r.Status != 200 || d.IPAllowlist != nil || d.MaxConcurrency != nil || !strings.Contains(r.Body, `"ip_allowlist":null`) {
		t.Fatalf("clear: %d %s", r.Status, r.Body)
	}
	// 审计里有前后值
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'api_key.update' AND before ? 'ip_allowlist'`, k.ID).Scan(&n); err != nil || n == 0 {
		t.Fatalf("audit: %d %v", n, err)
	}
}

func manyIPs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "198.18." + itoa(i/250) + "." + itoa(i%250+1)
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for i > 0 {
		s = string(rune('0'+i%10)) + s
		i /= 10
	}
	return s
}

func mustParseKey(t *testing.T, s string) int64 {
	t.Helper()
	id, err := ids.Parse(ids.APIKey, s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type tlisting struct {
	ID    int64
	Ext   string
	Short string
}

// listing 建一个挂牌（只写自定义路由校验与展示用得到的列）。
func (f *tfx) listing(model string, seller, assetOwner int64, status int16, selfOp bool) tlisting {
	f.t.Helper()
	if assetOwner == 0 {
		assetOwner = seller
	}
	if selfOp {
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO seller_profiles (user_id, status, is_self_operated) VALUES ($1, 2, true)
			ON CONFLICT (user_id) DO UPDATE SET is_self_operated = true`, seller); err != nil {
			f.t.Fatal(err)
		}
	}
	aid, lid := ids.New(), ids.New()
	host := "relay-" + strings.ToLower(ids.RandomToken(4)) + ".example.com"
	short := strings.ToLower(ids.ShortCode())
	var pr any
	if status == enum.ListingPaused {
		pr = "seller"
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO assets (id, seller_id, name, base_url, base_host, protocol, source_tag, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint)
			VALUES ($1,$2,'a',$3,$4,1,2,'\x00','\x00','v1',$5)`, []any{aid, assetOwner, "https://" + host + "/v1", host, ids.RandomToken(8)}},
		{`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, weight, route_tier, engine_state, pause_reason)
			VALUES ($1,$2,$3,$4,'up',1,2,$5,$6,10,1,2,$7)`, []any{lid, aid, seller, model, short, status, pr}},
	} {
		if _, err := f.pool.Exec(f.ctx, q.sql, q.args...); err != nil {
			f.t.Fatal(err)
		}
	}
	return tlisting{ID: lid, Ext: ids.Format(ids.Listing, lid), Short: short}
}

func TestKeyCustomRoutesAPI(t *testing.T) {
	f := newTfx(t)
	f.model("m1")
	f.model("m2")
	uid, ck, csrf := f.user()
	seller, _, _ := f.user()
	platform, _, _ := f.user()
	a := f.listing("m1", seller, 0, enum.ListingListed, false)
	b := f.listing("m1", platform, 0, enum.ListingListed, true)
	p := f.listing("m1", seller, 0, enum.ListingPaused, false)
	dl := f.listing("m1", seller, 0, enum.ListingDelisted, false)
	other := f.listing("m2", seller, 0, enum.ListingListed, false)
	own := f.listing("m1", uid, 0, enum.ListingListed, false)
	po := f.listing("m1", platform, uid, enum.ListingListed, true) // 平台采购挂牌，资产是本人的

	r := f.call("POST", "/api/console/buy/keys", map[string]any{"name": "k", "disclosure_ack": true}, ck, csrf)
	if r.Status != 201 {
		t.Fatalf("create: %d %s", r.Status, r.Body)
	}
	kid := decode[CreatedDTO](t, r.Body).ID
	path := "/api/console/buy/keys/" + kid + "/routes"

	// 没配置：平台智能路由
	v := decode[RoutesDTO](t, f.call("GET", path, nil, ck, "").Body)
	if v.Mode != "smart" || len(v.Routes) != 0 {
		t.Fatalf("empty: %+v", v)
	}

	// 写入：挂牌 ID 或短码都可以；优先级、权重默认 1、100；暂停中的挂牌可以先配上（恢复后自动可用）
	r = f.call("PUT", path, map[string]any{"routes": []map[string]any{{"model_code": "m1", "targets": []map[string]any{
		{"listing": a.Ext, "priority": 1, "weight": 70},
		{"listing": strings.ToUpper(b.Short), "priority": 1, "weight": 30},
		{"listing": p.Short, "priority": 2},
	}}}}, ck, csrf)
	if r.Status != 200 {
		t.Fatalf("put: %d %s", r.Status, r.Body)
	}
	v = decode[RoutesDTO](t, r.Body)
	if v.Mode != "custom" || len(v.Routes) != 1 || v.Routes[0].Fallback != "smart" || v.Routes[0].UsableCount != 2 || len(v.Routes[0].Targets) != 3 {
		t.Fatalf("view: %s", r.Body)
	}
	t3 := v.Routes[0].Targets[2]
	if t3.Priority != 2 || t3.Weight != DefaultRouteWeight || t3.Usable || t3.Reason != "paused" || !v.Routes[0].Targets[1].SelfOperated {
		t.Fatalf("targets: %+v", v.Routes[0].Targets)
	}
	// Key 列表上能看到哪些模型配置了
	l := f.call("GET", "/api/console/buy/keys", nil, ck, "")
	if !strings.Contains(l.Body, `"custom_route_models":["m1"]`) {
		t.Fatalf("list: %s", l.Body)
	}
	// 账号开了「只用自营」：市场挂牌显示为与偏好冲突
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO routing_prefs (user_id, route_source, self_only) VALUES ($1, 1, true)`, uid); err != nil {
		t.Fatal(err)
	}
	v = decode[RoutesDTO](t, f.call("GET", path, nil, ck, "").Body)
	if !v.SelfOnly || v.Routes[0].Targets[0].Reason != "self_only" || v.Routes[0].UsableCount != 1 {
		t.Fatalf("self_only view: %+v", v)
	}

	bad := func(name string, routes any, wantStatus int, wantCode string) {
		t.Helper()
		r := f.call("PUT", path, map[string]any{"routes": routes}, ck, csrf)
		if r.Status != wantStatus || r.code() != wantCode {
			t.Fatalf("%s: %d %s", name, r.Status, r.Body)
		}
	}
	one := func(model, listing string, extra map[string]any) []map[string]any {
		t := map[string]any{"listing": listing}
		for k, v := range extra {
			t[k] = v
		}
		return []map[string]any{{"model_code": model, "targets": []map[string]any{t}}}
	}
	bad("own listing", one("m1", own.Short, nil), 403, "self_listing_not_allowed")
	bad("own procurement asset", one("m1", po.Ext, nil), 403, "self_listing_not_allowed")
	bad("other model", one("m1", other.Short, nil), 400, "invalid_request")
	bad("delisted", one("m1", dl.Short, nil), 400, "invalid_request")
	bad("unknown", one("m1", "zzzzzz", nil), 400, "invalid_request")
	bad("unknown model", one("nope", a.Short, nil), 400, "invalid_request")
	bad("priority 0", one("m1", a.Short, map[string]any{"priority": 0}), 400, "invalid_request")
	bad("priority 11", one("m1", a.Short, map[string]any{"priority": 11}), 400, "invalid_request")
	bad("weight 101", one("m1", a.Short, map[string]any{"weight": 101}), 400, "invalid_request")
	bad("fallback", []map[string]any{{"model_code": "m1", "fallback": "random", "targets": []map[string]any{{"listing": a.Short}}}}, 400, "invalid_request")
	bad("no targets", []map[string]any{{"model_code": "m1", "targets": []map[string]any{}}}, 400, "invalid_request")
	bad("dup listing", []map[string]any{{"model_code": "m1", "targets": []map[string]any{{"listing": a.Short}, {"listing": a.Ext}}}}, 400, "invalid_request")
	bad("dup model", []map[string]any{{"model_code": "m1", "targets": []map[string]any{{"listing": a.Short}}},
		{"model_code": "m1", "targets": []map[string]any{{"listing": b.Short}}}}, 400, "invalid_request")
	many := []map[string]any{}
	for i := 0; i < MaxRouteTargets+1; i++ {
		many = append(many, map[string]any{"listing": a.Short})
	}
	bad("too many targets", []map[string]any{{"model_code": "m1", "targets": many}}, 400, "invalid_request")

	// 模型范围：Key 限定了 m2 时不能给 m1 配
	if r := f.call("PATCH", "/api/console/buy/keys/"+kid, map[string]any{"model_scope": []string{"m2"}}, ck, csrf); r.Status != 200 {
		t.Fatalf("scope: %d %s", r.Status, r.Body)
	}
	bad("out of scope", one("m1", a.Short, nil), 400, "invalid_request")
	r = f.call("PUT", path, map[string]any{"routes": one("m2", other.Short, map[string]any{"priority": 3})}, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, `"fallback":"smart"`) {
		t.Fatalf("m2: %d %s", r.Status, r.Body)
	}
	// fallback = none
	r = f.call("PUT", path, map[string]any{"routes": []map[string]any{{"model_code": "m2", "fallback": "none", "targets": []map[string]any{{"listing": other.Short}}}}}, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, `"fallback":"none"`) {
		t.Fatalf("none: %d %s", r.Status, r.Body)
	}
	// 别人的 Key：404
	_, ock, ocsrf := f.user()
	if r := f.call("GET", path, nil, ock, ""); r.Status != 404 {
		t.Fatalf("other user get: %d", r.Status)
	}
	if r := f.call("PUT", path, map[string]any{"routes": []any{}}, ock, ocsrf); r.Status != 404 {
		t.Fatalf("other user put: %d", r.Status)
	}
	// 清空 = 回到平台智能路由；存储为 NULL
	r = f.call("PUT", path, map[string]any{"routes": nil}, ck, csrf)
	if r.Status != 200 || decode[RoutesDTO](t, r.Body).Mode != "smart" {
		t.Fatalf("clear: %d %s", r.Status, r.Body)
	}
	var isNull bool
	if err := f.pool.QueryRow(f.ctx, `SELECT custom_routes IS NULL FROM api_keys WHERE id = $1`, mustParseKey(t, kid)).Scan(&isNull); err != nil || !isNull {
		t.Fatalf("stored null: %v %v", isNull, err)
	}
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'api_key.routes'`, kid).Scan(&n); err != nil || n != 4 {
		t.Fatalf("audit: %d %v", n, err)
	}
}

func TestParseRoutes(t *testing.T) {
	if m, err := ParseRoutes(nil); m != nil || err != nil {
		t.Fatal("nil")
	}
	if m, err := ParseRoutes([]byte(`[]`)); m != nil || err != nil {
		t.Fatal("empty")
	}
	m, err := ParseRoutes([]byte(`[{"model":"x","fallback":"none","targets":[{"listing_id":9223372036854775000,"priority":2,"weight":7}]}]`))
	if err != nil || m["x"] == nil || m["x"].FallbackSmart() || m["x"].Targets[0].ListingID != 9223372036854775000 {
		t.Fatalf("parse: %+v %v", m, err)
	}
	if !(&RouteModel{}).FallbackSmart() {
		t.Fatal("default fallback is smart")
	}
}
