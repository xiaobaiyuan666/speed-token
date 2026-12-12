package catalog

import (
	"testing"

	"speedtoken/server/internal/platform/httpx"
)

// 模型目录的成本基准价（微美元 / 百万 token）、来源与日期；填了任一基准价时来源、日期必填。
func TestModelCostBasis(t *testing.T) {
	d, m, _ := setup(t)
	ctx := opCtx()
	create := httpx.Handle(m.create)
	patch := httpx.Handle(m.patch)

	// 新建时带基准价但缺来源 / 日期 → 400
	b := validModel("gpt-basis")
	b["cost_basis_usd_in_micros"] = 2_500_000
	if r := do(t, create, ctx, "POST", "/api/admin/models", b, nil); r.Code != 400 {
		t.Fatalf("missing source: %d %s", r.Code, r.Raw)
	}
	b["cost_basis_source"] = "OpenAI 官网价格页"
	if r := do(t, create, ctx, "POST", "/api/admin/models", b, nil); r.Code != 400 {
		t.Fatalf("missing date: %d %s", r.Code, r.Raw)
	}
	b["cost_basis_date"] = "2026-11-20"
	b["cost_basis_usd_out_micros"] = 10_000_000
	r := do(t, create, ctx, "POST", "/api/admin/models", b, nil)
	if r.Code != 201 || r.Body["cost_basis_usd_in_micros"].(float64) != 2_500_000 || r.Body["cost_basis_usd_out_micros"].(float64) != 10_000_000 ||
		r.Body["cost_basis_usd_cache_read_micros"] != nil || r.Body["cost_basis_source"] != "OpenAI 官网价格页" || r.Body["cost_basis_date"] != "2026-11-20" {
		t.Fatalf("create: %d %s", r.Code, r.Raw)
	}
	var in, out *int64
	if err := d.DB.QueryRow(ctx, `SELECT cost_basis_usd_in, cost_basis_usd_cache_write FROM models_catalog WHERE model_code = 'gpt-basis'`).Scan(&in, &out); err != nil ||
		in == nil || *in != 2_500_000 || out != nil {
		t.Fatalf("db %v %v %v", in, out, err)
	}

	pv := map[string]string{"code": "gpt-basis"}
	// 负数、日期格式不对 → 400
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"cost_basis_usd_cache_read_micros": -1}, pv); r.Code != 400 {
		t.Fatalf("negative: %d", r.Code)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"cost_basis_date": "2026/11/20"}, pv); r.Code != 400 {
		t.Fatalf("bad date: %d", r.Code)
	}
	// 补缓存价；再清空来源（仍有基准价）→ 400
	r = do(t, patch, ctx, "PATCH", "/x", map[string]any{"cost_basis_usd_cache_read_micros": 250_000, "cost_basis_usd_cache_write_micros": 2_500_000}, pv)
	if r.Code != 200 || r.Body["cost_basis_usd_cache_read_micros"].(float64) != 250_000 || r.Body["cost_basis_usd_cache_write_micros"].(float64) != 2_500_000 {
		t.Fatalf("patch cache: %d %s", r.Code, r.Raw)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"cost_basis_source": nil}, pv); r.Code != 400 {
		t.Fatalf("clear source with basis: %d", r.Code)
	}
	// 四项都清空后可以清掉来源与日期
	r = do(t, patch, ctx, "PATCH", "/x", map[string]any{"cost_basis_usd_in_micros": nil, "cost_basis_usd_out_micros": nil, "cost_basis_usd_cache_read_micros": nil,
		"cost_basis_usd_cache_write_micros": nil, "cost_basis_source": nil, "cost_basis_date": nil}, pv)
	if r.Code != 200 || r.Body["cost_basis_usd_in_micros"] != nil || r.Body["cost_basis_source"] != nil || r.Body["cost_basis_date"] != nil {
		t.Fatalf("clear all: %d %s", r.Code, r.Raw)
	}
}
