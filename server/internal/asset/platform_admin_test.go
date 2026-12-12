package asset_test

import (
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 管理端「上游平台」只读页只列平台自己（自营、托管）的货源，仅超管；待确认项（降幅异常、等确认的改价）与概况同一口径。
func TestAdminUpstreamPlatforms(t *testing.T) {
	k := newKit(t)
	f := newFakeSub2(t)
	devHosts(t, f.srv)
	s := k.Seller(enum.KYCEnterprise)
	r := s.Do("POST", "/api/console/sell/platforms", map[string]any{"name": "relayX", "base_url": f.srv.URL, "recharge_fx": "7.2",
		"markup_percent": "10", "platform_type": "generic", "sync_consent": false})
	pid := m(t, r, 200)["platform"].(map[string]any)["id"].(string)
	r = s.Do("POST", "/api/console/sell/platforms/"+pid+"/groups", map[string]any{"groups": []any{
		map[string]any{"name": "默认分组", "api_key": "sk-manual-aaa-1", "protocol": "openai", "mult": "0.8"},
	}})
	a1 := m(t, r, 200)["groups"].([]any)[0].(map[string]any)["asset_id"].(string)
	a1N, _ := ids.Parse(ids.Asset, a1)
	runDiscovery(t, k)

	sup := k.Staff(enum.RoleSuper)
	// 第三方卖家的平台不列
	got := m(t, sup.Do("GET", "/api/admin/upstream-platforms", nil), 200)
	if len(got["platforms"].([]any)) != 0 || got["status"].(map[string]any)["platforms"].(float64) != 0 {
		t.Fatalf("third party listed %v", got)
	}
	// 运营、财务 403（成本只给超管看）
	for _, role := range []int16{enum.RoleOperator, enum.RoleFinance} {
		if r := k.Staff(role).Do("GET", "/api/admin/upstream-platforms", nil); r.Status != 403 {
			t.Fatalf("role %d: %d", role, r.Status)
		}
		if r := k.Staff(role).Do("GET", "/api/admin/upstream-platforms/summary", nil); r.Status != 403 {
			t.Fatalf("summary role %d: %d", role, r.Status)
		}
	}

	// 设为平台自营：列出 平台 → 分组 → 挂牌
	k.Exec(`UPDATE seller_profiles SET is_self_operated = true WHERE user_id = $1`, s.ID)
	r = sup.Do("GET", "/api/admin/upstream-platforms", nil)
	var out struct {
		Status    asset.UpstreamStatus `json:"status"`
		Platforms []struct {
			SellerName   string `json:"seller_name"`
			SelfOperated bool   `json:"self_operated"`
			Platform     struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"platform"`
			Balance struct {
				State string `json:"state"`
			} `json:"balance"`
			Groups []struct {
				AssetID   string `json:"asset_id"`
				GroupName string `json:"group_name"`
				Mult      struct {
					Mult *string `json:"mult"`
				} `json:"mult"`
				MarkupPPM    int64             `json:"markup_ppm"`
				CostListings []json.RawMessage `json:"cost_listings"`
				SyncFailure  *struct {
					State string `json:"state"`
				} `json:"sync_failure"`
			} `json:"groups"`
		} `json:"platforms"`
		Pending []asset.UpstreamPendingItem `json:"pending"`
	}
	if r.Status != 200 {
		t.Fatalf("list %d %s", r.Status, r.Body)
	}
	r.Decode(t, &out)
	if len(out.Platforms) != 1 || out.Platforms[0].Platform.ID != pid || !out.Platforms[0].SelfOperated || out.Platforms[0].SellerName == "" ||
		len(out.Platforms[0].Groups) != 1 || out.Platforms[0].Groups[0].AssetID != a1 || out.Platforms[0].Groups[0].Mult.Mult == nil ||
		*out.Platforms[0].Groups[0].Mult.Mult != "0.8" || out.Platforms[0].Groups[0].MarkupPPM != 100_000 || out.Platforms[0].Groups[0].SyncFailure != nil ||
		out.Status.Platforms != 1 || out.Status.Groups != 1 || out.Status.Pending != 0 || len(out.Pending) != 0 {
		t.Fatalf("self-op list %s", r.Body)
	}
	if strings.Contains(string(r.Body), "sk-manual") {
		t.Fatal("key leaked")
	}

	// 降幅异常待确认 + 读取失败 + 余额低于提醒线 → 概况与待确认项
	cid := ids.New()
	k.Exec(`INSERT INTO upstream_cost_changes (id, asset_id, seller_id, source, old_mult_ppm, new_mult_ppm, new_peak_ppm, anomaly, detected_at, confirmed_at)
		VALUES ($1, $2, $3, 3, 800000, 300000, 1000000, true, now(), now())`, cid, a1N, s.ID)
	k.Exec(`UPDATE assets SET cost_anomaly_change_id = $2, sync_state = $3 WHERE id = $1`, a1N, cid, enum.SyncStateShapeChanged)
	pidN, _ := ids.Parse(ids.SupplierPlatform, pid)
	k.Exec(`UPDATE supplier_platforms SET balance_nano = 1000, balance_alert_nano = 5000, balance_checked_at = now() WHERE id = $1`, pidN)
	sum := m(t, sup.Do("GET", "/api/admin/upstream-platforms/summary", nil), 200)
	if sum["pending"].(float64) != 1 || sum["anomaly"].(float64) != 1 || sum["sync_failed"].(float64) != 1 || sum["low_balance"].(float64) != 1 {
		t.Fatalf("summary %v", sum)
	}
	r = sup.Do("GET", "/api/admin/upstream-platforms", nil)
	r.Decode(t, &out)
	if len(out.Pending) != 1 || out.Pending[0].Kind != "anomaly" || out.Pending[0].AssetID != a1 || out.Pending[0].GroupName != "默认分组" ||
		out.Platforms[0].Groups[0].SyncFailure == nil || out.Platforms[0].Groups[0].SyncFailure.State != "shape_changed" {
		t.Fatalf("pending %s", r.Body)
	}
	// 卖家在卖家中心确认后清除
	k.Exec(`UPDATE upstream_cost_changes SET anomaly_ack_at = now() WHERE id = $1`, cid)
	if sum := m(t, sup.Do("GET", "/api/admin/upstream-platforms/summary", nil), 200); sum["pending"].(float64) != 0 {
		t.Fatalf("acked %v", sum)
	}

	// 等确认的改价：最近一次变动里 need_seller、挂牌此后没有新价格
	lid := ids.New()
	k.Exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, verify_status, listed_at)
		VALUES ($1, $2, $3, 'gpt-4o', 'gpt-4o', 1, 2, 'upa001', $4, 1, now())`, lid, a1N, s.ID, enum.ListingListed)
	res, _ := json.Marshal([]map[string]any{{"listing_id": ids.Format(ids.Listing, lid), "action": "need_seller", "note": "降价后低于模型限价下限"}})
	k.Exec(`INSERT INTO upstream_cost_changes (id, asset_id, seller_id, source, old_mult_ppm, new_mult_ppm, new_peak_ppm, results, detected_at, confirmed_at)
		VALUES ($1, $2, $3, 3, 800000, 700000, 1000000, $4, now() + interval '1 second', now() + interval '1 second')`, ids.New(), a1N, s.ID, res)
	r = sup.Do("GET", "/api/admin/upstream-platforms", nil)
	r.Decode(t, &out)
	if len(out.Pending) != 1 || out.Pending[0].Kind != "need_seller" || out.Pending[0].ListingID == nil || *out.Pending[0].ListingID != ids.Format(ids.Listing, lid) ||
		out.Status.NeedSeller != 1 {
		t.Fatalf("need_seller %s", r.Body)
	}
	// 卖家此后改了价：视为处理过
	k.Exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from, created_at)
		VALUES ($1, $2, 1000000, 2000000, 1000000, 1000000, now() + interval '2 seconds', now() + interval '2 seconds')`, ids.New(), lid)
	if sum := m(t, sup.Do("GET", "/api/admin/upstream-platforms/summary", nil), 200); sum["pending"].(float64) != 0 {
		t.Fatalf("repriced %v", sum)
	}
}
