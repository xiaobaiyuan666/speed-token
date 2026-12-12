package catalog

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 检测发现的缺口按卖家数排序、卖家申请加入目录、目录里已有的拒绝、建了模型自动标「已加入」、忽略要写原因；上新向导步骤清单。
func TestCatalogGapsAndOnboarding(t *testing.T) {
	d, m, _ := setup(t)
	bg := context.Background()
	now := time.Now().UTC()
	s1 := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	s2 := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	if err := RecordGaps(bg, d.DB, s1, []string{"Mock-A", "mock-b", "mock-a", " ", "with space"}, now); err != nil {
		t.Fatal(err)
	}
	if err := RecordGaps(bg, d.DB, s2, []string{"mock-b"}, now); err != nil {
		t.Fatal(err)
	}
	sr := &sellerRequests{m: m}
	req := httpx.Handle(sr.create)
	if r := do(t, req, testfx.UserCtx(bg, s2), "POST", "/x", map[string]any{"model_name": "mock-c", "note": "我们有稳定的 mock-c 渠道"}, nil); r.Code != 200 {
		t.Fatalf("request %d %s", r.Code, r.Raw)
	}
	r := do(t, httpx.Handle(m.gaps), opCtx(), "GET", "/api/admin/catalog-gaps", nil, nil)
	if r.Code != 200 || r.Body["total"].(float64) != 3 {
		t.Fatalf("gaps %s", r.Raw)
	}
	list := r.Body["items"].([]any)
	first := list[0].(map[string]any)
	second := list[1].(map[string]any)
	// 卖家申请的在前，其次按涉及卖家数
	if first["name"] != "mock-c" || first["requested"] != true || len(first["notes"].([]any)) != 1 || second["name"] != "mock-b" || second["sellers"].(float64) != 2 {
		t.Fatalf("order %s", r.Raw)
	}
	n, _, err := OpenGapCount(bg, d.DB)
	if err != nil || n != 3 {
		t.Fatalf("open count %d %v", n, err)
	}
	// 建了同名模型 → 申请时拒绝、缺口自动标「已加入」
	if r := do(t, httpx.Handle(m.create), opCtx(), "POST", "/api/admin/models", validModel("mock-a"), nil); r.Code != 201 {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	if r := do(t, req, testfx.UserCtx(bg, s1), "POST", "/x", map[string]any{"model_name": "MOCK-A"}, nil); r.Code != 409 {
		t.Fatalf("already in catalog %d", r.Code)
	}
	r = do(t, httpx.Handle(m.gaps), opCtx(), "GET", "/api/admin/catalog-gaps?status=added", nil, nil)
	if r.Body["total"].(float64) != 1 {
		t.Fatalf("added %s", r.Raw)
	}
	// 忽略要写原因
	ign := httpx.Handle(m.gapDecide(GapIgnored))
	if r := do(t, ign, opCtx(), "POST", "/x", map[string]any{}, map[string]string{"name": "mock-b"}); r.Code != 400 {
		t.Fatalf("ignore needs note %d", r.Code)
	}
	if r := do(t, ign, opCtx(), "POST", "/x", map[string]any{"note": "上游自定义别名"}, map[string]string{"name": "mock-b"}); r.Code != 200 {
		t.Fatalf("ignore %d %s", r.Code, r.Raw)
	}
	if n, _, _ := OpenGapCount(bg, d.DB); n != 1 {
		t.Fatalf("after ignore %d", n)
	}
	// 上新向导：新建的 mock-a 有参考价、没基线、没端点
	r = do(t, httpx.Handle(m.onboarding), opCtx(), "GET", "/x", nil, map[string]string{"code": "mock-a"})
	if r.Code != 200 || r.Body["listable"] != false {
		t.Fatalf("onboarding %s", r.Raw)
	}
	steps := map[string]map[string]any{}
	for _, x := range r.Body["steps"].([]any) {
		s := x.(map[string]any)
		steps[s["key"].(string)] = s
	}
	if steps["ref_price"]["done"] != true || steps["baseline_collected"]["done"] != false || steps["baseline_collected"]["cost"] != true || steps["baseline_collected"]["action"] != "register_baseline" || steps["baseline_selected"]["done"] != false {
		t.Fatalf("steps %s", r.Raw)
	}
	if r.Body["gap_sellers"].(float64) != 1 {
		t.Fatalf("gap sellers %s", r.Raw)
	}
	if r := do(t, httpx.Handle(m.onboarding), opCtx(), "GET", "/x", nil, map[string]string{"code": "nope"}); r.Code != 404 {
		t.Fatalf("missing %d", r.Code)
	}

	// 审查修复：申请过的卖家在「加入目录」「暂不收录」时都收到站内信；只是检测里顺带发现的不发
	msgs := func(uid int64, like string) int64 {
		var n int64
		if err := d.DB.QueryRow(bg, `SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 90 AND title LIKE $2`, uid, like).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := msgs(s1, "%"); n != 0 {
		t.Fatalf("detected-only gap must not notify %d", n)
	}
	if r := do(t, httpx.Handle(m.create), opCtx(), "POST", "/api/admin/models", validModel("mock-c"), nil); r.Code != 201 {
		t.Fatalf("create mock-c %d %s", r.Code, r.Raw)
	}
	if n := msgs(s2, "模型已加入目录：mock-c"); n != 1 {
		t.Fatalf("added notice %d", n)
	}
	// 再打开缺口页签补跑也不重复发
	_ = do(t, httpx.Handle(m.gaps), opCtx(), "GET", "/api/admin/catalog-gaps", nil, nil)
	if n := msgs(s2, "模型已加入目录%"); n != 1 {
		t.Fatalf("added notice dup %d", n)
	}
	if r := do(t, req, testfx.UserCtx(bg, s1), "POST", "/x", map[string]any{"model_name": "mock-d"}, nil); r.Code != 200 {
		t.Fatalf("request mock-d %d", r.Code)
	}
	if r := do(t, ign, opCtx(), "POST", "/x", map[string]any{"note": "不打算收录"}, map[string]string{"name": "mock-d"}); r.Code != 200 {
		t.Fatalf("ignore mock-d %d %s", r.Code, r.Raw)
	}
	var body string
	if err := d.DB.QueryRow(bg, `SELECT body FROM messages WHERE user_id = $1 AND kind = 90 AND title = '模型暂不加入目录：mock-d'`, s1).Scan(&body); err != nil ||
		!strings.Contains(body, "不打算收录") {
		t.Fatalf("ignored notice %q %v", body, err)
	}
}

// 待处理缺口带「可能是」候选；运营一键设为别名后缺口标「已加入目录」、申请过的卖家收到站内信；已在别名里或状态不对时拒绝。
func TestCatalogGapSuggestAndAlias(t *testing.T) {
	d, m, _ := setup(t)
	bg := context.Background()
	now := time.Now().UTC()
	if r := do(t, httpx.Handle(m.create), opCtx(), "POST", "/api/admin/models", validModel("zeta-chat-9"), nil); r.Code != 201 {
		t.Fatalf("create %d %s", r.Code, r.Raw)
	}
	s1 := testfx.Seller(t, d.DB, enum.KYCEnterprise, false)
	sr := &sellerRequests{m: m}
	if r := do(t, httpx.Handle(sr.create), testfx.UserCtx(bg, s1), "POST", "/x", map[string]any{"model_name": "acme-zeta-chat-9"}, nil); r.Code != 200 {
		t.Fatalf("request %d %s", r.Code, r.Raw)
	}
	if err := RecordGaps(bg, d.DB, s1, []string{"totally-unknown-x1"}, now); err != nil {
		t.Fatal(err)
	}
	r := do(t, httpx.Handle(m.gaps), opCtx(), "GET", "/api/admin/catalog-gaps", nil, nil)
	sugg := map[string][]any{}
	for _, x := range r.Body["items"].([]any) {
		g := x.(map[string]any)
		sugg[g["name"].(string)] = g["suggestions"].([]any)
	}
	if len(sugg["acme-zeta-chat-9"]) == 0 || sugg["acme-zeta-chat-9"][0].(map[string]any)["model_code"] != "zeta-chat-9" || len(sugg["totally-unknown-x1"]) != 0 {
		t.Fatalf("suggestions %s", r.Raw)
	}
	alias := httpx.Handle(m.gapAlias)
	if r := do(t, alias, opCtx(), "POST", "/x", map[string]any{"model_code": "nope"}, map[string]string{"name": "acme-zeta-chat-9"}); r.Code != 404 {
		t.Fatalf("missing model %d", r.Code)
	}
	if r := do(t, alias, opCtx(), "POST", "/x", map[string]any{"model_code": "zeta-chat-9"}, map[string]string{"name": "acme-zeta-chat-9"}); r.Code != 200 || r.Body["status"] != "added" {
		t.Fatalf("alias %d %s", r.Code, r.Raw)
	}
	var aliases []string
	if err := d.DB.QueryRow(bg, `SELECT aliases FROM models_catalog WHERE model_code = 'zeta-chat-9'`).Scan(&aliases); err != nil || !strings.Contains(strings.Join(aliases, ","), "acme-zeta-chat-9") {
		t.Fatalf("aliases %v %v", aliases, err)
	}
	var n int64
	if err := d.DB.QueryRow(bg, `SELECT count(*) FROM messages WHERE user_id = $1 AND title = '模型已加入目录：acme-zeta-chat-9'`, s1).Scan(&n); err != nil || n != 1 {
		t.Fatalf("notice %d %v", n, err)
	}
	if r := do(t, alias, opCtx(), "POST", "/x", map[string]any{"model_code": "zeta-chat-9"}, map[string]string{"name": "acme-zeta-chat-9"}); r.Code != 409 {
		t.Fatalf("again %d", r.Code)
	}
}
