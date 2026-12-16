package market

import (
	"context"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
)

func TestMarketWatchCatalog(t *testing.T) {
	w := build(t)
	ctx := context.Background()
	testfx.Model(t, w.d.DB, "disabled", "隐藏厂商", enum.OriginDomestic, 1_000_000, 2_000_000)
	if _, err := w.d.DB.Exec(ctx, `UPDATE models_catalog SET status = $1 WHERE model_code = 'disabled'`, enum.CatalogDisabled); err != nil {
		t.Fatal(err)
	}
	if err := w.agg.Run(ctx); err != nil {
		t.Fatal(err)
	}
	r := call(t, w.h.filters, ctx, "/x", nil, nil)
	if r.Code != 200 {
		t.Fatal(r.Raw)
	}
	vendors := r.Body["vendors"].([]any)
	if len(vendors) != 1 || vendors[0].(map[string]any)["vendor"] != "OpenAI" {
		t.Fatalf("未上架的模型影响了在售厂商：%s", r.Raw)
	}
	visible := map[string]bool{}
	for _, raw := range r.Body["catalog"].([]any) {
		row := raw.(map[string]any)
		if len(row) != 4 || row["display_name"] == nil || row["vendor"] == nil || row["origin"] == nil {
			t.Fatalf("目录字段：%v", row)
		}
		visible[row["model_code"].(string)] = true
	}
	if !visible["qwen-max"] || !visible["gpt-4o"] || visible["disabled"] {
		t.Fatalf("公开目录：%v", visible)
	}
	for model, want := range map[string]int{"qwen-max": 200, "disabled": 404} {
		if detail := call(t, w.h.model, ctx, "/x", map[string]string{"code": model}, nil); detail.Code != want {
			t.Fatalf("详情 %s：%s", model, detail.Raw)
		}
	}
}
