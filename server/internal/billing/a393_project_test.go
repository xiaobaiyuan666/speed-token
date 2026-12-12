package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 计量时的项目（request_meters.project_id）入账抄到 usage_records.project_id；之后 Key 换项目不改历史；
// 买家调用日志与导出按 project_id（prj_… / none）筛选，导出多一列「项目」。
func TestProjectIDFlowsToUsage(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	key := ids.New()
	f.exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail) VALUES ($1, $2, 'k', '\x02', 'sk-st-', 'abcd')`, key, f.buyer)
	pid, pid2 := ids.New(), ids.New()
	f.exec(`INSERT INTO projects (id, user_id, name) VALUES ($1, $3, '研发'), ($2, $3, '运营')`, pid, pid2, f.buyer)
	// Key 当前在「运营」，但请求时网关记下的是「研发」：以计量时为准
	f.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, key, pid2)

	polled := f.meter(f.listing)
	f.insertMeterRow(polled, polled.RequestID, 0, key)
	f.exec(`UPDATE request_meters SET project_id = $2 WHERE request_id = $1`, polled.RequestID, pid)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 1 {
		t.Fatalf("poll %d %v", n, err)
	}
	// 直接提交：带项目 / 网关记录未分组（不按 Key 当前项目兜底）
	sub := f.meter(f.listing)
	sub.APIKeyID, sub.ProjectID = key, pid
	plain := f.meter(f.listing)
	plain.APIKeyID = key
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sub, plain}); err != nil {
		t.Fatal(err)
	}
	proj := func(call string) *int64 {
		var p *int64
		if err := f.pool.QueryRow(f.ctx, `SELECT project_id FROM usage_records WHERE litellm_call_id = $1`, call).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := proj(polled.RequestID); p == nil || *p != pid {
		t.Fatalf("polled: %v", p)
	}
	if p := proj(sub.RequestID); p == nil || *p != pid {
		t.Fatalf("submitted: %v", p)
	}
	if p := proj(plain.RequestID); p != nil {
		t.Fatalf("gateway meter without project must stay null: %v", *p)
	}
	// 入账同一事务给项目的 billed_seq 加上有费用记录的条数（项目预算预警的变化信号）
	if n := f.scalar(`SELECT COALESCE((SELECT billed_seq FROM project_billed_seq WHERE project_id = $1), 0)`, pid); n != 2 {
		t.Fatalf("billed_seq %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM project_billed_seq WHERE project_id = $1`, pid2); n != 0 {
		t.Fatalf("other project bumped %d", n)
	}

	list := func(q string) (int, []map[string]any, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs"+q, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLogs).ServeHTTP(rec, req)
		var out struct {
			Items []map[string]any `json:"items"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Items, rec.Body.String()
	}
	for q, want := range map[string]int{"": 3, "?project_id=" + ids.Format(ids.Project, pid): 2, "?project_id=none": 1,
		"?project_id=" + ids.Format(ids.Project, pid2): 0} {
		if code, items, body := list(q); code != 200 || len(items) != want {
			t.Fatalf("%q: %d %d %s", q, code, len(items), body)
		}
	}
	_, items, _ := list("?project_id=" + ids.Format(ids.Project, pid))
	if items[0]["project_name"] != "研发" || items[0]["project_id"] != ids.Format(ids.Project, pid) {
		t.Fatalf("row: %v", items[0])
	}
	if code, _, _ := list("?project_id=bad"); code != 400 {
		t.Fatalf("bad project id %d", code)
	}
	// 导出：多一列「项目」，按项目筛选
	req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs/export?project_id="+ids.Format(ids.Project, pid), nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec := httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLogsExport).ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "用量标签,项目") || strings.Count(body, "研发") != 2 {
		t.Fatalf("export %d %s", rec.Code, body)
	}
}

// 网关计量上无项目的请求，usage 晚到（回调补 usage）时 Key 已移入项目，仍记无项目，不算进新项目的花费。
func TestProjectCallbackKeepsMeterProject(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	key := ids.New()
	f.exec(`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, key_tail) VALUES ($1, $2, 'k', '\x03', 'sk-st-', 'abce')`, key, f.buyer)
	pid := ids.New()
	f.exec(`INSERT INTO projects (id, user_id, name) VALUES ($1, $2, '研发')`, pid, f.buyer)
	m := f.disconnected()
	m.APIKeyID = key
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_pending`); n != 1 {
		t.Fatalf("pending %d", n)
	}
	f.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, key, pid)
	if err := f.svc.StoreCallback(f.ctx, []engine.UsageEvent{callbackFor(m, f.listing, 16_345, 300)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ProcessEvents(f.ctx, 100); err != nil {
		t.Fatal(err)
	}
	var src int16
	var p *int64
	if err := f.pool.QueryRow(f.ctx, `SELECT source, project_id FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).Scan(&src, &p); err != nil {
		t.Fatal(err)
	}
	if src != enum.RecordFromCallback || p != nil {
		t.Fatalf("callback from gateway meter must keep meter project (none): src %d project %v", src, p)
	}
}
