package report

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestGiftFlow(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	p := f.d.DB
	const path = "/api/admin/gift-flow"
	finance := testfx.StaffCtx(ctx, 3, enum.RoleFinance)
	super := testfx.StaffCtx(ctx, 4, enum.RoleSuper)
	for _, tc := range []struct {
		ctx    context.Context
		query  string
		status int
	}{
		{ctx, "", 401}, {testfx.StaffCtx(ctx, 5, enum.RoleOperator), "", 403}, {finance, "?days=31", 400},
	} {
		if r := call(t, f.h.adminGiftFlow, tc.ctx, path+tc.query); r.Code != tc.status {
			t.Fatalf("status %d, want %d", r.Code, tc.status)
		}
	}
	get := func(c context.Context, s string) giftFlowReply {
		t.Helper()
		r := call(t, f.h.adminGiftFlow, c, path+s)
		var out giftFlowReply
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil || strings.Contains(r.Raw, "user_id") {
			t.Fatalf("reply %d %s", r.Code, r.Raw)
		}
		return out
	}
	if r := get(finance, ""); len(r.Days) != 7 || r.Models == nil || len(r.Models) != 0 || r.Total.Calls != 0 {
		t.Fatalf("empty: %+v", r)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	create := func(buyer, seller int64, model string, at time.Time, gift int64, missing bool) int64 {
		t.Helper()
		uid := testfx.UsageRecord(t, p, testfx.Usage{UserID: buyer, SellerID: seller, Model: model, BuyerCost: gift + 21, At: at})
		exec("UPDATE usage_records SET paid_by_gift=$1,paid_by_cash_refundable=21 WHERE id=$2", gift, uid)
		if missing {
			return 0
		}
		eid := ids.New()
		exec("INSERT INTO settlement_entries (id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income) VALUES ($1,$2,1,$3,$4,$5,0,$5)", eid, seller, uid, buyer, gift+21)
		return eid
	}
	start := f.today.AddDate(0, 0, -6)
	buyer2 := testfx.User(t, p)
	entry := create(f.buyer, f.selfOp, "qwen-max", start, 1000, false)
	create(f.buyer, f.selfOp, "qwen-max", start.Add(-time.Second), 250, false)
	create(f.buyer, f.selfOp, "qwen-max", f.yday, 300, false)
	create(f.buyer, f.seller, "gpt-4o", f.yday, 30, false)
	create(buyer2, f.selfOp, "qwen-max", f.yday, 80, true)
	create(buyer2, f.selfOp, "qwen-max", f.yday, 0, false)
	create(buyer2, f.selfOp, "qwen-max", f.now.Add(time.Hour), 600, false)
	// 跨日的两次部分退回同一原单。混付现金退回、其他买家的流水都不能抵减赠金。
	for i, amount := range []int64{140, 250} {
		rev := ids.New()
		exec(`INSERT INTO settlement_entries (id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,
             reverses_entry_id,reversal_seq,reversal_reason) VALUES ($1,$2,3,$3,$4,0,$4,$5,$6,1)`,
			rev, f.selfOp, f.buyer, -amount, entry, i+1)
		for _, part := range []struct {
			user         int64
			ledger, kind int16
			value        int64
		}{
			{f.buyer, enum.LedgerGift, []int16{enum.WTxVoidReturn, enum.WTxDisputeReturn}[i], amount - 10},
			{f.buyer, enum.LedgerCashRefundable, enum.WTxDisputeReturn, 10},
			{buyer2, enum.LedgerGift, enum.WTxDisputeReturn, 20},
		} {
			exec(`INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at)
                 VALUES($1,$2,$3,$4,$5,0,$6,$7,$8)`, ids.New(), part.user, part.ledger, part.kind, part.value, enum.RefSettlementEntry, rev, f.now)
		}
	}
	r := get(finance, "?days=7")
	if r.Total != (giftFlowMetrics{Buyers: 2, Calls: 4, Spent: 1410, Returned: 370, Net: 1040, Review: 2}) ||
		r.Days[6].Net != 630 || r.Days[1].Net != 410 || r.Days[0].Calls != 0 || r.Days[6].Label != start.Format(time.DateOnly) ||
		len(r.Models) != 2 || r.Models[0].Net != 1010 || r.Models[1].Review != 1 || r.Models[1].Label != "gpt-4o" {
		t.Fatalf("7d: %+v", r)
	}
	if r := get(super, "?days=30"); len(r.Days) != 30 || r.Total.Net != 1290 || r.Total.Buyers != 2 || r.Days[7].Net != 250 {
		t.Fatalf("30d: %+v", r)
	}
}

func TestGiftReview(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	p := f.d.DB
	const path = "/api/admin/gift-flow/review"
	fin := testfx.StaffCtx(ctx, 3, enum.RoleFinance)
	super := testfx.StaffCtx(ctx, 4, enum.RoleSuper)
	for _, tc := range []struct {
		ctx    context.Context
		q      string
		status int
	}{
		{ctx, "", 401}, {testfx.StaffCtx(ctx, 5, enum.RoleOperator), "", 403},
		{fin, "?days=60", 400}, {fin, "?cursor=invalid", 400},
		{fin, "?cursor=2026-12-10T12:15:00Z,invalid", 400},
	} {
		if r := call(t, f.h.adminGiftReview, tc.ctx, path+tc.q); r.Code != tc.status {
			t.Fatalf("%s: %d", tc.q, r.Code)
		}
	}
	page := func(c context.Context, q string) giftReviewPage {
		t.Helper()
		r := call(t, f.h.adminGiftReview, c, path+q)
		var data giftReviewPage
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &data) != nil || data.Items == nil || strings.Contains(r.Raw, "user_id") || strings.Contains(r.Raw, "seller_id") {
			t.Fatalf("review %d %s", r.Code, r.Raw)
		}
		return data
	}
	if r := page(fin, ""); len(r.Items) != 0 || r.Next != "" {
		t.Fatalf("empty: %+v", r)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(seller int64, when time.Time) int64 {
		t.Helper()
		id := testfx.UsageRecord(t, p, testfx.Usage{UserID: f.buyer, SellerID: seller, Model: "gift-test", At: when, BuyerCost: 60})
		exec("UPDATE usage_records SET paid_by_gift=60,paid_by_cash_refundable=0 WHERE id=$1", id)
		return id
	}
	add(f.selfOp, f.today.AddDate(0, 0, -10))
	at := f.yday.Add(56789 * time.Microsecond)
	for i := 0; i < giftReviewPageSize; i++ {
		add(f.selfOp, at)
	}
	// 同一时间的请求用 ID 翻页，组合原因不能把同一请求拆成多行。
	extra := add(f.seller, at)
	rid := ids.NewRequestID()
	exec("UPDATE usage_records SET base_request_id=$2 WHERE id=$1", extra, rid)
	first := page(fin, "?days=7")
	if len(first.Items) != giftReviewPageSize || first.Next == "" {
		t.Fatalf("page one: %+v", first)
	}
	second := page(super, "?days=7&cursor="+url.QueryEscape(first.Next))
	if len(second.Items) != 1 || second.Next != "" {
		t.Fatalf("page two: %+v", second)
	}
	seen := map[string]bool{}
	for _, row := range append(first.Items, second.Items...) {
		want := "missing"
		if row.Request == rid {
			want = "seller,missing"
		}
		if row.Spent != 60 || row.Returned != 0 || row.Model != "gift-test" || !row.At.Equal(at) || seen[row.Request] || strings.Join(row.Reasons, ",") != want {
			t.Fatalf("review: %+v", row)
		}
		seen[row.Request] = true
	}
	if !seen[rid] || len(page(super, "?days=30&cursor="+url.QueryEscape(first.Next)).Items) != 2 {
		t.Fatal("request or date mismatch")
	}
	// 新增一笔超过原抵扣的退回，并把原结算的买家改成另一账户。
	uid := add(f.selfOp, at.Add(time.Hour))
	exec("UPDATE usage_records SET buyer_cost=70,paid_by_cash_refundable=10 WHERE id=$1", uid)
	other := testfx.User(t, p)
	entry, rev := ids.New(), ids.New()
	exec("INSERT INTO settlement_entries(id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income) VALUES ($1,$2,1,$3,$4,70,0,70)", entry, f.selfOp, uid, other)
	exec("INSERT INTO settlement_entries(id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,reverses_entry_id,reversal_seq,reversal_reason) VALUES ($1,$2,3,$3,-61,0,-61,$4,1,1)", rev, f.selfOp, f.buyer, entry)
	exec("INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at) VALUES ($1,$2,$3,$4,61,0,$5,$6,$7)", ids.New(), f.buyer, enum.LedgerGift, enum.WTxDisputeReturn, enum.RefSettlementEntry, rev, f.now)
	if x := page(fin, "").Items[0]; x.Returned != 61 || strings.Join(x.Reasons, ",") != "parties,refund" {
		t.Fatalf("review: %+v", x)
	}
}
