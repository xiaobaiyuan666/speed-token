package asset_test

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

type routeItem struct {
	Asset, Slot, Origin, BasePath string
	Rev                           int64 // p 槽位是 pending_version_id（雪花 ID），这里经 float64 解码，比较时同样换算
	Sealed                        []byte
}

func TestEgressRoutes(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCIndividual)
	now := k.Clock.Now()
	setProxy := func(assetID int64, sealed string, rev int) {
		k.Exec(`UPDATE assets SET proxy_scheme = 3, proxy_host = 'proxy.example.net', proxy_port = 1080, proxy_user_set = true,
			proxy_sealed = $2::bytea, proxy_rev = $3 WHERE id = $1`, assetID, []byte(sealed), rev)
	}
	newVersion := func(assetID int64) int64 {
		vid := ids.New()
		k.Exec(`INSERT INTO asset_versions (id, asset_id, version_no, snapshot) VALUES ($1, $2, (SELECT count(*) + 1 FROM asset_versions WHERE asset_id = $2), '{}')`, vid, assetID)
		return vid
	}

	plain := k.Listing(s.ID, "plain.example.com", "gpt-4o", enum.ListingListed, 1_000_000, 2_000_000, now.Add(-time.Hour))
	listed := k.Listing(s.ID, "relay.example.com", "gpt-4o", enum.ListingListed, 1_000_000, 2_000_000, now.Add(-time.Hour))
	k.Exec(`UPDATE assets SET base_url = 'https://relay.example.com:8443/v1/', base_port = 8443 WHERE id = $1`, listed.AssetID)
	setProxy(listed.AssetID, "sealed-formal", 2)
	delisted := k.Listing(s.ID, "gone.example.com", "gpt-4o", enum.ListingDelisted, 1_000_000, 2_000_000, now.Add(-time.Hour))
	setProxy(delisted.AssetID, "sealed-gone", 0)
	draft := k.Listing(s.ID, "draft.example.com", "gpt-4o", enum.ListingDraft, 1_000_000, 2_000_000, now)
	setProxy(draft.AssetID, "sealed-draft", 0)

	get := func() (string, map[string]routeItem, string) {
		t.Helper()
		r := k.Anon().Do("GET", "/internal/egress/routes", nil)
		if r.Status != 200 {
			t.Fatalf("routes %d %s", r.Status, r.Body)
		}
		m := r.M(t)
		out := map[string]routeItem{}
		for _, x := range m["routes"].([]any) {
			o := x.(map[string]any)
			sealed, err := base64.StdEncoding.DecodeString(o["sealed"].(string))
			if err != nil {
				t.Fatal(err)
			}
			it := routeItem{Asset: o["asset"].(string), Slot: o["slot"].(string), Origin: o["origin"].(string),
				BasePath: o["base_path"].(string), Rev: int64(o["rev"].(float64)), Sealed: sealed}
			out[it.Asset+"/"+it.Slot] = it
		}
		return m["version"].(string), out, string(r.Body)
	}
	key := func(id int64, slot string) string { return ids.Format(ids.Asset, id) + "/" + slot }

	ver, routes, body := get()
	if len(routes) != 2 {
		t.Fatalf("routes = %v", routes)
	}
	f := routes[key(listed.AssetID, "f")]
	if f.Origin != "https://relay.example.com:8443" || f.BasePath != "/v1" || f.Rev != 2 || string(f.Sealed) != "sealed-formal" {
		t.Fatalf("在册资产 f 槽位 = %+v", f)
	}
	if d := routes[key(draft.AssetID, "f")]; d.Origin != "https://draft.example.com:443" || string(d.Sealed) != "sealed-draft" {
		t.Fatalf("24 小时内草稿 = %+v", d)
	}
	for _, id := range []int64{plain.AssetID, delisted.AssetID} {
		if _, ok := routes[key(id, "f")]; ok {
			t.Fatalf("不该有路由：%s", ids.Format(ids.Asset, id))
		}
	}
	if strings.Contains(body, "proxy.example.net") || strings.Contains(body, "1080") {
		t.Fatalf("路由表里出现了明文代理地址：%s", body)
	}
	if r := k.Anon().Do("GET", "/internal/egress/routes?version="+ver, nil); r.Status != 304 {
		t.Fatalf("同版本应 304：%d", r.Status)
	}

	// 换代理（kind 5）待生效：p 槽位取新密文，rev = pending_version_id（每次待生效变更唯一，审查问题 1）；f 槽位不变
	vid := newVersion(listed.AssetID)
	k.Exec(`UPDATE assets SET pending_kind = 5, pending_version_id = $2, pending_proxy_scheme = 1, pending_proxy_host = 'p2.example.net',
		pending_proxy_port = 3128, pending_proxy_sealed = 'sealed-pending'::bytea WHERE id = $1`, listed.AssetID, vid)
	ver2, routes, _ := get()
	if ver2 == ver {
		t.Fatal("换代理后版本号没变")
	}
	if r := k.Anon().Do("GET", "/internal/egress/routes?version="+ver, nil); r.Status != 200 {
		t.Fatalf("旧版本号应 200：%d", r.Status)
	}
	p := routes[key(listed.AssetID, "p")]
	if p.Rev != int64(float64(vid)) || string(p.Sealed) != "sealed-pending" || p.Origin != "https://relay.example.com:8443" {
		t.Fatalf("p 槽位 = %+v", p)
	}
	if string(routes[key(listed.AssetID, "f")].Sealed) != "sealed-formal" {
		t.Fatal("f 槽位被待生效变更影响")
	}

	// 「去掉代理」：没有 p 槽位（验真流量直连）
	k.Exec(`UPDATE assets SET pending_proxy_scheme = NULL, pending_proxy_host = NULL, pending_proxy_port = NULL, pending_proxy_sealed = NULL,
		pending_proxy_clear = true WHERE id = $1`, listed.AssetID)
	if _, routes, _ = get(); len(routes) != 2 {
		t.Fatalf("去掉代理不应有 p 槽位：%v", routes)
	}

	// 换地址（kind 4）待生效：p 槽位沿用正式代理，origin 取新地址
	k.Exec(`UPDATE assets SET pending_proxy_clear = false, pending_kind = 4, pending_base_url = 'https://new.example.com/api',
		pending_base_host = 'new.example.com', pending_base_port = 443 WHERE id = $1`, listed.AssetID)
	_, routes, _ = get()
	p = routes[key(listed.AssetID, "p")]
	if p.Origin != "https://new.example.com:443" || p.BasePath != "/api" || p.Rev != int64(float64(vid)) || string(p.Sealed) != "sealed-formal" {
		t.Fatalf("换地址 p 槽位 = %+v", p)
	}
	// 没配代理的资产换地址：没有路由
	vid2 := newVersion(plain.AssetID)
	k.Exec(`UPDATE assets SET pending_kind = 3, pending_version_id = $2 WHERE id = $1`, plain.AssetID, vid2)
	if _, routes, _ = get(); len(routes) != 3 {
		t.Fatalf("没配代理的资产不该进路由表：%v", routes)
	}
	// 草稿超过 24 小时不再进路由表（updated_at 由触发器取库时间，这里把业务时钟拨到 25 小时后）
	k.Clock.Set(time.Now().Add(25 * time.Hour))
	if _, routes, _ = get(); len(routes) != 2 {
		t.Fatalf("过期草稿仍在路由表：%v", routes)
	}
	if _, ok := routes[key(draft.AssetID, "f")]; ok {
		t.Fatal("过期草稿仍在路由表")
	}
}

func TestAssetProxyConstraints(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCIndividual)
	f := k.Listing(s.ID, "c.example.com", "gpt-4o", enum.ListingListed, 1_000_000, 2_000_000, k.Clock.Now())
	bad := []string{
		`UPDATE assets SET egress_line = 'hk' WHERE id = $1`,
		`UPDATE assets SET proxy_host = 'x.example.com' WHERE id = $1`,                                                       // 只有主机没有类型
		`UPDATE assets SET proxy_scheme = 4, proxy_host = 'x.example.com', proxy_port = 1, proxy_sealed = 'x' WHERE id = $1`, // 类型越界
		`UPDATE assets SET proxy_user_set = true WHERE id = $1`,                                                              // 没代理却标记配了账号
		`UPDATE assets SET pending_proxy_clear = true WHERE id = $1`,                                                         // 没挂在 pending_kind = 5 上
		`UPDATE assets SET pending_kind = 6, pending_version_id = (SELECT id FROM asset_versions LIMIT 1) WHERE id = $1`,
	}
	vid := ids.New()
	k.Exec(`INSERT INTO asset_versions (id, asset_id, version_no, snapshot) VALUES ($1, $2, 1, '{}')`, vid, f.AssetID)
	for _, q := range bad {
		if _, err := k.D.DB.Exec(k.Ctx(), q, f.AssetID); err == nil {
			t.Fatalf("应被约束拒绝：%s", q)
		}
	}
	// kind 5 必须带代理变更（新代理或去掉代理）
	if _, err := k.D.DB.Exec(k.Ctx(), `UPDATE assets SET pending_kind = 5, pending_version_id = $2 WHERE id = $1`, f.AssetID, vid); err == nil {
		t.Fatal("kind 5 没有代理变更应被拒绝")
	}
	k.Exec(`UPDATE assets SET pending_kind = 5, pending_version_id = $2, pending_proxy_clear = true WHERE id = $1`, f.AssetID, vid)
	k.Exec(`UPDATE assets SET pending_kind = 4, pending_proxy_clear = false WHERE id = $1`, f.AssetID)
	k.Exec(`UPDATE assets SET proxy_scheme = 2, proxy_host = 'x.example.com', proxy_port = 443, proxy_sealed = 'x', proxy_user_set = true WHERE id = $1`, f.AssetID)
	if n := k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND proxy_rev = 0 AND egress_line IS NULL`, f.AssetID); n != 1 {
		t.Fatal("默认值不对")
	}
}
