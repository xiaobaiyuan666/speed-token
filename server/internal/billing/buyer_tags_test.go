package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 买家追踪号与用量标签从 request_meters 抄到 usage_records；买家调用日志按标签、追踪号筛选，按追踪号查原因；卖家视角不出现。
func TestBuyerTrackAndTagFlow(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)

	// 轮询路径：request_meters 带两列 → PollMeters 入账
	polled := f.meter(f.listing)
	f.insertMeterRow(polled, polled.RequestID, 0, 0)
	f.exec(`UPDATE request_meters SET client_request_id = 'trace-001', usage_tag = '团队A' WHERE request_id = $1`, polled.RequestID)
	if n, err := f.svc.PollMeters(f.ctx, 100); err != nil || n != 1 {
		t.Fatalf("poll %d %v", n, err)
	}
	// 直接提交路径（SubmitMeters）：同一追踪号复用、另一个标签；再一条什么都没带的
	sub := f.meter(f.listing)
	sub.ClientRequestID, sub.UsageTag = "trace-001", "team-b"
	plain := f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{sub, plain}); err != nil {
		t.Fatal(err)
	}
	var crid, tag *string
	if err := f.pool.QueryRow(f.ctx, `SELECT client_request_id, usage_tag FROM usage_records WHERE litellm_call_id = $1`, polled.RequestID).
		Scan(&crid, &tag); err != nil || crid == nil || *crid != "trace-001" || tag == nil || *tag != "团队A" {
		t.Fatalf("polled row: %v %v %v", crid, tag, err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT client_request_id, usage_tag FROM usage_records WHERE litellm_call_id = $1`, plain.RequestID).
		Scan(&crid, &tag); err != nil || crid != nil || tag != nil {
		t.Fatalf("plain row must be NULL: %v %v %v", crid, tag, err)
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
	for q, want := range map[string]int{
		"":                               3,
		"?tag=" + url.QueryEscape("团队A"): 1,
		"?tag=team-b":                    1,
		"?tag=nobody":                    0,
		"?untagged=true":                 1,
		"?client_request_id=trace-001":   2,
		"?client_request_id=trace-0":     0, // 精确匹配
		"?client_request_id=trace-001&tag=team-b": 1,
	} {
		code, items, body := list(q)
		if code != 200 || len(items) != want {
			t.Fatalf("%q: %d items=%d %s", q, code, len(items), body)
		}
	}
	_, items, _ := list("?tag=team-b")
	if items[0]["tag"] != "team-b" || items[0]["client_request_id"] != "trace-001" {
		t.Fatalf("row fields: %v", items[0])
	}
	for _, q := range []string{"?tag=a&untagged=true", "?untagged=maybe", "?client_request_id=" + strings.Repeat("x", 129)} {
		if code, _, body := list(q); code != 400 {
			t.Fatalf("%q want 400: %d %s", q, code, body)
		}
	}

	// 按追踪号查原因：平台请求 ID 查不到时按 client_request_id 命中最近一条，并给出同号条数
	req := httptest.NewRequest(http.MethodGet, "/api/console/buy/lookup?request_id=trace-001", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec := httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLookup).ServeHTTP(rec, req)
	var lk lookupResp
	if err := json.Unmarshal(rec.Body.Bytes(), &lk); err != nil || rec.Code != 200 || !lk.Found || lk.MatchedBy != "client_request_id" ||
		lk.ClientMatchCount != 2 || !strings.HasPrefix(lk.PlatformRequestID, "req_") {
		t.Fatalf("lookup %d %s", rec.Code, rec.Body)
	}
	// 平台请求 ID 照旧优先
	req = httptest.NewRequest(http.MethodGet, "/api/console/buy/lookup?request_id="+polled.RequestID, nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLookup).ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"matched_by":"request_id"`) || !strings.Contains(rec.Body.String(), `"tag":"团队A"`) {
		t.Fatalf("lookup by platform id: %s", rec.Body)
	}
	// 别人的追踪号查不到
	other := f.user("13900000999")
	req = httptest.NewRequest(http.MethodGet, "/api/console/buy/lookup?request_id=trace-001", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: other}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleBuyerLookup).ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), `"found":true`) {
		t.Fatalf("other user must not see: %s", rec.Body)
	}

	// 卖家视角：不出现标签、追踪号；带 tag 参数也不筛选（不解析）
	req = httptest.NewRequest(http.MethodGet, "/api/console/sell/logs?tag=team-b", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.seller}))
	rec = httptest.NewRecorder()
	httpx.Handle(f.svc.handleSellerLogs).ServeHTTP(rec, req)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "trace-001") || strings.Contains(rec.Body.String(), "team-b") ||
		strings.Contains(rec.Body.String(), "团队A") || !strings.Contains(rec.Body.String(), `"total":3`) {
		t.Fatalf("seller logs %d %s", rec.Code, rec.Body)
	}
}
