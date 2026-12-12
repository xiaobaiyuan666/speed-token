package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 买家调用日志每行带按官方参考价估算的同量成本（失败、拦截为 null）；light=1 只取最新几条、不算总数和汇总。
func TestBuyerLogsRefCostAndLight(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	ok1, ok2, bad := f.meter(f.listing), f.meter(f.listing), f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{ok1, ok2, bad}); err != nil {
		t.Fatal(err)
	}
	// 失败的调用：直接改记录（只看日志接口的口径；token 数保留，确认失败行即使有 token 也不估参考成本）
	f.exec(`UPDATE usage_records SET billing_state = $2, buyer_cost = 0, paid_by_cash_refundable = 0, paid_by_cash_transferred = 0, paid_by_gift = 0 WHERE litellm_call_id = $1`, bad.RequestID, enum.BillingFailed)
	// 官方参考价：输入 ¥10、输出 ¥40、缓存读 ¥1、缓存写 ¥12.5 / 百万 Token
	f.exec(`UPDATE models_catalog SET ref_price_in = 10000000, ref_price_out = 40000000, ref_price_cache_read = 1000000, ref_price_cache_write = 12500000
		WHERE model_code = (SELECT model_code FROM usage_records WHERE litellm_call_id = $1)`, ok1.RequestID)
	var in, out, cr, cw int64
	if err := f.pool.QueryRow(f.ctx, `SELECT in_tokens, out_tokens, cache_read_tokens, cache_write_tokens FROM usage_records WHERE litellm_call_id = $1`,
		ok1.RequestID).Scan(&in, &out, &cr, &cw); err != nil {
		t.Fatal(err)
	}
	want := (in*10_000_000 + out*40_000_000 + cr*1_000_000 + cw*12_500_000 + 500_000) / 1_000_000

	list := func(q string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs"+q, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLogs).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if d, ok := body["data"].(map[string]any); ok {
			return d
		}
		return body
	}
	full := list("")
	items := full["items"].([]any)
	if len(items) != 3 || full["total"].(float64) != 3 {
		t.Fatalf("full: %v", full)
	}
	for _, it := range items {
		m := it.(map[string]any)
		ref := m["ref_cost_micros"]
		if m["request_id"] == bad.RequestID {
			if ref != nil {
				t.Fatalf("failed row must have null ref cost: %v", m)
			}
			continue
		}
		if m["request_id"] == ok1.RequestID && int64(ref.(float64)) != want {
			t.Fatalf("ref cost %v want %d", ref, want)
		}
	}
	light := list("?light=1&page_size=2")
	if li := light["items"].([]any); len(li) != 2 || light["total"].(float64) != -1 {
		t.Fatalf("light: %v", light)
	}
	if s := light["summary"].(map[string]any); s["requests"].(float64) != 0 {
		t.Fatalf("light must skip summary: %v", s)
	}
	// 模型没有参考价（四项全 0）时为 null
	f.exec(`UPDATE models_catalog SET ref_price_in = 0, ref_price_out = 0, ref_price_cache_read = 0, ref_price_cache_write = 0
		WHERE model_code = (SELECT model_code FROM usage_records WHERE litellm_call_id = $1)`, ok1.RequestID)
	for _, it := range list("")["items"].([]any) {
		if v := it.(map[string]any)["ref_cost_micros"]; v != nil {
			t.Fatalf("no ref price must be null: %v", v)
		}
	}
}

// 卖家日志 light=1 只取最新几条、不算总数。
func TestSellerLogsLight(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	ms := []Meter{f.meter(f.listing), f.meter(f.listing), f.meter(f.listing)}
	if err := f.svc.SubmitMeters(f.ctx, ms); err != nil {
		t.Fatal(err)
	}
	get := func(q string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/console/sell/logs"+q, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.seller}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleSellerLogs).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body
	}
	if full := get(""); full["total"].(float64) != 3 || len(full["items"].([]any)) != 3 {
		t.Fatalf("full: %v", full)
	}
	light := get("?light=1&page_size=2")
	if light["total"].(float64) != -1 || len(light["items"].([]any)) != 2 {
		t.Fatalf("light: %v", light)
	}
	if it := light["items"].([]any)[0].(map[string]any); it["seller_income_micros"] == nil {
		t.Fatalf("light row fields: %v", it)
	}
}
