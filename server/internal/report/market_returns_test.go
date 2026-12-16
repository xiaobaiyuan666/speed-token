package report

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

const returnsAPI = "/api/admin/market-supply/returns"
const sellerReturnsAPI = "/api/console/sell/returns"

func TestReturnAccess(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	seller := testfx.UserCtx(ctx, f.seller)
	ops := testfx.StaffCtx(ctx, 7, enum.RoleOperator)
	for _, tc := range []struct {
		who    context.Context
		q      string
		status int
	}{
		{ctx, "", 401}, {testfx.StaffCtx(ctx, 3, enum.RoleFinance), "", 403},
		{ops, "?days=1", 400}, {ops, "?days=7&days=30", 400}, {ops, "?seller_id=2", 400},
		{ops, "?listing_id=abc", 400}, {ops, "", 200}, {testfx.StaffCtx(ctx, 4, enum.RoleSuper), "?days=30", 200},
	} {
		r := call(t, f.h.adminMarketReturns, tc.who, returnsAPI+tc.q)
		if r.Code != tc.status || r.Code == 200 && !strings.Contains(r.Raw, `"items":[]`) {
			t.Fatalf("operator %s: %d %s", tc.q, r.Code, r.Raw)
		}
	}
	for _, tc := range []struct {
		who    context.Context
		q      string
		status int
	}{
		{ctx, "", 401}, {seller, "?days=8", 400}, {seller, "?seller_id=1", 400}, {seller, "?model=%00", 400},
		{seller, "?listing_id=bad", 400}, {seller, "?listing_id=" + ids.Format(ids.Listing, f.lB), 404},
		{seller, "?model=qwen-max&listing_id=" + ids.Format(ids.Listing, f.lA), 404},
		{seller, "?days=7&model=gpt-4o", 200}, {seller, "", 200},
	} {
		r := call(t, f.h.sellerReturns, tc.who, sellerReturnsAPI+tc.q)
		if r.Code != tc.status {
			t.Fatalf("seller %s: %d %s", tc.q, r.Code, r.Raw)
		}
	}
}

func readReturns(t *testing.T, f *fixture, sellerID int64, query string, days int) map[string]modelReturns {
	t.Helper()
	ctx := context.Background()
	var r resp
	if sellerID == 0 {
		r = call(t, f.h.adminMarketReturns, testfx.StaffCtx(ctx, 2, enum.RoleOperator), returnsAPI+query)
	} else {
		r = call(t, f.h.sellerReturns, testfx.UserCtx(ctx, sellerID), sellerReturnsAPI+query)
	}
	var out returnReport
	if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil || out.Items == nil || out.Days != days ||
		!out.From.Equal(f.today.AddDate(0, 0, -2*days)) || !out.To.Equal(f.today.AddDate(0, 0, -days)) || !out.AsOf.Equal(f.now) {
		t.Fatalf("report: %d %s", r.Code, r.Raw)
	}
	for _, k := range []string{"user_id", "buyer_id", "seller_id", "listing_id", "request_id", "buyer_cost", "error_code"} {
		if strings.Contains(r.Raw, k) {
			t.Fatal("unexpected private field", k)
		}
	}
	ret := map[string]modelReturns{}
	for _, row := range out.Items {
		if row.SameListing > row.SameSeller || row.SameSeller > row.Returned || row.Returned > row.Buyers || row.Recovered > row.Interrupted || sellerID != 0 && row.Returned != row.SameSeller {
			t.Fatal(row)
		}
		ret[row.ModelCode] = row
	}
	return ret
}

func TestReturnDestinations(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	if _, err := p.Exec(context.Background(), `SELECT st_ensure_partitions('usage_records','month',3,0)`); err != nil {
		t.Fatal(err)
	}
	const model = "gpt-4o"
	listing := func(id int64, name string) int64 {
		l, _ := testfx.Listing(t, p, testfx.Asset(t, p, id, name, name+".example.com", false), testfx.ListingOpt{Model: model, PriceIn: 1_000_000, PriceOut: 4_000_000})
		return l
	}
	own := listing(f.seller, "second")
	away := listing(f.selfOp, "other")
	start := f.today.AddDate(0, 0, -14)
	cut := start.AddDate(0, 0, 7)
	at := func(user, lid int64, ts time.Time) int64 {
		s := f.seller
		if lid == away {
			s = f.selfOp
		}
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: user, SellerID: s, ListingID: lid, Model: model, At: ts, BuyerCost: 100})
	}
	// 同日重复、截至第七日最后一微秒、第八日、重复换卖家与基准边界。
	at(f.buyer, f.lA, start.Add(-time.Microsecond))
	at(f.buyer, f.lA, start)
	at(f.buyer, f.lA, start.Add(time.Hour))
	at(f.buyer, away, start.AddDate(0, 0, 1))
	at(f.buyer, f.lA, start.AddDate(0, 0, 8).Add(-time.Microsecond))
	b := testfx.User(t, p)
	at(b, f.lA, start)
	at(b, own, cut)
	c := testfx.User(t, p)
	at(c, f.lA, start)
	at(c, away, cut)
	d := testfx.User(t, p)
	at(d, f.lA, start)
	at(d, own, start.Add(time.Minute))
	at(d, f.lA, start.AddDate(0, 0, 8))
	e := testfx.User(t, p)
	at(e, f.lA, cut)
	at(e, f.lA, f.today.Add(-time.Microsecond))
	at(f.seller, f.lA, start)
	// 30 日区间中，只有这笔位于基准期。
	at(e, f.lA, f.today.AddDate(0, 0, -60))
	at(e, f.lA, f.today.AddDate(0, 0, -30))
	admin := readReturns(t, f, 0, "", 7)[model]
	if admin.Buyers != 4 || admin.Returned != 3 || admin.SameSeller != 2 || admin.SameListing != 1 || admin.Interrupted != 0 {
		t.Fatal(admin)
	}
	ownRow := readReturns(t, f, f.seller, "?days=7&model=gpt-4o&listing_id="+ids.Format(ids.Listing, f.lA), 7)[model]
	if ownRow.Buyers != 4 || ownRow.Returned != 2 || ownRow.SameListing != 1 {
		t.Fatal(ownRow)
	}
	if other := readReturns(t, f, f.selfOp, "", 7)[model]; other.Buyers != 1 || other.Returned != 0 {
		t.Fatal(other)
	}
	if long := readReturns(t, f, 0, "?days=30", 30)[model]; long.Buyers != 1 || long.SameListing != 1 {
		t.Fatal(long)
	}
}

func TestReturnRecovery(t *testing.T) {
	f := setup(t)
	p := f.d.DB
	ctx := context.Background()
	const model = "gpt-4o"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	start := f.today.AddDate(0, 0, -14)
	event := func(uid int64, at time.Time, result int16) int64 {
		t.Helper()
		state, amount := int16(enum.BillingFailed), int64(0)
		if result == 200 {
			state, amount = enum.BillingCharged, 100
		}
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: uid, SellerID: f.seller, ListingID: f.lA, Model: model, At: at, BillingState: state, BuyerCost: amount, StatusCode: result})
	}
	// 200 后断流也会计费。重叠的请求、客户端主动断开、拦截都不能当作失败后挽回。
	bad := event(f.buyer, start, 200)
	exec(`UPDATE usage_records SET error_code='upstream_error',is_stream=true,ended_at=request_time+interval '1 minute' WHERE id=$1`, bad)
	event(f.buyer, start.Add(10*time.Second), 200)
	event(f.buyer, start.Add(2*time.Minute), 200)
	event(f.buyer, start.Add(3*time.Minute), 502)
	for _, errCode := range []string{"content_blocked", "content_check_unavailable", "client_disconnected"} {
		id := event(testfx.User(t, p), start, 200)
		exec(`UPDATE usage_records SET error_code=$1 WHERE id=$2`, errCode, id)
	}
	event(testfx.User(t, p), start, 499)
	x := event(testfx.User(t, p), start, 200)
	exec(`UPDATE usage_records SET client_disconnected=true WHERE id=$1`, x)
	b := testfx.User(t, p)
	event(b, start, 429)
	event(b, start.AddDate(0, 0, 8).Add(-time.Microsecond), 200)
	c := testfx.User(t, p)
	event(c, start, 502)
	event(c, start.AddDate(0, 0, 8), 200)
	d := testfx.User(t, p)
	id := event(d, start, 502)
	exec(`UPDATE usage_records SET ended_at=request_time+interval '3 minutes' WHERE id=$1`, id)
	event(d, start.Add(time.Minute), 200)
	// 跨批重试在其他模型、其他卖家完成，早到的 502 不是最终结果。
	e := testfx.User(t, p)
	first := event(e, start, 502)
	final := testfx.UsageRecord(t, p, testfx.Usage{UserID: e, SellerID: f.selfOp, ListingID: f.lB, Model: "qwen-max", At: start.Add(time.Second), BuyerCost: 10})
	exec(`UPDATE usage_records SET base_request_id=$1 WHERE id=$2`, ids.Format(ids.Request, first), final)
	// 仅买家追踪号相同，不会合并两次独立请求。
	exec(`UPDATE usage_records SET client_request_id='local-reference' WHERE user_id=$1`, f.buyer)
	for _, seller := range []int64{0, f.seller} {
		data := readReturns(t, f, seller, "", 7)
		if it := data[model]; it.Buyers != 2 || it.Returned != 0 || it.Interrupted != 4 || it.Recovered != 2 {
			t.Fatalf("seller %d: %+v", seller, it)
		}
		if (data["qwen-max"].Buyers == 1) != (seller == 0) {
			t.Fatal(data)
		}
	}
}

func TestReturnNetCharges(t *testing.T) {
	f := setup(t)
	ctx, p := context.Background(), f.d.DB
	const model = "gpt-4o"
	start := f.today.AddDate(0, 0, -14)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	paid := func(uid int64, ts time.Time) int64 {
		return testfx.UsageRecord(t, p, testfx.Usage{UserID: uid, SellerID: f.seller, ListingID: f.lA, Model: model, At: ts, BuyerCost: 100})
	}
	// 关联资产的实际所有人调用自己的供给，及零价、平台承担、拦截均不入样。
	owner := testfx.Seller(t, p, enum.KYCEnterprise, false)
	asset := testfx.Asset(t, p, owner, "自用", "own.example.com", false)
	exec(`UPDATE usage_records SET asset_id=$1 WHERE id=$2`, asset, paid(owner, start))
	for _, state := range []int16{enum.BillingCharged, enum.BillingBlocked, enum.BillingPlatformPaid} {
		testfx.UsageRecord(t, p, testfx.Usage{UserID: testfx.User(t, p), SellerID: f.seller, ListingID: f.lA, Model: model, At: start, BillingState: state})
	}
	// 全额退款、部分退款、仅卖家冲正、未来才退给买家。两个账本的退款要合并。
	for i := 0; i < 5; i++ {
		uid := testfx.User(t, p)
		first, next := paid(uid, start), paid(uid, start.AddDate(0, 0, 7))
		if i == 0 {
			next = first
		}
		exec(`UPDATE usage_records SET paid_by_cash_refundable=60,paid_by_gift=40 WHERE id=$1`, next)
		entry, rev := ids.New(), ids.New()
		exec(`INSERT INTO settlement_entries(id,seller_id,type,usage_record_id,buyer_id,gross_amount,platform_fee,seller_income)
         VALUES($1,$2,1,$3,$4,100,0,100)`, entry, f.seller, next, uid)
		exec(`INSERT INTO settlement_entries(id,seller_id,type,buyer_id,gross_amount,platform_fee,seller_income,reverses_entry_id,reversal_seq,reversal_reason)
         VALUES($1,$2,3,$3,-100,0,-100,$4,1,$5)`, rev, f.seller, uid, entry, enum.ReverseDispute)
		for _, ledger := range []int16{enum.LedgerCashRefundable, enum.LedgerGift} {
			if i == 3 || (i == 2 && ledger == enum.LedgerGift) {
				continue
			}
			amount := 60
			if ledger == enum.LedgerGift {
				amount = 40
			}
			when := f.now
			if i == 4 {
				when = f.now.Add(time.Minute)
			}
			exec(`INSERT INTO wallet_transactions(id,user_id,ledger,type,amount,balance_after,ref_type,ref_id,created_at)
             VALUES($1,$2,$3,$4,$5,0,$6,$7,$8)`, ids.New(), uid, ledger, enum.WTxDisputeReturn, amount, enum.RefSettlementEntry, rev, when)
		}
	}
	for _, seller := range []int64{0, f.seller} {
		got := readReturns(t, f, seller, "", 7)[model]
		if got.Buyers != 4 || got.Returned != 3 || got.SameListing != 3 || got.Interrupted != 0 {
			t.Fatal(got)
		}
	}
}
