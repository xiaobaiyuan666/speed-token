package catalog

import (
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 目录模型类型 kind（chat / embedding / rerank）的新建、修改与限制。
func TestModelKind(t *testing.T) {
	d, m, _ := setup(t)
	ctx := opCtx()
	create, patch := httpx.Handle(m.create), httpx.Handle(m.patch)

	r := do(t, create, ctx, "POST", "/api/admin/models", validModel("gpt-k"), nil)
	if r.Code != 201 || r.Body["kind"] != "chat" {
		t.Fatalf("default kind: %d %s", r.Code, r.Raw)
	}
	emb := validModel("text-emb-k")
	emb["kind"] = "embedding"
	emb["ref_price_out_micros_per_m"] = 0
	delete(emb, "max_output_tokens")
	r = do(t, create, ctx, "POST", "/api/admin/models", emb, nil)
	if r.Code != 201 || r.Body["kind"] != "embedding" {
		t.Fatalf("embedding create: %d %s", r.Code, r.Raw)
	}
	bad := validModel("bad-kind")
	bad["kind"] = "vision"
	if r := do(t, create, ctx, "POST", "/api/admin/models", bad, nil); r.Code != 400 {
		t.Fatalf("bad kind: %d %s", r.Code, r.Raw)
	}
	pv := map[string]string{"code": "gpt-k"}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"kind": "rerank"}, pv); r.Code != 200 || r.Body["kind"] != "rerank" {
		t.Fatalf("patch kind: %d %s", r.Code, r.Raw)
	}
	// 有未下架的挂牌（含暂停）：不能改类型；其他字段照常可改
	s := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	a := testfx.Asset(t, d.DB, s, "A", "relay.example.com", false)
	testfx.Listing(t, d.DB, a, testfx.ListingOpt{Model: "gpt-k", PriceIn: 1_000_000, PriceOut: 0, Status: enum.ListingPaused, PauseReason: "seller", PausedBy: enum.PausedBySeller})
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"kind": "chat"}, pv); r.Code != 409 {
		t.Fatalf("kind change with listings: %d %s", r.Code, r.Raw)
	}
	if r := do(t, patch, ctx, "PATCH", "/x", map[string]any{"kind": "rerank", "display_name": "GPT K"}, pv); r.Code != 200 || r.Body["kind"] != "rerank" {
		t.Fatalf("same kind patch: %d %s", r.Code, r.Raw)
	}
	got, err := Get(ctx, d.DB, "gpt-k")
	if err != nil || got.Kind != enum.ModelRerank || KindOf(got) != enum.ModelRerank {
		t.Fatalf("Get kind: %+v %v", got, err)
	}
	if KindOf(&Model{}) != enum.ModelChat {
		t.Fatal("KindOf default")
	}
}
