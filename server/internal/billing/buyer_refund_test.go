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
	"speedtoken/server/internal/settlement"
)

func TestBuyerDisputeWindow(t *testing.T) {
	const window = 7 * 24 * time.Hour
	ended := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seller := int64(2)
	row := logRow{BillingState: enum.BillingCharged, BuyerCost: 100, SellerID: &seller, EndedAt: &ended}
	refund := buyerRefund{openDeal: true}
	for _, tc := range []struct {
		sinceEnd time.Duration
		want     bool
	}{
		{-time.Microsecond, false},
		{0, true},
		{window - time.Microsecond, true},
		{window, false},
	} {
		if got := refund.canDispute(row, 1, ended.Add(tc.sinceEnd), window); got != tc.want {
			t.Errorf("since end %v: canDispute = %v, want %v", tc.sinceEnd, got, tc.want)
		}
	}
}

// 两笔同价成交，只有第一笔有过退款。第二笔仅有卖家侧冲正，不能当作买家退款。
func TestBuyerReceiptRefunds(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashTransferred, 10000)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1000000)
	a, b := f.meter(f.listing), f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{a, b}); err != nil {
		t.Fatal(err)
	}
	get := func(m Meter) buyerLogDetail {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/console/buy/logs/"+m.RequestID, nil)
		req.SetPathValue("request_id", m.RequestID)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{SubjectID: f.buyer}))
		rec := httptest.NewRecorder()
		httpx.Handle(f.svc.handleBuyerLogDetail).ServeHTTP(rec, req)
		var result buyerLogDetail
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.CostMicros != 32114 {
			t.Fatalf("receipt %d: %s", rec.Code, rec.Body.String())
		}
		return result
	}
	reverse := func(m Meter, amount int64, refund bool, reason int16) {
		t.Helper()
		eid := f.scalar(`SELECT e.id FROM settlement_entries e JOIN usage_records u ON e.usage_record_id=u.id WHERE u.litellm_call_id=$1 AND e.type=1`, m.RequestID)
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		_, err = f.svc.settle().CreateReversal(f.ctx, tx, settlement.ReversalInput{
			EntryID: eid, Amount: amount, RefundBuyer: refund, Reason: reason,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	before := get(a)
	if before.Refund != nil || !before.CanDispute {
		t.Fatalf("unexpected original receipt %+v", before)
	}
	reverse(a, 4160, true, enum.ReverseDispute)
	part := get(a)
	if part.Refund == nil || part.Refund.Amount != 4160 || !part.CanDispute {
		t.Fatalf("partial refund %+v", part)
	}
	reverse(b, 0, false, enum.ReverseFinanceVoid)
	if other := get(b); other.Refund != nil || other.CanDispute {
		t.Fatalf("non-wallet reversal %+v", other)
	}
	reverse(a, 0, true, enum.ReverseFinanceVoid)
	full := get(a)
	if full.CanDispute || full.Refund == nil || full.Refund.Amount != 32114 || full.Refund.Recharge != before.PaidByCashRefundableMicros || full.Refund.Transfer != before.PaidByCashTransferredMicros || full.Refund.Gift != before.PaidByGiftMicros {
		t.Fatalf("full refund %+v original %+v", full.Refund, before)
	}
}
