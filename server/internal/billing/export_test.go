package billing

import (
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 用量明细 CSV 导出——带 BOM、与列表同一套筛选、只含本人、文本列防公式注入。
func TestBuyerLogsExport(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	a := f.meter(f.listing)
	a.UsageTag = "=HYPERLINK(1)"
	b := f.meter(f.listing)
	b.UsageTag = "team-b"
	if err := f.svc.SubmitMeters(f.ctx, []Meter{a, b}); err != nil {
		t.Fatal(err)
	}
	get := func(uid int64, q string) (*httptest.ResponseRecorder, [][]string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs/export"+q, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: uid}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLogsExport).ServeHTTP(rec, req)
		if rec.Code != 200 {
			return rec, nil
		}
		body := rec.Body.String()
		if !strings.HasPrefix(body, csvx.BOM) {
			t.Fatalf("no BOM: %q", body[:min(20, len(body))])
		}
		recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, csvx.BOM))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		return rec, recs
	}
	rec, recs := get(f.buyer, "")
	if rec.Code != 200 || len(recs) != 3 || recs[0][0] != "请求 ID" {
		t.Fatalf("export %d %v", rec.Code, recs)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") || !strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("headers %v", rec.Header())
	}
	tagCol := len(recs[0]) - 2 // 最后一列是「项目」，用量标签在倒数第二列
	if recs[0][tagCol] != "用量标签" {
		t.Fatalf("header %v", recs[0])
	}
	found := false
	for _, r := range recs[1:] {
		if r[tagCol] == "'=HYPERLINK(1)" {
			found = true
		}
		if r[tagCol] == "=HYPERLINK(1)" {
			t.Fatal("formula not neutralized")
		}
	}
	if !found {
		t.Fatalf("tag column %v", recs)
	}
	// 与列表同一套筛选
	if _, recs := get(f.buyer, "?tag=team-b"); len(recs) != 2 || recs[1][tagCol] != "team-b" {
		t.Fatalf("tag filter %v", recs)
	}
	// 别人看不到
	if _, recs := get(f.seller, ""); len(recs) != 1 {
		t.Fatalf("other user sees rows %v", recs)
	}
	// 参数错误走统一错误体
	if rec, _ := get(f.buyer, "?status=bogus"); rec.Code != 400 {
		t.Fatalf("bad filter %d", rec.Code)
	}
}

// 管理端全局调用日志导出——与列表同一套筛选，先写审计 usage_log.export 再出文件，写完记 export_done。
func TestAdminLogsExport(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	a := f.meter(f.listing)
	a.UsageTag = "ops-x"
	b := f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{a, b}); err != nil {
		t.Fatal(err)
	}
	staff := ids.New()
	get := func(q string) (*httptest.ResponseRecorder, [][]string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/logs/export"+q, nil)
		req = req.WithContext(auth.WithStaff(req.Context(), &auth.Session{SubjectID: staff, Role: enum.RoleOperator}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleAdminLogsExport).ServeHTTP(rec, req)
		if rec.Code != 200 {
			return rec, nil
		}
		recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(rec.Body.String(), csvx.BOM))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		return rec, recs
	}
	auditN := func(action string) int64 {
		var n int64
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND actor_id = $2`, action, staff).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	buyer := ids.Format(ids.User, f.buyer)
	rec, recs := get("?user_id=" + buyer)
	if rec.Code != 200 || len(recs) != 3 || recs[0][0] != "请求 ID" || recs[1][4] != buyer {
		t.Fatalf("export %d %v", rec.Code, recs)
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "admin-usage-logs-") {
		t.Fatalf("headers %v", rec.Header())
	}
	if auditN("usage_log.export") != 1 || auditN("usage_log.export_done") != 1 {
		t.Fatalf("audit %d %d", auditN("usage_log.export"), auditN("usage_log.export_done"))
	}
	var after string
	if err := f.pool.QueryRow(f.ctx, `SELECT after::text FROM audit_logs WHERE action = 'usage_log.export' AND actor_id = $1`, staff).Scan(&after); err != nil ||
		!strings.Contains(after, buyer) || !strings.Contains(after, `"expected_rows": 2`) {
		t.Fatalf("audit after %s %v", after, err)
	}
	// 与列表同一套筛选
	if _, recs := get("?user_id=" + buyer + "&tag=ops-x"); len(recs) != 2 {
		t.Fatalf("tag filter %v", recs)
	}
	// 参数错误：400，不写审计
	if rec, _ := get("?user_id=bogus"); rec.Code != 400 {
		t.Fatalf("bad filter %d", rec.Code)
	}
	if auditN("usage_log.export") != 2 {
		t.Fatalf("audit after bad filter %d", auditN("usage_log.export"))
	}
}
