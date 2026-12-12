package market

import (
	"context"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerFoldKey(t *testing.T) {
	h, err := crypto.NewHasher("fold-test-pepper-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	a, b := SellerFoldKey(h, 42), SellerFoldKey(h, 43)
	if len(a) != 16 || a == b || a != SellerFoldKey(h, 42) || a != h.Hash("seller_fold", "42")[:16] {
		t.Fatalf("fold key %q %q", a, b)
	}
	if n := SellerFoldKey(nil, 42); len(n) != 16 || n == a || n != SellerFoldKey(nil, 42) {
		t.Fatalf("nil hasher fold key %q", n)
	}
}

// 报价表与挂牌详情的「卖家 · 分组」：平台分组资产带分组名与分组说明，同一卖家折叠键相同；
// 卖家没有昵称时显示平台名；已删除的平台不再带分组名。
func TestQuotesSellerGroup(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	hs, err := crypto.NewHasher("fold-test-pepper-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	w.d.Hasher = hs
	seller := testfx.Seller(t, p, enum.KYCEnterprise, false)
	plat := ids.New()
	if _, err := p.Exec(ctx, `INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, recharge_fx_ppm, markup_ppm)
		VALUES ($1, $2, 'DemoCloud', 'https://up.example.com', 'up.example.com', 7200000, 100000)`, plat, seller); err != nil {
		t.Fatal(err)
	}
	g1 := testfx.Asset(t, p, seller, "fc-max", "up.example.com", false)
	g2 := testfx.Asset(t, p, seller, "fc-pro", "up.example.com", false)
	if _, err := p.Exec(ctx, `UPDATE assets SET platform_id = $2, group_name = 'claude-max', group_note = 'full model, 1M ctx' WHERE id = $1`, g1, plat); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE assets SET platform_id = $2, group_name = 'claude-pro' WHERE id = $1`, g2, plat); err != nil {
		t.Fatal(err)
	}
	_, sh1 := testfx.Listing(t, p, g1, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 14_000_000, PriceOut: 70_000_000})
	_, sh2 := testfx.Listing(t, p, g2, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 16_000_000, PriceOut: 80_000_000})

	r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	by := map[string]map[string]any{}
	for _, it := range r.Body["items"].([]any) {
		m := it.(map[string]any)
		by[m["short_code"].(string)] = m
	}
	q1, q2, qa := by[sh1], by[sh2], by[w.shA]
	if q1 == nil || q2 == nil || qa == nil {
		t.Fatalf("missing rows %s", r.Raw)
	}
	if q1["seller_name"] != "DemoCloud" || q1["group_name"] != "claude-max" || q2["group_name"] != "claude-pro" {
		t.Fatalf("platform rows %v / %v", q1, q2)
	}
	if q1["seller_display_name"] != "fc-max" { // 原字段不变：没有昵称时为资产名
		t.Fatalf("seller_display_name %v", q1["seller_display_name"])
	}
	fk := SellerFoldKey(hs, seller)
	if q1["seller_fold_key"] != fk || q2["seller_fold_key"] != fk || qa["seller_fold_key"] == fk || qa["seller_fold_key"] != SellerFoldKey(hs, w.s1) {
		t.Fatalf("fold keys %v %v %v", q1["seller_fold_key"], q2["seller_fold_key"], qa["seller_fold_key"])
	}
	if qa["group_name"] != nil || qa["seller_name"] != qa["seller_display_name"] {
		t.Fatalf("non-platform row %v", qa)
	}
	if _, ok := q1["group_note"]; ok {
		t.Fatal("报价表不带分组说明")
	}

	// 挂牌详情：分组说明（卖家自述）；设了昵称后 seller_name 用昵称
	if _, err := p.Exec(ctx, `UPDATE users SET nickname = 'DemoHub' WHERE id = $1`, seller); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": sh1}, nil)
	if r.Code != 200 || r.Body["seller_name"] != "DemoHub" || r.Body["seller_display_name"] != "DemoHub" || r.Body["group_name"] != "claude-max" ||
		r.Body["group_note"] != "full model, 1M ctx" || r.Body["seller_fold_key"] != fk {
		t.Fatalf("listing detail %d %s", r.Code, r.Raw)
	}
	// 可信报告页（买家看到的挂牌详情页）同口径，并带暂停原因码
	if _, err := p.Exec(ctx, `UPDATE listings SET status = $2, pause_reason = 'upstream_cost', paused_by = $3 WHERE short_code = $1`,
		sh1, enum.ListingPaused, enum.PausedBySystem); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.trustReport, ctx, "/x", map[string]string{"short_code": sh1}, nil)
	if r.Code != 200 || r.Body["seller_name"] != "DemoHub" || r.Body["group_name"] != "claude-max" || r.Body["group_note"] != "full model, 1M ctx" ||
		r.Body["pause_reason"] != "upstream_cost" || r.Body["status"] != "paused" {
		t.Fatalf("trust report %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": sh2}, nil)
	if r.Code != 200 || r.Body["group_note"] != nil || r.Body["group_name"] != "claude-pro" {
		t.Fatalf("listing detail 2 %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": w.shA}, nil)
	if r.Code != 200 || r.Body["group_name"] != nil || r.Body["group_note"] != nil || r.Body["seller_name"] == "" {
		t.Fatalf("listing detail non-platform %d %s", r.Code, r.Raw)
	}

	// 平台软删除后（即使 platform_id 还没被置空）不再显示分组名，卖家名回落资产名
	if _, err := p.Exec(ctx, `UPDATE supplier_platforms SET deleted_at = now() WHERE id = $1`, plat); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `UPDATE users SET nickname = NULL WHERE id = $1`, seller); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": sh1}, nil)
	if r.Code != 200 || r.Body["group_name"] != nil || r.Body["group_note"] != nil || r.Body["seller_name"] != "fc-max" {
		t.Fatalf("deleted platform %d %s", r.Code, r.Raw)
	}
}

// 评估 G1：平台自营卖家导入的上游平台分组，对外一律显示「SpeedToken 自营」——报价表的资产名、卖家展示名、卖家名都不露
// 「上游平台 · 分组」资产名，也不下发分组名与分组说明；公开卖家列表同样显示自营展示名。设了昵称时用昵称（兜底规则不变）。
func TestSelfOperatedHidesUpstreamGroup(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	p := w.d.DB
	self := testfx.Seller(t, p, enum.KYCEnterprise, true)
	plat := ids.New()
	if _, err := p.Exec(ctx, `INSERT INTO supplier_platforms (id, seller_id, name, base_url, base_host, recharge_fx_ppm, markup_ppm)
		VALUES ($1, $2, 'DemoCloud', 'https://up.example.com', 'up.example.com', 7200000, 100000)`, plat, self); err != nil {
		t.Fatal(err)
	}
	g := testfx.Asset(t, p, self, "DemoCloud · claude-Max", "up.example.com", false)
	if _, err := p.Exec(ctx, `UPDATE assets SET platform_id = $2, group_name = 'claude-Max', group_note = 'full' WHERE id = $1`, g, plat); err != nil {
		t.Fatal(err)
	}
	_, sh := testfx.Listing(t, p, g, testfx.ListingOpt{Model: "gpt-4o", PriceIn: 14_000_000, PriceOut: 70_000_000})

	r := call(t, w.h.quotes, ctx, "/x", map[string]string{"code": "gpt-4o"}, nil)
	var q map[string]any
	for _, it := range r.Body["items"].([]any) {
		if m := it.(map[string]any); m["short_code"] == sh {
			q = m
		}
	}
	if q == nil || q["asset_name"] != "SpeedToken 自营" || q["seller_display_name"] != "SpeedToken 自营" || q["seller_name"] != "SpeedToken 自营" || q["group_name"] != nil {
		t.Fatalf("self-operated quote %v", q)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": sh}, nil)
	if r.Code != 200 || r.Body["seller_name"] != "SpeedToken 自营" || r.Body["group_name"] != nil || r.Body["group_note"] != nil {
		t.Fatalf("self-operated listing %d %s", r.Code, r.Raw)
	}
	r = call(t, w.h.sellers, ctx, "/", nil, nil)
	found := false
	for _, it := range r.Body["items"].([]any) {
		m := it.(map[string]any)
		if m["seller_ref"] == SellerRef(self) {
			found = true
			if m["display_name"] != "SpeedToken 自营" {
				t.Fatalf("self-operated seller row %v", m)
			}
		}
	}
	if !found {
		t.Fatalf("self-operated seller missing %s", r.Raw)
	}
	// 设了昵称：用昵称（与 sellerNameCol 同一兜底顺序）
	if _, err := p.Exec(ctx, `UPDATE users SET nickname = 'SpeedToken' WHERE id = $1`, self); err != nil {
		t.Fatal(err)
	}
	r = call(t, w.h.listing, ctx, "/x", map[string]string{"short_code": sh}, nil)
	if r.Code != 200 || r.Body["seller_name"] != "SpeedToken" || r.Body["group_name"] != nil {
		t.Fatalf("self-operated listing with nickname %d %s", r.Code, r.Raw)
	}
}
