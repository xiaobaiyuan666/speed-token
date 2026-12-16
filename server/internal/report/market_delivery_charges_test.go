package report

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestAdminDeliveryChargeReview(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	ops := testfx.StaffCtx(ctx, 7, enum.RoleOperator)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.d.DB.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const model = "gpt-4o"
	add := func(listing, amount int64, age time.Duration, errcode string) int64 {
		t.Helper()
		id := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, SellerID: f.seller, ListingID: listing, Model: model, At: f.now.Add(-age), BuyerCost: amount, Income: amount})
		if errcode != "" {
			exec(`UPDATE usage_records SET is_stream=true,error_code=$1 WHERE id=$2`, errcode, id)
		}
		return id
	}
	// 重试恢复、零扣费、时段外与平台探测不计入。
	success := add(f.lA, 100, time.Minute, "")
	exec(`UPDATE usage_records SET attempts='[{"status_code":503},{"status_code":200}]' WHERE id=$1`, success)
	failed := add(f.lA, 0, 2*time.Minute, "upstream_error")
	exec(`UPDATE usage_records SET base_request_id=$1,billing_state=2,status_code=503 WHERE id=$2`, ids.Format(ids.Request, success), failed)
	add(f.lA, 0, time.Minute, "upstream_error")
	add(f.lA, 100, 0, "upstream_error")
	add(f.lA, 100, time.Hour+time.Second, "upstream_error")
	partial := add(f.lA, 100, time.Hour, "upstream_error")
	full := add(f.lA, 100, time.Minute, "client_disconnected")
	open := add(f.lA, 100, time.Minute, "upstream_error")
	add(0, 100, time.Minute, "content_blocked")
	// 每笔冲正拆成现金与赠金。未来才到账、退到其他买家或未付的钱不冲减。
	other := testfx.User(t, f.d.DB)
	for _, id := range []int64{partial, full, open} {
		entry, rev := ids.New(), ids.New()
		exec(`INSERT INTO settlement_entries(id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income)
             VALUES($1,$2,1,$3,$4,100,0,100)`, entry, f.seller, id, f.buyer)
		exec(`INSERT INTO settlement_entries(id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,reverses_entry_id,reversal_seq,reversal_reason)
             VALUES($1,$2,3,$3,-100,0,-100,$4,1,$5)`, rev, f.seller, f.buyer, entry, enum.ReverseDispute)
		for _, ledger := range []int16{enum.LedgerCashRefundable, enum.LedgerGift} {
			at, uid := f.now, f.buyer
			if id == open {
				uid = other
			}
			if id == partial && ledger == enum.LedgerGift {
				at = f.now.Add(time.Second)
			}
			exec(`INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at)
                 VALUES($1,$2,$3,$4,50,0,$5,$6,$7)`, ids.New(), uid, ledger, enum.WTxDisputeReturn, enum.RefSettlementEntry, rev, at)
		}
	}
	dispute := func(id int64, status int16, at time.Time) int64 {
		t.Helper()
		d := ids.New()
		exec(`INSERT INTO disputes(id,dispute_no,buyer_id,seller_id,reason,status,created_at,decision_basis)
            VALUES($1,$2,$3,$4,2,$5,$6,'fixture')`, d, ids.Format(ids.Request, d), f.buyer, f.seller, status, at)
		exec(`INSERT INTO dispute_items(id,dispute_id,usage_record_id,amount,active) VALUES($1,$2,$3,100,$4)`, ids.New(), d, id, status <= 3)
		return d
	}
	dispute(open, enum.DisputeWithdrawn, f.now.Add(-time.Minute))
	dispute(open, enum.DisputeSellerReply, f.now)
	dispute(full, enum.DisputeOpen, f.now.Add(time.Second))
	appeal := dispute(partial, enum.DisputePartialRefund, f.now.Add(-time.Minute))
	exec(`UPDATE disputes SET buyer_appeal=jsonb_build_object('at',$1::timestamptz) WHERE id=$2`, f.now, appeal)
	var report deliveryReport
	read := func(want deliveryCharges) {
		t.Helper()
		raw := deliveryGET(t, ops, f.h.adminMarketDelivery, "/?window=1h", "", "", 200, &report)
		if strings.Contains(raw, "user_id") || strings.Contains(raw, "usage_id") || strings.Contains(raw, "buyer_cost") || strings.Contains(raw, "dispute_no") || strings.Contains(raw, "request_id") {
			t.Fatal(raw)
		}
		if len(report.Items) != 1 || report.Items[0].Charges != want || report.Items[0].Recovered != 1 {
			t.Fatal(report)
		}
	}
	read(deliveryCharges{Incomplete: 4, Full: 1, Partial: 1, Pending: 2, Blocked: 1})
	f.d.Clock.(*clock.Fake).Advance(2 * time.Second)
	var listings listingReport
	deliveryGET(t, ops, f.h.adminListingDelivery, "/?model="+model+"&window=1h&as_of="+url.QueryEscape(report.AsOf.Format(time.RFC3339Nano)), "", "", 200, &listings)
	if len(listings.Items) != 2 {
		t.Fatal(listings)
	}
	a, b := listings.Items[0], listings.Items[1]
	if a.Requests != 5 || a.Delivered != 1 || a.Charges == nil || *a.Charges != (deliveryCharges{Incomplete: 3, Full: 1, Partial: 1, Pending: 2}) {
		t.Fatal(a, a.Charges)
	}
	if b.Listing != nil || b.Requests != 0 || b.Rate != nil || b.Charges == nil || *b.Charges != (deliveryCharges{Incomplete: 1, Blocked: 1}) {
		t.Fatal(b, b.Charges)
	}
	for _, body := range []string{
		deliveryGET(t, testfx.UserCtx(ctx, f.seller), f.h.sellerListingDelivery, "/?window=1h", "", ids.Format(ids.Listing, f.lA), 200, nil),
		deliveryGET(t, ctx, f.h.quoteDelivery, "/", model, "", 200, nil),
	} {
		if strings.Contains(body, "charge_review") {
			t.Fatal("non-admin charge data", body)
		}
	}
}
