package asset_test

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

type mapRow struct {
	UpstreamModel  string  `json:"upstream_model"`
	ModelCode      *string `json:"model_code"`
	DisplayName    *string `json:"display_name"`
	Listable       bool    `json:"listable"`
	CatalogMissing bool    `json:"catalog_missing"`
	Mapped         bool    `json:"mapped"`
	Suggest        *struct {
		In int64 `json:"price_in_micros_per_m"`
	} `json:"suggest"`
}

type mapGroup struct {
	AssetID string   `json:"asset_id"`
	Rows    []mapRow `json:"rows"`
}

func rowOf(t *testing.T, g mapGroup, up string) mapRow {
	t.Helper()
	for _, r := range g.Rows {
		if r.UpstreamModel == up {
			return r
		}
	}
	t.Fatalf("row %s missing in %+v", up, g.Rows)
	return mapRow{}
}

func codeOf(r mapRow) string {
	if r.ModelCode == nil {
		return ""
	}
	return *r.ModelCode
}

// 导入预览的手动模型对应：目录缺失的上游名对应到目录模型后重算建议价、可提交；同一分组一个平台模型只能对应一个上游名；
// 对应存在分组草稿上（预览、再次读取一致），取消后回到自动匹配。
func TestPlatformImportModelMap(t *testing.T) {
	k := newKit(t)
	k.Model("gpt-4.1", "OpenAI", 18_000_000, 72_000_000)
	k.Exec(`UPDATE models_catalog SET cost_basis_usd_in = 2500000, cost_basis_usd_out = 10000000, cost_basis_source = 'gw', cost_basis_date = '2026-11-20'
		WHERE model_code IN ('gpt-4o', 'gpt-4.1')`)
	f := newFakeSub2(t)
	devHosts(t, f.srv)
	s := k.Seller(enum.KYCEnterprise)
	cp := m(t, s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "relayM", "base_url": f.srv.URL, "recharge_fx": "1",
		"markup_percent": "10", "platform_type": "generic", "sync_consent": false}), 200)
	pid := cp["platform"].(map[string]any)["id"].(string)
	var gr struct {
		Groups []struct {
			AssetID *string `json:"asset_id"`
		} `json:"groups"`
	}
	r := s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"groups": []any{
		map[string]any{"name": "g1", "api_key": "sk-manual-map-1", "protocol": "openai", "mult": "0.8"},
		map[string]any{"name": "g2", "api_key": "sk-manual-map-2", "protocol": "anthropic", "mult": "1"},
	}})
	if r.Status != 200 {
		t.Fatalf("groups %d %s", r.Status, r.Body)
	}
	r.Decode(t, &gr)
	aid, aid2 := *gr.Groups[0].AssetID, *gr.Groups[1].AssetID
	put := func(a, up string, code any) (int, mapGroup, string) {
		r := s.Do("PUT", "/api/console/sell/platforms/"+pid+"/model-map", map[string]any{"asset_id": a, "upstream_model": up, "model_code": code})
		var out struct {
			Group mapGroup `json:"group"`
		}
		if r.Status == 200 {
			r.Decode(t, &out)
		}
		return r.Status, out.Group, string(r.Body)
	}
	// 检测未完成：409
	if st, _, b := put(aid, "my-custom-model", "gpt-4.1"); st != 409 {
		t.Fatalf("pending %d %s", st, b)
	}
	runDiscovery(t, k)
	preview := func() mapGroup {
		var pv struct {
			Groups []mapGroup `json:"groups"`
		}
		r := s.Do("GET", "/api/console/sell/platforms/"+pid+"/import-preview", nil)
		if r.Status != 200 {
			t.Fatalf("preview %d %s", r.Status, r.Body)
		}
		r.Decode(t, &pv)
		for _, g := range pv.Groups {
			if g.AssetID == aid {
				return g
			}
		}
		t.Fatal("group missing")
		return mapGroup{}
	}
	g := preview()
	if c := rowOf(t, g, "my-custom-model"); !c.CatalogMissing || c.Suggest != nil || c.Mapped {
		t.Fatalf("custom before %+v", c)
	}

	// 校验（对话模型缺基线可上架，走首个上架采集）：目录没有 400、不在检测结果里 400、协议不符 400、与自动匹配的行重复 409、别的卖家 404
	for _, c := range []struct {
		a, up string
		code  any
		st    int
	}{
		{aid, "my-custom-model", "no-such-model", 400},
		{aid, "not-listed-upstream", "gpt-4.1", 400},
		{aid2, "my-custom-model", "gpt-4.1", 400},
		{aid, "my-custom-model", "gpt-4o", 409},
		{aid, "my-custom-model", "GPT-4O-2024-08-06", 409}, // 别名解析到 gpt-4o
	} {
		if st, _, b := put(c.a, c.up, c.code); st != c.st {
			t.Fatalf("%v: %d %s", c, st, b)
		}
	}
	other := k.Seller(enum.KYCEnterprise)
	if r := other.Do("PUT", "/api/console/sell/platforms/"+pid+"/model-map", map[string]any{"asset_id": aid, "upstream_model": "my-custom-model", "model_code": "gpt-4.1"}); r.Status != 404 {
		t.Fatalf("other seller %d", r.Status)
	}

	// 目录缺失的上游名对应到 gpt-4.1：重算成本与建议价，可上架
	st, g, b := put(aid, "my-custom-model", "gpt-4.1")
	if st != 200 {
		t.Fatalf("map %d %s", st, b)
	}
	c := rowOf(t, g, "my-custom-model")
	if codeOf(c) != "gpt-4.1" || c.CatalogMissing || !c.Listable || !c.Mapped || c.Suggest == nil || c.DisplayName == nil {
		t.Fatalf("mapped row %+v", c)
	}
	// 持久化：再读预览一致
	if c2 := rowOf(t, preview(), "my-custom-model"); codeOf(c2) != "gpt-4.1" || !c2.Mapped || c2.Suggest == nil || c2.Suggest.In != c.Suggest.In {
		t.Fatalf("persisted %+v", c2)
	}
	// 覆盖自动匹配：gpt-4o-2024-08-06 → gpt-4.1 与已手动对应的 my-custom-model 冲突 409（错误里点名占用的上游名）
	if st, _, b := put(aid, "gpt-4o-2024-08-06", "gpt-4.1"); st != 409 || !strings.Contains(b, "my-custom-model") {
		t.Fatalf("override conflict %d %s", st, b)
	}
	// 改对应到 claude-sonnet-4：与自动匹配的 claude-sonnet-4-20250514 冲突 409
	if st, _, _ := put(aid, "gpt-4o-2024-08-06", "claude-sonnet-4"); st != 409 {
		t.Fatalf("auto conflict %d", st)
	}
	// 与自动匹配相同的对应不另存（mapped = false）
	st, g, _ = put(aid, "gpt-4o-2024-08-06", "gpt-4o")
	if r := rowOf(t, g, "gpt-4o-2024-08-06"); st != 200 || r.Mapped || codeOf(r) != "gpt-4o" {
		t.Fatalf("same as auto %d %+v", st, r)
	}
	aN, _ := ids.Parse(ids.Asset, aid)
	if n := k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND import_model_map = '{"my-custom-model": "gpt-4.1"}'::jsonb`, aN); n != 1 {
		t.Fatalf("stored map %d", n)
	}

	// 提交：按预览行（model_code + upstream_model）提交成功
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/submit", map[string]any{"accept_terms": true, "terms_version": "2026-11-21", "groups": []any{
		map[string]any{"asset_id": aid, "listings": []any{map[string]any{"model_code": codeOf(c), "upstream_model": c.UpstreamModel,
			"price_in_micros_per_m": c.Suggest.In, "price_out_micros_per_m": c.Suggest.In * 4, "cache_supported": false}}}}})
	if r.Status != 200 || !strings.Contains(string(r.Body), `"ok":true`) {
		t.Fatalf("submit %d %s", r.Status, r.Body)
	}
	if n := k.Count(`SELECT count(*) FROM listings WHERE asset_id = $1 AND model_code = 'gpt-4.1' AND upstream_model = 'my-custom-model'`, aN); n != 1 {
		t.Fatalf("listing %d", n)
	}

	// 取消对应：回到目录缺失
	st, g, b = put(aid, "my-custom-model", nil)
	if c := rowOf(t, g, "my-custom-model"); st != 200 || !c.CatalogMissing || c.Mapped || c.ModelCode != nil {
		t.Fatalf("unmap %d %s", st, b)
	}

	// 取消对应也按改后的对应关系查重：自动匹配 gpt-4o 的行改对应到 gpt-4.1，目录缺失的行再对应到 gpt-4o，
	// 此时取消前者会让它回到 gpt-4o 与后者冲突：409（点名占用的上游名），对应关系不变
	if st, _, b := put(aid, "gpt-4o-2024-08-06", "gpt-4.1"); st != 200 {
		t.Fatalf("remap auto %d %s", st, b)
	}
	if st, _, b := put(aid, "my-custom-model", "gpt-4o"); st != 200 {
		t.Fatalf("map custom to freed code %d %s", st, b)
	}
	if st, _, b := put(aid, "gpt-4o-2024-08-06", nil); st != 409 || !strings.Contains(b, "my-custom-model") {
		t.Fatalf("clear conflict %d %s", st, b)
	}
	if n := k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND import_model_map = '{"my-custom-model": "gpt-4o", "gpt-4o-2024-08-06": "gpt-4.1"}'::jsonb`, aN); n != 1 {
		t.Fatalf("map after refused clear %d", n)
	}
	// 先取消目录缺失行的对应，再取消前者：200
	if st, _, b := put(aid, "my-custom-model", ""); st != 200 {
		t.Fatalf("clear custom %d %s", st, b)
	}
	st, g, b = put(aid, "gpt-4o-2024-08-06", nil)
	if r := rowOf(t, g, "gpt-4o-2024-08-06"); st != 200 || r.Mapped || codeOf(r) != "gpt-4o" {
		t.Fatalf("clear auto %d %s", st, b)
	}
}
