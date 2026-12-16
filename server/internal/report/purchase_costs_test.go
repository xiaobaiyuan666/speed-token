package report

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestPurchaseCostsSeparateFromTrade(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	fin := testfx.StaffCtx(ctx, 1, enum.RoleFinance)
	ops := testfx.StaffCtx(ctx, 2, enum.RoleOperator)
	super := testfx.StaffCtx(ctx, 3, enum.RoleSuper)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.d.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	po, order := ids.NewString(ids.PurchaseOrder)
	item := ids.New()
	exec(`INSERT INTO purchase_orders (id,po_no,supplier_id,status,payment_terms,valid_from,valid_to,prepay_total,prepay_paid,consumed,payable_total,payable_balance)
		VALUES ($1,'PO-TEST',$2,6,1,now()-interval '5 days',now()+interval '30 days',50000,50000,50000,30000,10000)`, po, f.seller)
	exec(`INSERT INTO purchase_order_items
		(id,po_id,asset_id,model_code,source_listing_id,cost_in,cost_out,cost_cache_read,cost_cache_write,
		sale_in,sale_out,sale_cache_read,sale_cache_write,reserved_rpm,reserved_tpm)
		SELECT $1,$2,asset_id,model_code,id,1000000,4000000,250000,1000000,2000000,8000000,500000,2000000,10,10000 FROM listings WHERE id=$3`, item, po, f.lA)
	// 同一供应商资产的自由市场成交、平台采购成交、普通自营成交不能互相认领成本。
	platform := ids.New()
	exec(`INSERT INTO listings (id,asset_id,seller_id,model_code,upstream_model,protocol,source_tag,short_code,status,po_item_id)
	  SELECT $1,asset_id,$2,model_code,model_code,1,2,'demo03',4,$3 FROM listings WHERE id=$4`, platform, f.selfOp, item, f.lA)
	at := f.yday.Add(23*time.Hour + 59*time.Minute)
	market := testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, SellerID: f.seller, ListingID: f.lA, Model: "gpt-4o", BuyerCost: 72000, Fee: 5760, Income: 66240, At: at})
	testfx.UsageRecord(t, f.d.DB, testfx.Usage{UserID: f.buyer, SellerID: f.selfOp, ListingID: f.lB, Model: "qwen-max", BuyerCost: 72000, Income: 72000, At: at})
	add := func(when time.Time, cost any, fee int64) int64 {
		id := ids.New()
		exec(`INSERT INTO usage_records (id,litellm_call_id,base_request_id,user_id,seller_id,listing_id,model_code,
		  usage_source,call_type,buyer_cost,paid_by_cash_refundable,seller_income,platform_fee,billing_state,request_time,source,po_item_id,po_cost)
		  VALUES ($1,$2,$3,$4,$5,$6,'gpt-4o',1,1,72000,72000,72000,$7,1,$8,1,$9,$10)`,
			id, ids.Format(ids.Request, id)+".2", ids.Format(ids.Request, id), f.buyer, f.selfOp, platform, fee, when, item, cost)
		return id
	}
	first := add(at, 40000, 0)
	add(f.today, 40000, 0)
	f.rollAll(t)
	sp, err := f.h.selfOpProfit(ctx, span{From: f.yday, To: f.yday}, f.now)
	if err != nil || sp.Gross != 144000 || sp.UnknownByReason[costUnknownPOItem] != 72000 ||
		sp.UnknownByReason[costUnknownNotUpstream] != 72000 {
		t.Fatalf("self and procured sales: %+v %v", sp, err)
	}
	// 预付抵扣 0.05，新增应付 0.02，穿透应付 0.01，结清 0.02。结清不重复计采购成本。
	var balance, payable int64
	for _, r := range []struct {
		kind     int16
		pre, pay int64
	}{
		{enum.POLedPrepay, 50000, 0}, {enum.POLedConsume, -50000, 0}, {enum.POLedPayable, 0, 20000},
		{enum.POLedOvershoot, 0, 10000}, {enum.POLedPayableSettle, 0, -20000},
	} {
		balance += r.pre
		payable += r.pay
		exec(`INSERT INTO po_ledger(id,po_id,kind,amount,payable_delta,balance_after,payable_after) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			ids.New(), po, r.kind, r.pre, r.pay, balance, payable)
	}
	day := f.yday.Format(time.DateOnly)
	calls := func(seller int64) []tradeCall {
		t.Helper()
		path := "/api/admin/overview/trades?from=" + day + "&to=" + day + "&seller_id=" + ids.Format(ids.User, seller)
		r := call(t, f.h.adminTradeCalls, fin, path)
		var out tradeList[tradeCall]
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil {
			t.Fatalf("calls %q", r.Raw)
		}
		return out.Items
	}
	if rows := calls(f.seller); len(rows) != 1 || rows[0].Purchase != nil {
		t.Fatalf("market: %+v", rows)
	}
	rows := calls(f.selfOp)
	if len(rows) != 2 {
		t.Fatalf("self: %+v", rows)
	}
	if rows[0].Purchase == nil {
		rows[0], rows[1] = rows[1], rows[0]
	}
	x := rows[0].Purchase
	if x == nil || rows[1].Purchase != nil || x.UsageID != ids.Format(ids.UsageRecord, first) || *x.Cost != 40000 || x.OrderID != order || x.OrderNo != "PO-TEST" {
		t.Fatalf("procurement: %+v", rows)
	}
	const base = "/api/admin/overview/purchase-costs?order_id="
	path := base + order
	pick := "&usage_id=" + x.UsageID + "&request_time=" + url.QueryEscape(rows[0].RequestTime.Format(time.RFC3339Nano))
	get := func(uri string) purchaseCosts {
		t.Helper()
		r := call(t, f.h.adminPurchaseCosts, fin, uri)
		var out purchaseCosts
		if r.Code != 200 || json.Unmarshal([]byte(r.Raw), &out) != nil {
			t.Fatalf("costs %s", r.Raw)
		}
		return out
	}
	c := get(path + pick)
	if c.Focus == nil || c.Focus.RequestID != rows[0].RequestID || c.Focus.Gross != 72000 || *c.Focus.Cost != 40000 || c.Records != 2 || c.UsageCost != 80000 || c.LedgerCost != 80000 ||
		c.Prepaid != 50000 || c.Payable != 20000 || c.Overshoot != 10000 || c.OrderPayableBalance != 10000 || c.LedgerPayableBalance != 10000 || c.OrderPrepayBalance != 0 || c.LedgerPrepayBalance != 0 || c.WithFee != 0 || c.Missing != 0 {
		t.Fatalf("summary %+v", c)
	}
	for _, tc := range []struct {
		role context.Context
		uri  string
		code int
	}{
		{ctx, path, 401}, {ops, path, 403}, {super, path, 200}, {fin, base + "bad", 400}, {fin, path + "&usage_id=" + x.UsageID, 400},
		{fin, base + ids.Format(ids.PurchaseOrder, ids.New()), 404},
		{fin, path + "&usage_id=" + ids.Format(ids.UsageRecord, market) + "&request_time=" + url.QueryEscape(at.Format(time.RFC3339)), 404},
		{fin, path + "&usage_id=" + x.UsageID + "&request_time=" + url.QueryEscape(f.today.Format(time.RFC3339)), 404},
	} {
		if r := call(t, f.h.adminPurchaseCosts, tc.role, tc.uri); r.Code != tc.code {
			t.Fatalf("want %d got %d %s", tc.code, r.Code, r.Raw)
		}
	}
	add(at, nil, 3)
	add(at, 0, 0)
	add(at, 150, 0)
	c = get(path)
	if c.Focus != nil || c.Missing != 1 || c.WithFee != 1 || c.UsageCost-c.LedgerCost != 150 || c.Records != 5 {
		t.Fatalf("exceptions %+v", c)
	}
}
