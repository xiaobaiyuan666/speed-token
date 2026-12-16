package dispute

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/settlement"
	"strings"
	"testing"
	"time"
)

func (e *env) checks(uid int64, query string, want int) chargeChecks {
	e.T.Helper()
	req := httptest.NewRequest("GET", "/api/console/buy/charge-checks"+query, nil)
	req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: uid}))
	rec := httptest.NewRecorder()
	httpx.Handle(e.d.handleChargeChecks).ServeHTTP(rec, req)
	var out chargeChecks
	if rec.Code != want || (want == 200 && json.Unmarshal(rec.Body.Bytes(), &out) != nil) || strings.Contains(rec.Body.String(), "INTERNAL") {
		e.T.Fatalf("%d %.320s", rec.Code, rec.Body.String())
	}
	return out
}

func TestInterruptedStreamReview(t *testing.T) {
	e := setup(t)
	e.auto()
	e.usage(e.r1, "base_request_id='',status_code=200,is_stream=true,error_code='upstream_error'")
	e.usage(e.r2, "base_request_id='',status_code=200,error_code='CLIENT_DISCONNECTED'")
	if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{""}, Reason: enum.DisputeAbnormal}); code(err) != "invalid_request" {
		t.Fatalf("empty request ID: %v", err)
	}
	rows := e.checks(e.buyer, "", 200).Items
	if len(rows) != 2 || rows[0].RequestID != e.r1 || rows[1].RequestID != e.r2 || rows[0].Issues[0] != "stream_interrupted" || !rows[1].Disconnected {
		t.Fatalf("missing interruptions: %+v", rows)
	}
	if len(e.checks(e.other, "", 200).Items) != 0 {
		t.Fatal("cross account")
	}
	e.usage(e.r2, "error_code='INTERNAL'")
	if items := e.checks(e.buyer, "", 200).Items; len(items) != 2 || strings.Contains(items[1].Detail, "INTERNAL") {
		t.Fatal(items)
	}
	e.usage(e.r2, "status_code=503,error_code='client_disconnected'")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeAbnormal})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatalf("should require review: %v %+v", err, d)
	}
	tr := e.triage(e.did(d))
	if tr.Normal || tr.AllProven || tr.ProvenMicros != 0 || tr.Suggest != "forward" || len(tr.Items) != 2 || len(tr.Items[0].Anomalies) == 0 {
		t.Fatal(tr)
	}
	if len(e.checks(e.buyer, "", 200).Items) != 0 {
		t.Fatal("already in review")
	}
}

func TestInterruptedChargeWindowAndCursor(t *testing.T) {
	e := setup(t)
	e.usage(e.r1, "base_request_id='',status_code=200,is_stream=true,error_code='upstream_error'")
	e.usage(e.r2, "status_code=400,error_code='content_blocked'")
	e.Exec(`UPDATE usage_records SET request_time=$1, ended_at=$2 WHERE litellm_call_id=$3`, e.Clk.Now().Add(-7*24*time.Hour-time.Minute), e.Clk.Now().Add(-7*24*time.Hour+time.Minute), e.r1)
	items := e.checks(e.buyer, "", 200).Items
	if len(items) != 2 || items[0].RequestID != e.r1 || items[1].Issues[0] != "output_blocked" {
		t.Fatal(items)
	}
	after := "?after=" + url.QueryEscape(e.r1)
	if remaining := e.checks(e.buyer, after, 200).Items; len(remaining) != 1 || remaining[0].RequestID != e.r2 {
		t.Fatal(remaining)
	}
	e.checks(e.other, after, 400)
	e.checks(e.buyer, after+"&after=x", 400)
	e.Clk.Advance(time.Minute)
	if len(e.checks(e.buyer, "", 200).Items) != 1 {
		t.Fatal("expired charge")
	}
	if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeAbnormal}); code(err) != "conflict" {
		t.Fatalf("deadline: %v", err)
	}
}

func TestProvenRefundTargetsOnlyProvenItems(t *testing.T) {
	for _, kind := range []string{"self", "no_reply"} {
		t.Run(kind, func(t *testing.T) {
			e := setup(t)
			e.auto()
			if kind == "self" {
				e.Exec(`UPDATE seller_profiles SET is_self_operated=true WHERE user_id=$1`, e.seller)
			}
			e.usage(e.r1, "status_code=200,is_stream=true,error_code='upstream_error'")
			e.usage(e.r2, "status_code=502")
			d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeAbnormal})
			if err != nil {
				t.Fatal(err)
			}
			if kind == "no_reply" {
				e.Clk.Advance(49 * time.Hour)
				if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 1 {
					t.Fatal(moved, err)
				}
				if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 1 {
					t.Fatal(n, err)
				}
				if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 0 {
					t.Fatal(n, err)
				}
			}
			id := e.did(d)
			if r := mustLoad(t, e, id); r.Status != enum.DisputePartialRefund || r.Refund == nil || *r.Refund != 5_000_000 {
				t.Fatal("incorrect total", r)
			}
			for entry, want := range map[int64]int64{e.e1: 0, e.e2: 5_000_000} {
				if got := e.Int64(`SELECT refunded_amount FROM dispute_items WHERE dispute_id=$1 AND entry_id=$2`, id, entry); got != want {
					t.Errorf("item %d got %d, want %d", entry, got, want)
				}
				if got := e.Int64(`SELECT coalesce(sum(w.amount),0)::bigint FROM wallet_transactions w JOIN settlement_entries r ON r.id=w.ref_id WHERE r.reverses_entry_id=$1 AND w.user_id=$2 AND w.ref_type=$3 AND w.type=$4`, entry, e.buyer, enum.RefSettlementEntry, enum.WTxDisputeReturn); got != want {
					t.Errorf("wallet %d got %d, want %d", entry, got, want)
				}
			}
		})
	}
}

// 卖家逾期时初筛证据可能已修正。此时只能转人工，重复扫描也不能直接退款。
func TestProvenRefundRechecksBeforeTimeout(t *testing.T) {
	e := setup(t)
	e.auto()
	e.usage(e.r1, "status_code=502")
	e.usage(e.r2, "status_code=200")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeAbnormal})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatal(d, err)
	}
	e.usage(e.r1, "status_code=200")
	e.Clk.Advance(49 * time.Hour)
	if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	for range 2 {
		if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
	if e.Int64(`SELECT count(*) FROM disputes WHERE id=$1 AND platform_evidence->'no_reply_checked'->>'refunded'='false'`, e.did(d)) != 1 || e.Int64(`SELECT sum(refunded_amount)::bigint FROM dispute_items WHERE dispute_id=$1`, e.did(d)) != 0 {
		t.Fatal("changed evidence should require review")
	}
}

// 非流式输出拦截会返回 400，但可能已经产生了需计费的上游用量。
func TestInterruptedOutputCheckRequiresReview(t *testing.T) {
	e := setup(t)
	e.auto()
	e.usage(e.r1, "status_code=400,is_stream=false,error_code='content_blocked'")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeAbnormal})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatal(d, err)
	}
	tr := e.triage(e.did(d))
	if tr.Normal || tr.ProvenMicros != 0 || len(tr.Items) != 1 || len(tr.Items[0].Anomalies) != 1 || tr.Items[0].Anomalies[0] != AnomBlocked {
		t.Fatal(tr)
	}
}

func TestProvenRefundAlreadyReversed(t *testing.T) {
	e := setup(t)
	e.auto()
	e.usage(e.r1, "status_code=502")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeAbnormal})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatal(d, err)
	}
	tx, err := e.DB.Begin(e.Ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.Ctx)
	if _, err = e.d.CreateReversal(e.Ctx, tx, settlement.ReversalInput{EntryID: e.e1, Reason: enum.ReverseFinanceVoid, RefundBuyer: true, Remark: "test"}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.Ctx); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(49 * time.Hour)
	if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 1 {
		t.Fatal(moved, err)
	}
	if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if r := mustLoad(t, e, e.did(d)); r.Status != enum.DisputeArbitrating || r.Refund != nil {
		t.Fatal("zero refund must not close case", r)
	}
	if e.Int64(`SELECT count(*) FROM disputes WHERE id=$1 AND platform_evidence->'no_reply_checked'->>'reason'=$2`, e.did(d), changedRefund) != 1 {
		t.Fatal("missing manual review")
	}
}
