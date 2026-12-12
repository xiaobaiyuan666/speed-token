package admin

import (
	"net/http"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
)

// 引擎价格表：列出待收录；运营不能收录；超管收录 → 单管理员模式当场生效，关着时导入单留待复核。
func TestEnginePrices(t *testing.T) {
	e := newEnv(t)
	_, op := e.as(enum.RoleOperator)
	_, sup := e.as(enum.RoleSuper)
	var list struct {
		EngineVersion string `json:"engine_version"`
		Fresh         []struct {
			ModelCode string `json:"model_code"`
			USDIn     string `json:"usd_in"`
		} `json:"fresh"`
	}
	op.expect("GET", "/api/admin/engine-prices", nil, http.StatusOK).decode(t, &list)
	if list.EngineVersion == "" || len(list.Fresh) < 100 {
		t.Fatalf("list %s %d", list.EngineVersion, len(list.Fresh))
	}
	has := func(code string) bool {
		for _, f := range list.Fresh {
			if f.ModelCode == code {
				return true
			}
		}
		return false
	}
	if !has("claude-opus-4-7") || !has("glm-5") {
		t.Fatal("expected fresh candidates")
	}
	op.expect("POST", "/api/admin/engine-prices/import", map[string]any{"model_codes": []string{"glm-5"}}, http.StatusForbidden)
	sup.expect("POST", "/api/admin/engine-prices/import", map[string]any{"model_codes": []string{"no-such"}}, http.StatusBadRequest)
	sup.expect("POST", "/api/admin/engine-prices/import", map[string]any{"model_codes": []string{}}, http.StatusBadRequest)

	// 单管理员模式关：留待复核
	dbtest.SingleAdmin(t, e.pool, false)
	r := sup.expect("POST", "/api/admin/engine-prices/import", map[string]any{"model_codes": []string{"glm-5"}}, http.StatusOK).json(t)
	if r["status"] != "pending" {
		t.Fatalf("pending expected %v", r)
	}
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code = 'glm-5'`); n != 0 {
		t.Fatal("must not apply without review")
	}
	// 已有待复核单：再收录冲突
	sup.expect("POST", "/api/admin/engine-prices/import", map[string]any{"model_codes": []string{"glm-5.1"}}, http.StatusConflict)
	e.exec(`UPDATE init_import_requests SET status = $1, reviewed_by = requested_by, reviewed_at = now()`, enum.ApprovalRejected)

	e.exec(`INSERT INTO catalog_gaps (name, status, occurrences, requested, first_seen_at, last_seen_at) VALUES ('claude-opus-4.7', 1, 1, false, now(), now())`)
	// 单管理员模式开：当场生效
	dbtest.SingleAdmin(t, e.pool, true)
	r = sup.expect("POST", "/api/admin/engine-prices/import", map[string]any{"model_codes": []string{"glm-5", "claude-opus-4-7"}}, http.StatusOK).json(t)
	if r["status"] != "approved" {
		t.Fatalf("approved expected %v", r)
	}
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code IN ('glm-5', 'claude-opus-4-7') AND cost_basis_usd_in IS NOT NULL`); n != 2 {
		t.Fatalf("imported %d", n)
	}
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code = 'claude-opus-4-7' AND 'claude-opus-4.7' = ANY (aliases)`); n != 1 {
		t.Fatal("aliases")
	}
	// 导入的别名对上的待收录模型随之关闭
	if n := e.count(`SELECT count(*) FROM catalog_gaps WHERE name = 'claude-opus-4.7' AND status <> 1 AND model_code = 'claude-opus-4-7'`); n != 1 {
		t.Fatal("gap should be closed by import")
	}
	op.expect("GET", "/api/admin/engine-prices", nil, http.StatusOK).decode(t, &list)
	if has("glm-5") {
		t.Fatal("imported model should leave the fresh list")
	}
}
