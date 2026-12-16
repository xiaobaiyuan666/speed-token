package report

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestMarketCash(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	fin := testfx.StaffCtx(ctx, 4, enum.RoleFinance)
	super := testfx.StaffCtx(ctx, 5, enum.RoleSuper)
	ops := testfx.StaffCtx(ctx, 6, enum.RoleOperator)
	p := f.d.DB
	to := f.yday
	from := to.AddDate(0, 0, -6)
	const base = "/api/admin/overview/market-cash"
	window := base + "?from=" + from.Format(time.DateOnly) + "&to=" + to.Format(time.DateOnly)
	for _, tc := range []struct {
		who    context.Context
		url    string
		status int
	}{
		{ctx, window, 401}, {ops, window, 403}, {ops, window + "&detail=excluded", 403},
		{fin, base, 400}, {super, window + "&detail=abc", 400}, {fin, window + "&page=-1", 400},
		{super, base + "?from=1998-04-17&to=2026-01-01", 400},
	} {
		if r := call(t, f.h.adminMarketCash, tc.who, tc.url); r.Code != tc.status {
			t.Fatalf("%s: %d want %d", tc.url, r.Code, tc.status)
		}
	}
	read := func(who context.Context, url string, out any) {
		t.Helper()
		r := call(t, f.h.adminMarketCash, who, url)
		if r.Code != 200 || strings.Contains(r.Raw, "user_id") || strings.Contains(r.Raw, "seller_id") || json.Unmarshal([]byte(r.Raw), out) != nil {
			t.Fatalf("market cash %d: %s", r.Code, r.Raw)
		}
	}
	var empty marketCashReport
	read(fin, window, &empty)
	if empty.Third.Calls != 0 || empty.Excluded == nil {
		t.Fatalf("empty: %+v", empty)
	}
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, a...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(buyer, seller int64, at time.Time, cash, transfer, gift int64) int64 {
		t.Helper()
		amt := cash + transfer + gift
		uid := testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: seller, Model: "gpt-4o", BuyerCost: amt, At: at})
		exec("UPDATE usage_records SET paid_by_cash_refundable=$1,paid_by_cash_transferred=$2,paid_by_gift=$3 WHERE id=$4", cash, transfer, gift, uid)
		eid := ids.New()
		exec("INSERT INTO settlement_entries (id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income) VALUES($1,$2,1,$3,$4,$5,0,$5)", eid, seller, uid, buyer, amt)
		return eid
	}
	reverse := func(entry, buyer int64, n int, amount int64, reason int16) int64 {
		t.Helper()
		id := ids.New()
		exec(`INSERT INTO settlement_entries(id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,
              reverses_entry_id,reversal_seq,reversal_reason)
              SELECT $1,seller_id,3,$2,$3,0,$3,id,$5,$6 FROM settlement_entries WHERE id=$4`, id, buyer, -amount, entry, n, reason)
		return id
	}
	refund := func(rev, buyer int64, ledger int16, cost int64) {
		t.Helper()
		exec(`INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at)
            VALUES($1,$2,$3,$4,$5,0,$6,$7,$8)`, ids.New(), buyer, ledger, enum.WTxDisputeReturn, cost, enum.RefSettlementEntry, rev, f.now)
	}
	other := testfx.User(t, p)
	seller2 := testfx.Seller(t, p, enum.KYCEnterprise, false)
	add(f.buyer, f.seller, from.Add(-time.Second), 1000, 0, 0)
	add(f.buyer, f.seller, f.today, 1000, 0, 0)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, SellerID: f.seller, Model: "gpt-4o", At: to, BillingState: enum.BillingPlatformPaid, BuyerCost: 1000})
	// 同一天在两家成交不重复计人。跨天且跨卖家仍计复购。
	order := add(f.buyer, f.seller, from, 120, 60, 0)
	add(f.buyer, seller2, from, 0, 50, 0)
	add(f.buyer, seller2, to, 70, 0, 0)
	add(other, f.seller, to, 70, 0, 0)
	rev := reverse(order, f.buyer, 1, 50, enum.ReverseDispute)
	refund(rev, f.buyer, enum.LedgerCashRefundable, 40)
	refund(rev, f.buyer, enum.LedgerCashTransferred, 10)
	refund(rev, other, enum.LedgerCashRefundable, 10)
	refund(reverse(order, f.buyer, 2, 15, enum.ReverseDispute), f.buyer, enum.LedgerCashTransferred, 15)
	// 卖家单独冲正无买家退款，全额退款当日不产生复购。
	reverse(order, f.buyer, 3, 5, enum.ReverseOther)
	refund(reverse(add(other, f.seller, from, 80, 0, 0), other, 1, 80, enum.ReverseDispute), other, enum.LedgerCashRefundable, 80)
	add(f.buyer, f.selfOp, from, 0, 0, 10)
	mix := add(f.buyer, f.selfOp, to, 20, 10, 40)
	refund(reverse(mix, f.buyer, 1, 20, enum.ReverseDispute), f.buyer, enum.LedgerGift, 20)
	var out marketCashReport
	read(fin, window, &out)
	if out.Third != (marketSegment{marketAmounts{340, 110, 0, 120, 25, 0}, 5, 2, 1, 2}) ||
		out.Self != (marketSegment{marketAmounts{20, 10, 50, 0, 0, 20}, 2, 1, 0, 1}) || len(out.Excluded) != 0 {
		t.Fatalf("cash: %+v", out)
	}
	var calls httpx.List[marketCashCall]
	read(super, window+"&detail=third&page_size=1&page=5", &calls)
	if calls.Total != 5 || len(calls.Items) != 1 || calls.Items[0].TransferReturned != 25 || calls.Items[0].Request == "" || calls.Items[0].Reason != "" {
		t.Fatalf("last: %+v", calls)
	}
	add(f.seller, f.seller, to, 1, 0, 0)
	// 平台代售时买家与挂牌卖家不同，仍需排除通过自有资产交付的调用。
	delegated := add(f.seller, f.selfOp, to, 8, 0, 0)
	exec(`UPDATE usage_records SET asset_id=(SELECT asset_id FROM listings WHERE id=$1)
	    WHERE id=(SELECT usage_record_id FROM settlement_entries WHERE id=$2)`, f.lA, delegated)
	reverse(add(f.buyer, f.seller, to, 3, 0, 0), f.buyer, 1, 3, enum.ReverseRelatedParty)
	testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, SellerID: f.seller, Model: "missing", At: to, BuyerCost: 1})
	refund(reverse(add(f.buyer, f.seller, to, 2, 0, 0), f.buyer, 1, 2, enum.ReverseDispute), f.buyer, enum.LedgerCashRefundable, 3)
	exec("UPDATE settlement_entries SET hold_flags=$1 WHERE id=$2", enum.HoldOverdraft, add(f.buyer, f.seller, to, 3, 0, 0))
	suspect := testfx.User(t, p)
	add(suspect, f.seller, to, 5, 0, 0)
	for _, signal := range []int16{enum.RelDevice, enum.RelIP} {
		exec("INSERT INTO related_party_links(id,buyer_id,seller_id,signal,status) VALUES($1,$2,$3,$4,$5)", ids.New(), suspect, f.seller, signal, enum.RiskPending)
	}
	check := func(related, pending int64) {
		t.Helper()
		var x marketCashReport
		read(super, window, &x)
		expected := map[string]int64{"record": 1, "related": related, "refund": 1, "debt": 1}
		if pending > 0 {
			expected["pending"] = pending
		}
		if x.Third != out.Third || x.Self != out.Self || x.ExcludedGross != 23 || !reflect.DeepEqual(x.Excluded, expected) {
			t.Fatalf("excluded: %+v", x)
		}
	}
	check(3, 1)
	exec("UPDATE related_party_links SET status=$1 WHERE buyer_id=$2 AND signal=$3", enum.RiskConfirmed, suspect, enum.RelIP)
	check(4, 0)
	read(fin, window+"&detail=excluded", &calls)
	if calls.Total != 7 || calls.Items[0].Reason != "related" {
		t.Fatalf("detail: %+v", calls)
	}
	exec("UPDATE related_party_links SET status=$1 WHERE buyer_id=$2", enum.RiskDismissed, suspect)
	read(fin, window, &out)
	if out.Third.Calls != 6 || out.Third.Buyers != 3 || out.Third.Recharge != 345 {
		t.Fatalf("dismissed: %+v", out)
	}
}
