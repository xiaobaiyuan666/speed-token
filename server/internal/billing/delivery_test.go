package billing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestSellerDeliveryLogs(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 10_000_000)
	ms := make([]Meter, 9)
	for i := range ms {
		ms[i] = f.meter(f.listing)
	}
	if err := f.svc.SubmitMeters(f.ctx, ms); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE usage_records SET status_code=429 WHERE litellm_call_id=$1`, ms[1].RequestID)
	f.exec(`UPDATE usage_records SET status_code=503 WHERE litellm_call_id=$1`, ms[2].RequestID)
	f.exec(`UPDATE usage_records SET is_stream=true,error_code='upstream_error' WHERE litellm_call_id=$1`, ms[3].RequestID)
	f.exec(`UPDATE usage_records SET client_disconnected=true WHERE litellm_call_id=$1`, ms[4].RequestID)
	f.exec(`UPDATE usage_records SET status_code=400 WHERE litellm_call_id=$1`, ms[5].RequestID)
	f.exec(`UPDATE usage_records SET error_code='content_blocked' WHERE litellm_call_id=$1`, ms[6].RequestID)
	// 同一请求先失败，最终成功归入 0 号记录，另有一条归属与挂牌不符。
	f.exec(`UPDATE usage_records SET base_request_id=$2,status_code=502,ended_at=request_time WHERE litellm_call_id=$1`, ms[7].RequestID, ms[0].RequestID)
	f.exec(`UPDATE usage_records SET model_code='qwen-max' WHERE litellm_call_id=$1`, ms[8].RequestID)
	get := func(uid int64, q string, status int) []sellerLog {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/console/sell/logs?"+q, nil)
		r = r.WithContext(auth.WithUser(r.Context(), &auth.Session{SubjectID: uid}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleSellerLogs).ServeHTTP(rec, r)
		if rec.Code != status {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
		var out struct {
			Items []sellerLog `json:"items"`
		}
		if status == 200 {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(rec.Body.String(), "user_id") || strings.Contains(rec.Body.String(), ms[0].RequestID) {
				t.Fatal("unexpected buyer information")
			}
		}
		return out.Items
	}
	filter := "listing_id=" + ids.Format(ids.Listing, f.listing) + "&delivery_outcome="
	if got := get(f.seller, filter+"all", 200); len(got) != 6 {
		t.Fatalf("all: %+v", got)
	}
	for _, s := range []string{"delivered", "limited", "service_errors", "stream_errors", "disconnected", "other"} {
		items := get(f.seller, filter+s, 200)
		if len(items) != 1 || items[0].DeliveryOutcome != s {
			t.Fatalf("%s: %+v", s, items)
		}
	}
	if len(get(f.buyer, filter+"all", 200)) != 0 {
		t.Fatal("wrong seller")
	}
	for _, q := range []string{filter + "x", filter + "all&delivery_outcome=other", filter + "all&status=failed", filter + "all&light=1", "delivery_outcome=all"} {
		get(f.seller, q, 400)
	}
	if items := get(f.seller, "", 200); len(items) != len(ms) || items[0].DeliveryOutcome != "" {
		t.Fatal("plain logs changed")
	}
}
