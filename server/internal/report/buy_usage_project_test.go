package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/ids"
)

// 用量按项目分组 / 筛选（读 usage_records 明细的 project_id；未分组的一行 unassigned = true）。
func TestBuyUsageByProject(t *testing.T) {
	f := setup(t)
	f.seed(t)
	f.rollAll(t)
	p := f.d.DB
	ctx := context.Background()
	pid := ids.New()
	if _, err := p.Exec(ctx, `INSERT INTO projects (id, user_id, name) VALUES ($1, $2, '研发')`, pid, f.buyer); err != nil {
		t.Fatal(err)
	}
	// 与标签用例同一批数据：30,000 + 15,000 两条记到项目「研发」，其余未分组
	if _, err := p.Exec(ctx, `UPDATE usage_records SET project_id = $2 WHERE user_id = $1 AND buyer_cost IN (30000, 15000)`, f.buyer, pid); err != nil {
		t.Fatal(err)
	}
	uctx := testfx.UserCtx(context.Background(), f.buyer)
	base := call(t, f.h.buyUsage, uctx, "/x?group_by=model")
	r := call(t, f.h.buyUsage, uctx, "/x?group_by=project")
	if r.Code != 200 {
		t.Fatalf("by project %d %s", r.Code, r.Raw)
	}
	bs, ps := base.Body["summary"].(map[string]any), r.Body["summary"].(map[string]any)
	if num(bs["cost_micros"]) != num(ps["cost_micros"]) || num(bs["req_n"]) != num(ps["req_n"]) {
		t.Fatalf("totals must match: %v vs %v", bs, ps)
	}
	items := r.Body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items %s", r.Raw)
	}
	first, second := items[0].(map[string]any), items[1].(map[string]any)
	if first["project_id"] != ids.Format(ids.Project, pid) || first["project_name"] != "研发" || num(first["cost_micros"]) != 45_000 || num(first["req_n"]) != 2 {
		t.Fatalf("project row %v", first)
	}
	if second["unassigned"] != true || second["project_id"] != nil {
		t.Fatalf("unassigned row %v", second)
	}
	// 按项目筛选（按天）：今天两条；none = 未分组
	r = call(t, f.h.buyUsage, uctx, "/x?project_id="+ids.Format(ids.Project, pid))
	days := r.Body["items"].([]any)
	if last := days[len(days)-1].(map[string]any); last["day"] != f.today.Format(time.DateOnly) || num(last["cost_micros"]) != 45_000 {
		t.Fatalf("project today %v", last)
	}
	r = call(t, f.h.buyUsage, uctx, "/x?group_by=model&project_id=none")
	if s := r.Body["summary"].(map[string]any); num(s["cost_micros"]) != num(bs["cost_micros"])-45_000 {
		t.Fatalf("unassigned %s", r.Raw)
	}
	if r := call(t, f.h.buyUsage, uctx, "/x?project_id=bad"); r.Code != 400 {
		t.Fatalf("bad project id %d", r.Code)
	}
}
