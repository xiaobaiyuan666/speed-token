package billing

import (
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/procurement"
)

// poListing 建一张执行中的预付采购单（余额 balance）和它的平台采购挂牌：主体是自营卖家 f.self，引用第三方卖家 f.seller 的资产。
// 采购价 1.00 / 4.00 / 0.25 / 1.00，售价与开放挂牌相同 2.00 / 8.00 / 0.50 / 2.00。
func (f *fixture) poListing(balance int64, overage bool) (poID, itemID, lid int64) {
	f.t.Helper()
	var assetID int64
	if err := f.pool.QueryRow(f.ctx, `SELECT asset_id FROM listings WHERE id = $1`, f.listing).Scan(&assetID); err != nil {
		f.t.Fatal(err)
	}
	poID, itemID, lid = ids.New(), ids.New(), ids.New()
	f.exec(`INSERT INTO purchase_orders (id, po_no, supplier_id, status, payment_terms, prepay_total, valid_from, valid_to, created_by,
		prepay_paid, prepay_balance, overage_allowed, confirm_deadline) VALUES ($1, $2, $3, 6, 1, $4, now() - interval '1 day', now() + interval '30 days', 1, $4, $4, $5, now())`,
		poID, ids.NewNo("PO"), f.seller, balance, overage)
	f.exec(`INSERT INTO po_ledger (id, po_id, kind, amount, balance_after, payable_after) VALUES ($1, $2, 1, $3, $3, 0)`, ids.New(), poID, balance)
	f.exec(`INSERT INTO purchase_order_items (id, po_id, asset_id, model_code, source_listing_id, cost_in, cost_out, cost_cache_read, cost_cache_write,
		sale_in, sale_out, sale_cache_read, sale_cache_write, reserved_rpm, reserved_tpm, live, reserve_active)
		VALUES ($1, $2, $3, 'deepseek-chat', $4, 1000000, 4000000, 250000, 1000000, 2000000, 8000000, 500000, 2000000, 10, 10000, true, true)`,
		itemID, poID, assetID, f.listing)
	f.exec(`INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code, status, po_item_id, engine_state)
		VALUES ($1, $2, $3, 'deepseek-chat', 'deepseek-chat', 1, 2, $4, 4, $5, 2)`, lid, assetID, f.self, shortCode(), itemID)
	f.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
		VALUES ($1, $2, 2000000, 8000000, 500000, 2000000, now() - interval '30 days')`, ids.New(), lid)
	f.exec(`UPDATE purchase_order_items SET platform_listing_id = $2 WHERE id = $1`, itemID, lid)
	return
}

// 平台采购挂牌的入账（方案 5.2、7.1）：买家扣费、采购成本抵扣预付在同一个入账事务里；
// 采购成本 = 平台计费 token × 采购价；服务费为 0、可用赠送余额（同自营）；开放挂牌不受影响。
func TestIngestPOListingDeductsPrepay(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerGift, 10_000)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	poID, itemID, lid := f.poListing(1_000_000, false)

	m := f.meter(lid)
	open := f.meter(f.listing)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m, open}); err != nil {
		t.Fatal(err)
	}
	var cost, fee, gift, poCost, poItem int64
	if err := f.pool.QueryRow(f.ctx, `SELECT buyer_cost, platform_fee, paid_by_gift, po_cost, po_item_id FROM usage_records WHERE litellm_call_id = $1`, m.RequestID).
		Scan(&cost, &fee, &gift, &poCost, &poItem); err != nil {
		t.Fatal(err)
	}
	// 12,345 × 1.00 + 4,000 × 0.25 + 678 × 4.00 = 16,057 微元；买家照售价 32,114，赠送先扣
	if cost != 32_114 || fee != 0 || gift != 10_000 || poCost != 16_057 || poItem != itemID {
		t.Fatalf("record %d %d %d %d %d", cost, fee, gift, poCost, poItem)
	}
	if n := f.scalar(`SELECT count(*) FROM usage_records WHERE litellm_call_id = $1 AND po_cost IS NULL AND po_item_id IS NULL`, open.RequestID); n != 1 {
		t.Fatal("open listing record carries po cost")
	}
	if b := f.scalar(`SELECT prepay_balance FROM purchase_orders WHERE id = $1`, poID); b != 1_000_000-16_057 {
		t.Fatalf("balance %d", b)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = 2 AND amount = -16057 AND record_n = 1`, poID); n != 1 {
		t.Fatalf("consume ledger %d", n)
	}
	if s := f.scalar(`SELECT sale_gross FROM purchase_orders WHERE id = $1`, poID); s != 32_114 {
		t.Fatalf("sale gross %d", s)
	}
	// 重复提交不重复抵扣
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m}); err != nil {
		t.Fatal(err)
	}
	if b := f.scalar(`SELECT prepay_balance FROM purchase_orders WHERE id = $1`, poID); b != 1_000_000-16_057 {
		t.Fatalf("double deduct %d", b)
	}
	d := &app.Deps{DB: f.pool, Settings: settings.New(f.pool), Clock: f.clk}
	if res, err := procurement.New(d).CheckInvariants(f.ctx); err != nil || len(res.Failed) != 0 {
		t.Fatalf("invariants %+v %v", res.Details, err)
	}
}

// 预付用完（不允许超额）：余额扣到 0，不够的部分记穿透应付；采购单进入已用完、平台采购挂牌在同一事务里暂停（网关拦截名单）。
func TestIngestPOExhaustPausesListing(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	poID, _, lid := f.poListing(20_000, false)
	m1, m2 := f.meter(lid), f.meter(lid)
	m2.StartedAt = m2.StartedAt.Add(time.Millisecond)
	if err := f.svc.SubmitMeters(f.ctx, []Meter{m1, m2}); err != nil {
		t.Fatal(err)
	}
	var status int16
	var bal, payable, overshoot int64
	if err := f.pool.QueryRow(f.ctx, `SELECT status, prepay_balance, payable_balance, overshoot_total FROM purchase_orders WHERE id = $1`, poID).
		Scan(&status, &bal, &payable, &overshoot); err != nil {
		t.Fatal(err)
	}
	if status != enum.POExhausted || bal != 0 || payable != 2*16_057-20_000 || overshoot != payable {
		t.Fatalf("po %d %d %d %d", status, bal, payable, overshoot)
	}
	var st int16
	var reason string
	if err := f.pool.QueryRow(f.ctx, `SELECT status, pause_reason FROM listings WHERE id = $1`, lid).Scan(&st, &reason); err != nil {
		t.Fatal(err)
	}
	if st != enum.ListingPaused || reason != enum.PausePOExhausted {
		t.Fatalf("listing %d %s", st, reason)
	}
	if n := f.scalar(`SELECT count(*) FROM gateway_blocklist WHERE scope = $1 AND scope_id = $2 AND lifted_at IS NULL`, enum.BlockListing, lid); n != 1 {
		t.Fatalf("blocklist %d", n)
	}
}

// 允许超额：余额用完后照常卖，超出部分记应付（payable），采购单不暂停。
func TestIngestPOOverageAllowed(t *testing.T) {
	f := newFixture(t)
	f.fund(f.buyer, enum.LedgerCashRefundable, 1_000_000)
	poID, _, _ := f.poListing(10_000, true)
	var lid int64
	if err := f.pool.QueryRow(f.ctx, `SELECT platform_listing_id FROM purchase_order_items WHERE po_id = $1`, poID).Scan(&lid); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SubmitMeters(f.ctx, []Meter{f.meter(lid)}); err != nil {
		t.Fatal(err)
	}
	if st := f.scalar(`SELECT status FROM purchase_orders WHERE id = $1`, poID); st != int64(enum.POActive) {
		t.Fatalf("status %d", st)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = 3 AND payable_delta = 6057`, poID); n != 1 {
		t.Fatalf("payable ledger %d", n)
	}
}
