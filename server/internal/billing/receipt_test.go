package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestBuyerReceiptLegacyRetry(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	base := ids.NewRequestID()
	m := f.meter(f.listing)
	m.RequestID, m.BaseRequestID, m.Pinned = base+".1", base, true
	// 老日志只记尝试过的挂牌，不能据此证明买家指定了哪家或是否授权替代。
	m.Attempts = json.RawMessage(`[{"attempt":0,"listing_short_code":"first0","status_code":502},{"attempt":1,"status_code":200}]`)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	// 模拟后来才补录的同组失败。原请求号仍应打开实际扣款。
	f.exec(`INSERT INTO usage_records(id, litellm_call_id, base_request_id, user_id, model_code,
		usage_source, call_type, billing_state, request_time, source)
		VALUES ($1, $2, $2, $3, 'deepseek-chat', 1, 1, $4, $5, 1)`,
		ids.New(), base, f.buyer, enum.BillingFailed, f.clk.Now())
	get := func(h http.Handler, url string, uid int64, want int, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/"+url, nil)
		req.SetPathValue("request_id", base)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: uid}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want || dst != nil && json.Unmarshal(rec.Body.Bytes(), dst) != nil {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body)
		}
	}
	var detail buyerLogDetail
	h := httpx.Handle(f.svc.handleBuyerLogDetail)
	get(h, "logs/"+base, f.seller, 404, nil)
	get(h, "logs/"+base, f.buyer, 200, &detail)
	if detail.CostMicros != 32_114 || detail.RequestID != base || detail.RouteMode != "pinned" ||
		detail.RequestedListing != nil || detail.FallbackAllowed != nil || detail.RouteChanged != nil || detail.FallbackReason != nil {
		t.Fatalf("legacy receipt %+v", detail)
	}
	var lookup lookupResp
	get(httpx.Handle(f.svc.handleBuyerLookup), "lookup?request_id="+base, f.buyer, 200, &lookup)
	if !lookup.Found || !lookup.Success || lookup.PlatformRequestID != base {
		t.Fatalf("lookup %+v", lookup)
	}
	var list struct {
		Items []buyerLog `json:"items"`
	}
	get(httpx.Handle(f.svc.handleBuyerLogs), "logs?request_id="+m.RequestID, f.buyer, 200, &list)
	if len(list.Items) != 1 || list.Items[0].RequestID != base || list.Items[0].CostMicros != detail.CostMicros {
		t.Fatalf("lookup by attempt %+v", list)
	}
}

func TestBuyerReceiptReversedNotDisputable(t *testing.T) {
	f := newFixture(t)
	f.fund(f.seller, enum.LedgerCashRefundable, 100_000)
	m := f.meter(f.listing)
	m.UserID = f.seller // 同一用户兼为卖家时，入账流程会自行全额冲正。
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "?light=1"} {
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs"+query, nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.seller}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLogs).ServeHTTP(rec, req)
		var list struct {
			Items []buyerLog `json:"items"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Items) != 1 ||
			list.Items[0].CanDispute == nil || *list.Items[0].CanDispute {
			t.Fatalf("reversed charge (%q): %d %s", query, rec.Code, rec.Body)
		}
	}
}

func TestBuyerReceiptPartialDelivery(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 2_000_000)
	var batch []Meter
	for range 4 {
		batch = append(batch, f.meter(f.listing))
	}
	if err := f.svc.SubmitMeters(f.ctx, batch); err != nil {
		t.Fatal(err)
	}
	// 同样的账单，有一笔 200 后断流、一笔买家中止、一笔非 2xx，只有第一笔完整交付。
	f.exec(`UPDATE usage_records SET is_stream=true, error_code='upstream_error' WHERE litellm_call_id=$1`, batch[1].RequestID)
	f.exec(`UPDATE usage_records SET is_stream=true, client_disconnected=true WHERE litellm_call_id=$1`, batch[2].RequestID)
	f.exec(`UPDATE usage_records SET status_code=502 WHERE litellm_call_id=$1`, batch[3].RequestID)
	get := func(handler http.Handler, url, rid string, dst any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/"+url, nil)
		req.SetPathValue("request_id", rid)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), dst) != nil {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body)
		}
	}
	for _, tc := range []struct {
		query string
		n     int
		rate  float64
	}{
		{"", 4, 0.25}, {"status=success", 1, 1}, {"status=failed", 3, 0}, {"billing_state=charged", 4, 0.25},
	} {
		var list buyerLogsResp
		get(httpx.Handle(f.svc.handleBuyerLogs), "logs?"+tc.query, "", &list)
		if len(list.Items) != tc.n || list.Summary.SuccessRate == nil || *list.Summary.SuccessRate != tc.rate {
			t.Fatalf("query %s: %d %+v", tc.query, len(list.Items), list.Summary)
		}
		for _, row := range list.Items {
			if row.Success != (row.RequestID == batch[0].RequestID) || row.CostMicros <= 0 || row.ClientDisconnected != (row.RequestID == batch[2].RequestID) {
				t.Fatalf("receipt %+v", row)
			}
		}
	}
	// 卖家从同一时段筛失败，应看到计费后的异状，但不需要买家的 Key 或请求正文。
	req := httptest.NewRequest(http.MethodGet, "/api/console/sell/logs?status=failed", nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.seller}))
	rec := httptest.NewRecorder()
	httpx.Handle(f.svc.handleSellerLogs).ServeHTTP(rec, req)
	var rows struct {
		Items []sellerLog `json:"items"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &rows) != nil || len(rows.Items) != 3 {
		t.Fatalf("seller results %d %s", rec.Code, rec.Body)
	}
	seen := map[string]bool{}
	for _, row := range rows.Items {
		seen[row.DeliveryIssue] = true
	}
	if !seen["disconnected"] || !seen["interrupted"] || !seen["error"] {
		t.Fatal(seen)
	}
	rid := batch[2].RequestID
	var detail buyerLogDetail
	get(httpx.Handle(f.svc.handleBuyerLogDetail), "logs/"+rid, rid, &detail)
	var lookup lookupResp
	get(httpx.Handle(f.svc.handleBuyerLookup), "lookup?request_id="+rid, rid, &lookup)
	if detail.Success || !detail.ClientDisconnected || detail.CostMicros <= 0 || !detail.CanDispute || !lookup.Found || lookup.Success {
		t.Fatalf("detail %+v lookup %+v", detail, lookup)
	}
}

func TestBuyerReceiptFinalAttempt(t *testing.T) {
	f := newFixture(t)
	base, legacy := ids.NewRequestID(), ids.NewRequestID()
	key, foreign := ids.New(), ids.New()
	f.exec(`INSERT INTO api_keys(id,user_id,name,key_hash,key_prefix,key_tail) VALUES
		($1,$2,'买家用','\x01','sk-st-','0001'),($3,$4,'其他账号','\x02','sk-st-','0002')`, key, f.buyer, foreign, f.seller)
	insert := func(call, parent string, uid, kid int64, state, status int16, start, end int) {
		t.Helper()
		f.exec(`INSERT INTO usage_records(id,litellm_call_id,base_request_id,user_id,api_key_id,model_code,
			usage_source,call_type,billing_state,status_code,request_time,ended_at,source)
			VALUES($1,$2,$3,$4,$5,'deepseek-chat',1,1,$6,$7,$8,$9,1)`, ids.New(), call, parent,
			uid, kid, state, status, f.clk.Now().Add(time.Duration(start)*time.Second), f.clk.Now().Add(time.Duration(end)*time.Second))
	}
	// 先开始的那笔最后结束。中间尝试的补录顺序、探针和同名的其他买家记录都不能覆盖最终回执。
	insert(base+".2", base, f.buyer, key, enum.BillingFailed, 502, -6, -2)
	insert(base+".1", base, f.buyer, key, enum.BillingFailed, 429, -5, -4)
	insert(base+".3", base, f.buyer, key, enum.BillingPlatformPaid, 200, -2, -1)
	insert(base+".4", base, f.seller, foreign, enum.BillingCharged, 200, -1, 0)
	insert(legacy, "", f.buyer, foreign, enum.BillingFailed, 503, -3, -1)

	get := func(h http.Handler, url, rid string, dst any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/console/buy/"+url, nil)
		r.SetPathValue("request_id", rid)
		r = r.WithContext(auth.WithUser(r.Context(), &auth.Session{SubjectID: f.buyer}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), dst) != nil {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body)
		}
	}
	for _, tc := range []struct {
		id, platform string
		status       int16
	}{{base, base, 502}, {base + ".1", base, 429}, {legacy, legacy, 503}} {
		var detail buyerLogDetail
		var result lookupResp
		get(httpx.Handle(f.svc.handleBuyerLogDetail), "logs/"+tc.id, tc.id, &detail)
		get(httpx.Handle(f.svc.handleBuyerLookup), "lookup?request_id="+tc.id, tc.id, &result)
		if detail.RequestID != tc.platform || detail.StatusCode == nil || *detail.StatusCode != tc.status ||
			!result.Found || result.PlatformRequestID != tc.platform || result.StatusCode == nil || *result.StatusCode != tc.status {
			t.Fatalf("receipt and lookup mismatch for %s: %+v %+v", tc.id, detail, result)
		}
		if tc.id == legacy {
			if detail.APIKeyID != nil || detail.APIKeyName != nil || result.APIKeyID != nil || result.APIKeyName != nil {
				t.Fatal("unexpected key from another account")
			}
		} else if detail.APIKeyID == nil || *detail.APIKeyID != ids.Format(ids.APIKey, key) || result.APIKeyName == nil || *result.APIKeyName != "买家用" {
			t.Fatal("missing buyer key")
		}
	}
}
