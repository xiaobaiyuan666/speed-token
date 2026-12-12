package procurement

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func idOf(t *testing.T, r resp) int64 {
	t.Helper()
	m := r.json(t)
	id, err := ids.Parse(ids.PurchaseOrder, m["id"].(string))
	if err != nil {
		t.Fatalf("id %v", m["id"])
	}
	return id
}

func pv(id int64) map[string]string {
	return map[string]string{"id": ids.Format(ids.PurchaseOrder, id)}
}

// 分批预付全流程（方案第 4、5 节）：起草校验 → 提交 → 财务复核（不能自审）→ 同一资产 × 模型不能重叠 → 供应商签署 → 首批付款 →
// 建平台采购挂牌（限速拆分）→ 上架后执行中 → 抵扣、触发下一批、余额提醒 → 用完自动暂停（穿透记应付）→ 下一批到账先抵扣应付并恢复 →
// 不变式 → 售价调整（发起 → 复核）→ 到期顺延 30 天 → 再到期结清、退款到账后关闭。
func TestPOTrancheFlow(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账

	// 售价低于供应商开放挂牌价（非独家、未豁免）、低于采购价都拒绝
	bad := strings.Replace(poBody(f.supplier, f.open, ""), `"sale_in_micros_per_m":2000000`, `"sale_in_micros_per_m":1500000`, 1)
	if r := f.call(f.s.handleCreate, "POST", bad, &f.ops, 0, nil); r.Code != 400 || !strings.Contains(r.Body, "开放挂牌价") {
		t.Fatalf("below open price: %d %s", r.Code, r.Body)
	}
	bad = strings.Replace(poBody(f.supplier, f.open, ""), `"sale_out_micros_per_m":8000000`, `"sale_out_micros_per_m":3000000`, 1)
	if r := f.call(f.s.handleCreate, "POST", bad, &f.ops, 0, nil); r.Code != 400 || !strings.Contains(r.Body, "采购价") {
		t.Fatalf("below cost: %d %s", r.Code, r.Body)
	}
	bad = strings.Replace(poBody(f.supplier, f.open, ""), `"reserved_rpm":20`, `"reserved_rpm":100`, 1)
	if r := f.call(f.s.handleCreate, "POST", bad, &f.ops, 0, nil); r.Code != 400 || !strings.Contains(r.Body, "预留量") {
		t.Fatalf("reserve too big: %d %s", r.Code, r.Body)
	}
	r := f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"draft"`) {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	id := idOf(t, r)
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"status":"approving"`) {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	// 供应商在审批通过前看不到
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id)); r.Code != 404 {
		t.Fatalf("supplier sees approving: %d", r.Code)
	}
	// 发起人不能复核；财务复核通过（预付 1,000 元不到 5 万，不经超管）
	if r := f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.ops, 0, pv(id)); r.Code != 403 {
		t.Fatalf("self review: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleReview, "POST", `{"approve":true,"note":"ok"}`, &f.fin, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"supplier_confirming"`) || !strings.Contains(r.Body, `"account_no_tail":"8888"`) {
		t.Fatalf("review: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 53`, f.supplier); n != 1 {
		t.Fatalf("to-confirm message %d", n)
	}
	// 同一资产 × 模型不能挂两张生效中的采购单
	r = f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops2, 0, nil)
	id2 := idOf(t, r)
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops2, 0, pv(id2)); r.Code != 409 {
		t.Fatalf("overlap: %d %s", r.Code, r.Body)
	}

	// 供应商：列表、详情（不含售价）、签署（协议版本必须是当前版本）
	if r := f.call(f.s.handleSellerList, "GET", "", nil, f.supplier, nil); r.Code != 200 || !strings.Contains(r.Body, `"total":1`) {
		t.Fatalf("seller list: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id))
	if r.Code != 200 || strings.Contains(r.Body, `"sale"`) || strings.Contains(r.Body, "gross_margin") || !strings.Contains(r.Body, `"current_agreement"`) {
		t.Fatalf("seller detail: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, ids.New())+`"}`, nil, f.supplier, pv(id)); r.Code != 409 {
		t.Fatalf("wrong agreement: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`","display_consent":true,"display_name":"某某科技"}`, nil, f.supplier, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"paying"`) || !strings.Contains(r.Body, `"version":"v1"`) {
		t.Fatalf("confirm: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM agreement_signatures WHERE agreement_id = $1 AND user_id = $2`, f.agr, f.supplier); n != 1 {
		t.Fatal("signature not stored")
	}
	if n := f.scalar(`SELECT count(*) FROM po_payments WHERE po_id = $1 AND status = $2`, id, enum.POPayDue); n != 1 {
		t.Fatalf("due batches %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM po_payments WHERE po_id = $1 AND status = $2`, id, enum.POPayPlanned); n != 1 {
		t.Fatalf("planned batches %d", n)
	}
	pay1 := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND batch_no = 1`, id)
	pay2 := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND batch_no = 2`, id)
	pp := func(x int64) map[string]string { return map[string]string{"id": ids.Format(ids.POPayment, x)} }

	// 首批付款登记：流水号、日期必填；生效后进入上线验真并建平台采购挂牌
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":""}`, &f.fin, 0, pp(pay1)); r.Code != 400 {
		t.Fatalf("register empty: %d", r.Code)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK001","paid_on":"2026-11-14","voucher_key":"vch"}`, &f.fin, 0, pp(pay1)); r.Code != 200 || !strings.Contains(r.Body, `"status":"done"`) {
		t.Fatalf("register: %d %s", r.Code, r.Body)
	}
	p := f.po(id)
	if p.Status != enum.POGoingLive || p.PrepayBalance != 500_000_000 {
		t.Fatalf("after pay1: %s %d", enum.POStatus(p.Status).Code(), p.PrepayBalance)
	}
	items, _ := Items(f.ctx, f.pool, id)
	it := items[0]
	if it.PlatformListingID == nil || !it.ReserveActive {
		t.Fatal("platform listing not created")
	}
	lid := *it.PlatformListingID
	l, _ := asset.GetListing(f.ctx, f.pool, lid, false)
	if l.SellerID != f.platform || l.AssetID != f.asset || l.Status != enum.ListingPendingReview || l.ActivationRequestedAt == nil || l.RPM != 20 || l.TPM != 200_000 {
		t.Fatalf("platform listing %+v", l)
	}
	// 限速拆分：开放挂牌写进引擎的 rpm / tpm 扣掉预留量，声明值不变
	open, _ := asset.GetListing(f.ctx, f.pool, f.open, false)
	if rpm, tpm, _ := asset.EffectiveLimits(f.ctx, f.pool, open, open.RPM, open.TPM); rpm != 80 || tpm != 800_000 || open.RPM != 100 {
		t.Fatalf("effective limits %d %d", rpm, tpm)
	}
	f.activateListing(lid)
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Activated != 1 {
		t.Fatalf("monitor activate: %+v %v", res, err)
	}
	if p = f.po(id); p.Status != enum.POActive {
		t.Fatalf("not active: %s", enum.POStatus(p.Status).Code())
	}

	// 抵扣：200 元一批
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	res, _ := f.s.RunMonitor(f.ctx)
	if res.TranchesDue != 1 {
		t.Fatalf("tranche due %+v", res)
	}
	p = f.po(id)
	if p.PrepayBalance != 100_000_000 || p.Consumed != 400_000_000 || p.LowBalanceAlertedAt == nil {
		t.Fatalf("after consume: %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1`, RuleLowBalance); n != 1 {
		t.Fatalf("low balance alert %d", n)
	}
	// 用完：先扣光 100 元，剩 100 元记穿透应付，采购单已用完、挂牌暂停
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	p = f.po(id)
	if p.Status != enum.POExhausted || p.PrepayBalance != 0 || p.PayableBalance != 100_000_000 || p.OvershootTotal != 100_000_000 {
		t.Fatalf("exhausted: %+v", p)
	}
	if l, _ = asset.GetListing(f.ctx, f.pool, lid, false); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOExhausted {
		t.Fatalf("listing not paused %+v", l)
	}
	if n := f.scalar(`SELECT count(*) FROM gateway_blocklist WHERE scope = 1 AND scope_id = $1 AND lifted_at IS NULL`, lid); n != 1 {
		t.Fatalf("blocklist %d", n)
	}
	// 运营不能手动解除采购单管理的暂停（asset 侧拦）；下一批到账：先抵扣穿透应付，余额 400，恢复执行与挂牌
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK002","paid_on":"2026-11-15"}`, &f.fin2, 0, pp(pay2)); r.Code != 200 {
		t.Fatalf("register 2: %d %s", r.Code, r.Body)
	}
	p = f.po(id)
	if p.Status != enum.POActive || p.PrepayBalance != 400_000_000 || p.PayableBalance != 0 || p.PayableOffset != 100_000_000 || p.LowBalanceAlertedAt != nil {
		t.Fatalf("after pay2: %+v", p)
	}
	if l, _ = asset.GetListing(f.ctx, f.pool, lid, false); l.Status != enum.ListingListed {
		t.Fatalf("listing not resumed %+v", l)
	}

	// 不变式：平；改坏余额后不平并告警，改回再核对清除标记
	if inv, err := f.s.CheckInvariants(f.ctx); err != nil || len(inv.Failed) != 0 {
		t.Fatalf("invariants: %+v %v", inv, err)
	}
	f.exec(`UPDATE purchase_orders SET prepay_balance = prepay_balance + 1 WHERE id = $1`, id)
	if inv, _ := f.s.CheckInvariants(f.ctx); len(inv.Failed) != 1 || f.po(id).InvariantFailedAt == nil {
		t.Fatalf("tamper not detected: %+v", inv)
	}
	f.exec(`UPDATE purchase_orders SET prepay_balance = prepay_balance - 1 WHERE id = $1`, id)
	if inv, _ := f.s.CheckInvariants(f.ctx); len(inv.Failed) != 0 || f.po(id).InvariantFailedAt != nil {
		t.Fatalf("restore: %+v", inv)
	}

	// 售价调整：发起 → 复核（发起人不能复核）；涨价走公示期（多人模式；豁免下限的转超管复核。系统自动通过见 TestPOSalePriceAuto）
	ip := map[string]string{"id": ids.Format(ids.PurchaseOrder, id), "item_id": ids.Format(ids.POItem, it.ID)}
	if r := f.call(f.s.handleSalePriceRequest, "POST", `{"price_in_micros_per_m":1000000,"price_out_micros_per_m":8000000,"reason":"x"}`, &f.ops, 0, ip); r.Code != 400 {
		t.Fatalf("sale below floor: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleSalePriceRequest, "POST", `{"price_in_micros_per_m":2200000,"price_out_micros_per_m":8800000,"price_cache_read_micros_per_m":550000,"price_cache_write_micros_per_m":2200000,"floor_override":true,"reason":"跟随市场"}`, &f.ops, 0, ip)
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"pending"`) {
		t.Fatalf("sale request: %d %s", r.Code, r.Body)
	}
	spID := r.json(t)["id"].(string)
	if r := f.call(f.s.handleSalePriceReview, "POST", `{"approve":true}`, &f.ops, 0, map[string]string{"id": spID}); r.Code != 403 {
		t.Fatalf("self review sale: %d", r.Code)
	}
	if r := f.call(f.s.handleSalePriceReview, "POST", `{"approve":true}`, &f.super, 0, map[string]string{"id": spID}); r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) {
		t.Fatalf("sale review: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM listing_prices WHERE listing_id = $1 AND change_kind = 2 AND price_in = 2200000 AND effective_from > $2`, lid, f.clk.Now()); n != 1 {
		t.Fatalf("scheduled sale price %d", n)
	}

	// 到期：有余额且「顺延再退」→ 顺延 30 天
	p = f.po(id)
	f.clk.Set(p.ValidTo.Add(time.Minute))
	if res, _ := f.s.RunMonitor(f.ctx); res.Extended != 1 {
		t.Fatalf("extend %+v", res)
	}
	p = f.po(id)
	if p.Status != enum.POActive || p.ExtendedAt == nil || !p.ValidTo.Equal(time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("extended %+v", p)
	}
	// 顺延到期：结清（挂牌下架、预留解除、生成退款批次 = 余额），退款到账后关闭
	f.clk.Set(p.ValidTo.Add(time.Minute))
	if res, _ := f.s.RunMonitor(f.ctx); res.Settled != 1 {
		t.Fatalf("settle %+v", res)
	}
	p = f.po(id)
	if p.Status != enum.POSettling {
		t.Fatalf("not settling %s", enum.POStatus(p.Status).Code())
	}
	if l, _ = asset.GetListing(f.ctx, f.pool, lid, false); l.Status != enum.ListingDelisted {
		t.Fatalf("not delisted %d", l.Status)
	}
	if rpm, _, _ := asset.EffectiveLimits(f.ctx, f.pool, open, open.RPM, open.TPM); rpm != 100 {
		t.Fatalf("reserve not released %d", rpm)
	}
	refund := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3 AND amount = 400000000`, id, enum.POPayRefund, enum.POPayDue)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF001","paid_on":"2027-01-14"}`, &f.fin, 0, pp(refund)); r.Code != 200 {
		t.Fatalf("refund register: %d %s", r.Code, r.Body)
	}
	p = f.po(id)
	if p.Status != enum.POClosed || p.PrepayBalance != 0 || p.Refunded != 400_000_000 {
		t.Fatalf("closed %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM purchase_order_items WHERE po_id = $1 AND live`, id); n != 0 {
		t.Fatal("items still live")
	}
	if inv, _ := f.s.CheckInvariants(f.ctx); len(inv.Failed) != 0 {
		t.Fatalf("final invariants %+v", inv.Details)
	}
	// 关闭后同一资产 × 模型可以再发起
	f.exec(`UPDATE purchase_orders SET valid_to = '2027-06-01' WHERE id = $1`, id2)
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops2, 0, pv(id2)); r.Code != 200 {
		t.Fatalf("resubmit after close: %d %s", r.Code, r.Body)
	}
	// 详情：时间线、台账、逐日履约
	r = f.call(f.s.handleGet, "GET", "", &f.fin, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"action":"extended"`) || !strings.Contains(r.Body, `"gross_margin_micros"`) || !strings.Contains(r.Body, `"daily":[`) {
		t.Fatalf("detail: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleLedger, "GET", "", &f.fin, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"kind":"offset"`) || !strings.Contains(r.Body, `"kind":"overshoot"`) {
		t.Fatalf("ledger: %d %s", r.Code, r.Body)
	}
}
