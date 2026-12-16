package dispute

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func TestBuyerChargeChecks(t *testing.T) {
	e := setup(t)
	get := func(uid int64) chargeChecks {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/console/buy/charge-checks", nil)
		if uid != 0 {
			r = r.WithContext(auth.WithUser(r.Context(), &auth.Session{SubjectID: uid}))
		}
		w := httptest.NewRecorder()
		httpx.Handle(e.d.handleChargeChecks).ServeHTTP(w, r)
		var out chargeChecks
		if uid == 0 {
			if w.Code != 401 {
				t.Fatalf("anonymous %d", w.Code)
			}
			return out
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Items == nil || out.Truncated || out.AsOf.Sub(out.From) != 7*24*time.Hour {
			t.Fatalf("bad report %d %s", w.Code, w.Body)
		}
		for _, hidden := range []string{"user_id", "api_key", "seller_id", "usage_record_id", "litellm_call_id", "proven", "auto_triage"} {
			if strings.Contains(w.Body.String(), hidden) {
				t.Fatal(hidden)
			}
		}
		return out
	}
	get(0)
	if len(get(e.buyer).Items) != 0 {
		t.Fatal("normal calls")
	}
	e.usage(e.r1, "status_code=502")
	e.usage(e.r2, "status_code=499")
	report := get(e.buyer)
	if len(report.Items) != 2 || report.Items[0].RequestID != e.r1 || report.Items[0].Amount != 10_000_000 || report.Items[0].Disconnected ||
		!report.Items[1].Disconnected || report.Items[0].Issues[0] != AnomStatus || !report.Items[0].Deadline.Before(report.Items[1].Deadline) {
		t.Fatalf("error charges %+v", report.Items)
	}
	if len(get(e.other).Items)+len(get(e.seller).Items) != 0 {
		t.Fatal("cross account")
	}
	e.usage(e.r1, "status_code=200,meter_in=100,meter_out=200,count_method=1,cache_read_tokens=90,overhead_bearer=2,overhead_tokens=90")
	e.usage(e.r2, "status_code=200,meter_in=100,meter_out=150,count_method=2")
	if len(get(e.buyer).Items) != 0 {
		t.Fatal("overhead or floor incorrectly flagged")
	}
	e.usage(e.r1, "overhead_tokens=0")
	e.usage(e.r2, "out_tokens=201")
	items := get(e.buyer).Items
	if len(items) != 2 || items[0].Issues[0] != AnomTokens || items[1].Issues[0] != AnomTokensEstim {
		t.Fatalf("count methods %+v", items)
	}
	e.usage(e.r1, "meter_state=2")
	e.usage(e.r2, "count_skipped=true")
	if len(get(e.buyer).Items) != 0 {
		t.Fatal("rebilled or skipped")
	}
	e.usage(e.r1, "status_code=503,client_disconnected=true")
	e.usage(e.r2, "status_code=400,buyer_cost=0,paid_by_cash_refundable=0")
	items = get(e.buyer).Items
	if len(items) != 1 || !items[0].Disconnected {
		t.Fatalf("disconnected %+v", items)
	}
	first, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeAbnormal})
	if err != nil {
		t.Fatal(err)
	}
	if len(get(e.buyer).Items) != 0 {
		t.Fatal("active dispute")
	}
	if _, err = e.d.Withdraw(e.Ctx, e.buyer, e.did(first)); err != nil {
		t.Fatal(err)
	}
	if len(get(e.buyer).Items) != 0 {
		t.Fatal("already reviewed")
	}
	e.usage(e.r2, "buyer_cost=5000000,paid_by_cash_refundable=5000000")
	items = get(e.buyer).Items
	if len(items) != 1 {
		t.Fatalf("open %+v", items)
	}
	e.Clk.Set(items[0].Deadline)
	if len(get(e.buyer).Items) != 0 {
		t.Fatal("past deadline")
	}
}

func TestChargeChecksRetryAndLimit(t *testing.T) {
	e := setup(t)
	get := func() chargeChecks {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/console/buy/charge-checks", nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: e.buyer}))
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleChargeChecks).ServeHTTP(rec, req)
		var report chargeChecks
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &report) != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return report
	}
	e.usage(e.r1, "status_code=502")
	e.Exec(`UPDATE usage_records SET base_request_id=$1 WHERE litellm_call_id=$2`, e.r1, e.r2)
	if got := get(); len(got.Items) != 0 {
		t.Fatalf("stale billed attempt: %+v", got)
	}
	e.usage(e.r2, "status_code=429")
	if got := get(); len(got.Items) != 1 || got.Items[0].RequestID != e.r1 || *got.Items[0].Status != 429 {
		t.Fatalf("latest: %+v", got)
	}
	for n := 0; n < 100; n++ {
		_, _, id := e.Deal(e.seller, e.buyer, 500000, e.Clk.Now().Add(time.Duration(n-102)*time.Minute))
		e.usage(id, "status_code=503")
	}
	got := get()
	if !got.Truncated || len(got.Items) != 100 || got.Items[0].RequestID != e.r1 || !got.Items[99].Deadline.Equal(e.Clk.Now().Add(7*24*time.Hour-4*time.Minute)) {
		t.Fatalf("limit %d truncated %v", len(got.Items), got.Truncated)
	}
	// 第一页已有一笔完成处理，按上一页末条记录继续仍要读到最后一条。
	e.usage(e.r2, "status_code=200")
	next := e.checks(e.buyer, "?after="+got.Items[99].RequestID, 200)
	if len(next.Items) != 1 || next.Truncated || !next.Items[0].Deadline.Equal(e.Clk.Now().Add(7*24*time.Hour-3*time.Minute)) {
		t.Fatal(next)
	}
}
