package asset_test

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 挂牌能力声明：校验、声明 → 待核实（1）、取消 → 未声明（0）、已核实的不被声明改写、DTO 带出能力与模型类型、写审计。
func TestListingCapabilities(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-caps-1")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-caps-1")
	row := map[string]any{"model_code": "gpt-4o", "upstream_model": "gpt-4o-2024-08-06", "price_in_micros_per_m": 12_000_000, "price_out_micros_per_m": 48_000_000}
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{row}}); r.Status != 200 {
		t.Fatalf("put listings %d %s", r.Status, r.Body)
	}
	det := s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any)[0].(map[string]any)
	id := det["id"].(string)
	l := lid(t, id)
	if det["model_kind"] != "chat" {
		t.Fatalf("model_kind %v", det["model_kind"])
	}
	if c := det["capabilities"].(map[string]any); c["tools"] != "none" || c["json_mode"] != "none" {
		t.Fatalf("caps %v", c)
	}
	url := "/api/console/sell/listings/" + id + "/capabilities"
	for _, bad := range []map[string]any{
		{"context_length": 0},
		{"context_length": 100_000_000},
		{"max_output": 9000, "context_length": 8000},
		{"ttft_p50_ms": 0},
	} {
		if r := s.Do("PUT", url, bad); r.Status != 400 {
			t.Fatalf("bad %v → %d %s", bad, r.Status, r.Body)
		}
	}
	// 别人的挂牌 404
	if r := k.Seller(enum.KYCIndividual).Do("PUT", url, map[string]any{"tools": true}); r.Status != 404 {
		t.Fatalf("other seller %d", r.Status)
	}
	r := s.Do("PUT", url, map[string]any{"tools": true, "json_mode": true, "context_length": 64000, "max_output": 4096, "ttft_p50_ms": 900})
	if r.Status != 200 {
		t.Fatalf("put caps %d %s", r.Status, r.Body)
	}
	c := r.M(t)["capabilities"].(map[string]any)
	if c["tools"] != "declared" || c["json_mode"] != "declared" || c["vision"] != "none" {
		t.Fatalf("caps %v", c)
	}
	var ct, cv, cj int16
	var dt, dj bool
	var dctx, dout, dttft *int
	if err := k.D.DB.QueryRow(ctx, `SELECT cap_tools, cap_vision, cap_json, declared_tools, declared_json, declared_context_len, declared_max_output, declared_ttft_p50_ms
		FROM listings WHERE id = $1`, l).Scan(&ct, &cv, &cj, &dt, &dj, &dctx, &dout, &dttft); err != nil {
		t.Fatal(err)
	}
	if ct != 1 || cv != 0 || cj != 1 || !dt || !dj || dctx == nil || *dctx != 64000 || *dout != 4096 || *dttft != 900 {
		t.Fatalf("row %d %d %d %v %v %v", ct, cv, cj, dt, dj, dctx)
	}
	var n int
	_ = k.D.DB.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'listing.capabilities' AND object_id = $1`, id).Scan(&n)
	if n != 1 {
		t.Fatalf("audit %d", n)
	}
	// 已核实支持（2）的取消声明保持 2；待核实（1）的取消声明回 0
	if _, err := k.D.DB.Exec(ctx, `UPDATE listings SET cap_tools = 2 WHERE id = $1`, l); err != nil {
		t.Fatal(err)
	}
	r = s.Do("PUT", url, map[string]any{})
	if r.Status != 200 {
		t.Fatalf("clear %d %s", r.Status, r.Body)
	}
	c = r.M(t)["capabilities"].(map[string]any)
	if c["tools"] != "supported" || c["json_mode"] != "none" {
		t.Fatalf("after clear %v", c)
	}
	if r := s.Do("GET", "/api/console/sell/listings", nil); r.Status != 200 {
		t.Fatalf("my listings %d", r.Status)
	}

	// 向量模型挂牌（收尾）：DTO 带 model_kind = embedding；只能声明上下文长度
	k.Model("text-embedding-3-small", "OpenAI", 20_000, 0)
	k.Exec(`UPDATE models_catalog SET kind = 2 WHERE model_code = 'text-embedding-3-small'`)
	erow := map[string]any{"model_code": "text-embedding-3-small", "upstream_model": "text-embedding-3-small", "price_in_micros_per_m": 20_000, "price_out_micros_per_m": 0}
	if r := s.Do("PUT", "/api/console/sell/assets/"+p.AssetID+"/listings", map[string]any{"listings": []any{row, erow}}); r.Status != 200 {
		t.Fatalf("put embed listing %d %s", r.Status, r.Body)
	}
	var eid string
	for _, x := range s.Do("GET", "/api/console/sell/assets/"+p.AssetID, nil).M(t)["listings"].([]any) {
		m := x.(map[string]any)
		if m["model_code"] == "text-embedding-3-small" {
			eid = m["id"].(string)
			if m["model_kind"] != "embedding" {
				t.Fatalf("embed kind %v", m["model_kind"])
			}
		}
	}
	if r := s.Do("PUT", "/api/console/sell/listings/"+eid+"/capabilities", map[string]any{"tools": true}); r.Status != 400 {
		t.Fatalf("embed tools %d", r.Status)
	}
	if r := s.Do("PUT", "/api/console/sell/listings/"+eid+"/capabilities", map[string]any{"context_length": 8192}); r.Status != 200 {
		t.Fatalf("embed ctx %d %s", r.Status, r.Body)
	}
}
