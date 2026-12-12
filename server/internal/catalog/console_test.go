package catalog

import (
	"context"
	"testing"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/httpx"
)

// 用户控制台只读目录。
func TestConsoleModels(t *testing.T) {
	d, m, _ := setup(t)
	create := httpx.Handle(m.create)
	for _, c := range []string{"cm-a", "cm-b", "cm-off"} {
		if r := do(t, create, opCtx(), "POST", "/api/admin/models", validModel(c), nil); r.Code != 201 {
			t.Fatalf("create %s: %d %s", c, r.Code, r.Raw)
		}
	}
	if _, err := d.DB.Exec(context.Background(), `UPDATE models_catalog SET baseline_version = 'b1' WHERE model_code = 'cm-a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DB.Exec(context.Background(), `UPDATE models_catalog SET status = 2 WHERE model_code = 'cm-off'`); err != nil {
		t.Fatal(err)
	}
	h := httpx.Handle((&consoleModels{d: d}).list)
	ctx := testfx.UserCtx(context.Background(), 42)
	find := func(r resp, code string) map[string]any {
		for _, it := range r.Body["items"].([]any) {
			if m := it.(map[string]any); m["model_code"] == code {
				return m
			}
		}
		return nil
	}
	r := do(t, h, ctx, "GET", "/api/console/models", nil, nil)
	if r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Raw)
	}
	a, b := find(r, "cm-a"), find(r, "cm-b")
	if a == nil || b == nil || find(r, "cm-off") != nil {
		t.Fatalf("enabled only: %s", r.Raw)
	}
	// cm-b 没有基线也可上架，标 baseline_pending（首个上架采集）
	if a["listable"] != true || b["listable"] != true || a["baseline_pending"] != false || b["baseline_pending"] != true || a["vendor"] != "OpenAI" || a["origin"] != "overseas" {
		t.Fatalf("fields: %v / %v", a, b)
	}
	if _, ok := a["ref_source"]; ok {
		t.Fatalf("no operator fields: %v", a)
	}
	r = do(t, h, ctx, "GET", "/api/console/models?listable=true&q=cm-", nil, nil)
	if find(r, "cm-a") == nil || find(r, "cm-b") == nil || find(r, "cm-off") != nil {
		t.Fatalf("listable filter: %s", r.Raw)
	}
}
