package procurement

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 审查修正的回归测试。采购价 1 / 4 元每百万 token：f.consume(…, 100_000_000, 25_000_000) = 200 元，(…, 50_000_000, 12_500_000) = 100 元。

func ppv(x int64) map[string]string { return map[string]string{"id": ids.Format(ids.POPayment, x)} }

// livePO：分批预付 1,000 元（两批各 500 元），第一批到账、平台采购挂牌上架、进入执行中。
func (f *fx) livePO() (id int64, it *Item, lid int64) {
	t := f.t
	t.Helper()
	id = idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id)); r.Code != 200 {
		t.Fatalf("review: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id)); r.Code != 200 {
		t.Fatalf("confirm: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 1))); r.Code != 200 {
		t.Fatalf("register: %d %s", r.Code, r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	it = items[0]
	lid = *it.PlatformListingID
	f.activateListing(lid)
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	if p := f.po(id); p.Status != enum.POActive || p.PrepayBalance != 500_000_000 {
		t.Fatalf("not live %+v", p)
	}
	return
}

func (f *fx) batch(poID int64, kind int16, n int) int64 {
	return f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND batch_no = $3`, poID, kind, n)
}

func (f *fx) setting(key, v string) {
	f.exec(`UPDATE system_settings SET value = $2 WHERE key = $1`, key, v)
	f.d.Settings.Invalidate()
}

func (f *fx) listing(lid int64) *asset.Listing {
	l, err := asset.GetListing(f.ctx, f.pool, lid, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *fx) invariantsOK() {
	f.t.Helper()
	if inv, err := f.s.CheckInvariants(f.ctx); err != nil || len(inv.Failed) != 0 {
		f.t.Fatalf("invariants: %+v %v", inv.Details, err)
	}
}

// 供应商冻结期间在途调用把预付扣到 0：挂牌已因 po_supplier 暂停，解冻后不能回到在售（否则每笔都记穿透、应付无上限）；
// 重新验真通过也一样；就算挂牌被别的路径放回在售，已用完单子的下一笔入账立刻再暂停；续付后正常恢复。
func TestPOExhaustedWhileSupplierFrozen(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.exec(`UPDATE seller_profiles SET status = 3 WHERE user_id = $1`, f.supplier)
	f.s.RunMonitor(f.ctx)
	if l := f.listing(lid); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOSupplier {
		t.Fatalf("supplier gate %d %v", l.Status, l.PauseReason)
	}
	for range 3 {
		f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	}
	if p := f.po(id); p.Status != enum.POExhausted || p.PayableBalance != 100_000_000 {
		t.Fatalf("exhausted %+v", p)
	}
	f.exec(`UPDATE seller_profiles SET status = 2 WHERE user_id = $1`, f.supplier)
	f.s.RunMonitor(f.ctx)
	if l := f.listing(lid); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOExhausted {
		t.Fatalf("listing back on sale while exhausted: %d %v", l.Status, *l.PauseReason)
	}
	// 被直接放回在售（模拟任何绕过的路径）：下一笔入账立即再暂停
	f.exec(`UPDATE listings SET status = $2, pause_reason = NULL, paused_by = NULL WHERE id = $1`, lid, enum.ListingListed)
	f.consume(id, it.ID, lid, 50_000_000, 12_500_000)
	if l := f.listing(lid); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOExhausted {
		t.Fatalf("not re-paused on consume: %d %v", l.Status, l.PauseReason)
	}
	// 再放回一次：监控兜底暂停
	f.exec(`UPDATE listings SET status = $2, pause_reason = NULL, paused_by = NULL WHERE id = $1`, lid, enum.ListingListed)
	f.s.RunMonitor(f.ctx)
	if l := f.listing(lid); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOExhausted {
		t.Fatalf("not re-paused by monitor: %d %v", l.Status, l.PauseReason)
	}
	// 第二批到账：先抵扣 200 元穿透，余额 300，恢复执行与挂牌
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 2))); r.Code != 200 {
		t.Fatalf("register 2: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.POActive || p.PrepayBalance != 300_000_000 || p.PayableBalance != 0 {
		t.Fatalf("after pay2 %+v", p)
	}
	if l := f.listing(lid); l.Status != enum.ListingListed {
		t.Fatalf("not resumed %d", l.Status)
	}
	f.invariantsOK()
}

// 关单后才入账的在途调用：应付不能挂在已关闭的单上没人管——单子重新打开（终止过的回到已终止），应付结清后再关闭。
func TestPOLateUsageAfterClose(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	f.consume(id, it.ID, lid, 50_000_000, 12_500_000)
	if p := f.po(id); p.Status != enum.POExhausted || p.PrepayBalance != 0 || p.PayableBalance != 0 {
		t.Fatalf("exhausted exactly %+v", p)
	}
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"双方协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"status":"closed"`) {
		t.Fatalf("terminate: %d %s", r.Code, r.Body)
	}
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 下架时还在跑的流式请求
	p := f.po(id)
	if p.Status != enum.POTerminated || p.PayableBalance != 200_000_000 || p.ClosedAt != nil {
		t.Fatalf("not reopened %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'reopened'`, id); n != 1 {
		t.Fatalf("reopened event %d", n)
	}
	f.invariantsOK()
	if res, _ := f.s.RunMonitor(f.ctx); res.Closed != 0 {
		t.Fatalf("closed with payable %+v", res)
	}
	// 不按对账单付款的单子终止 / 结清后还有应付 → 系统在监控里按应付余额自动建应付结清批次（不再需要财务手点）
	ps := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3 AND amount = 200000000`,
		id, enum.POPayPayableSettle, enum.POPayDue)
	if ps == 0 {
		t.Fatal("payable settlement not auto-created")
	}
	// 再手点「新建应付结清」会被拦下：超过应付余额（含已建未付的批次），不会给同一笔应付排两次款
	if r := f.call(f.s.handlePayableSettle, "POST", `{"amount_micros":200000000}`, &f.fin, 0, pv(id)); r.Code != 409 {
		t.Fatalf("manual settle must be refused: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"PS1","paid_on":"2026-11-20"}`, &f.fin, 0, ppv(ps)); r.Code != 200 {
		t.Fatalf("register settle: %d %s", r.Code, r.Body)
	}
	if p = f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed again %+v", p)
	}
	f.invariantsOK()
	// 不变式兜底：关闭的单子有余额要报
	f.exec(`UPDATE purchase_orders SET payable_balance = 1, payable_total = payable_total + 1 WHERE id = $1`, id)
	f.exec(`INSERT INTO po_ledger (id, po_id, kind, amount, payable_delta, balance_after, payable_after) VALUES ($1, $2, $3, 0, 1, 0, 1)`, ids.New(), id, enum.POLedRefundExcess)
	inv, _ := f.s.CheckInvariants(f.ctx)
	if len(inv.Failed) != 1 || !strings.Contains(strings.Join(inv.Details[id], ","), "closed_with_balance") {
		t.Fatalf("closed_with_balance not detected %+v", inv.Details)
	}
}

// 终止前已登记、待复核的预付：终止后复核通过照样生效（记进余额，退还批次金额跟着变），单子能走到关闭；
// 复核驳回则直接取消该批次，不挡关单。
func TestPOPendingPrepayAcrossTerminate(t *testing.T) {
	for _, approve := range []bool{true, false} {
		t.Run(map[bool]string{true: "approve", false: "reject"}[approve], func(t *testing.T) {
			f := newFx(t)
			id, _, _ := f.livePO()
			f.setting("po_payment_review_threshold", "100000000") // 100 元以上要复核
			pay2 := f.batch(id, enum.POPayPrepay, 2)
			f.exec(`UPDATE po_payments SET status = $2, due_at = now() WHERE id = $1`, pay2, enum.POPayDue)
			if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(pay2)); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_review"`) {
				t.Fatalf("register 2: %d %s", r.Code, r.Body)
			}
			if r := f.call(f.s.handleTerminate, "POST", `{"reason":"供应商严重违约"}`, &f.super, 0, pv(id)); r.Code != 200 {
				t.Fatalf("terminate: %d %s", r.Code, r.Body)
			}
			want := int64(500_000_000)
			if approve {
				if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, ppv(pay2)); r.Code != 200 {
					t.Fatalf("review after terminate: %d %s", r.Code, r.Body)
				}
				want = 1_000_000_000
			} else {
				if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":false,"note":"流水号不符"}`, &f.fin2, 0, ppv(pay2)); r.Code != 200 {
					t.Fatalf("reject after terminate: %d %s", r.Code, r.Body)
				}
				if st := f.scalar(`SELECT status FROM po_payments WHERE id = $1`, pay2); st != int64(enum.POPayCanceled) {
					t.Fatalf("rejected batch status %d", st)
				}
			}
			if p := f.po(id); p.PrepayBalance != want {
				t.Fatalf("balance %d want %d", p.PrepayBalance, want)
			}
			refund := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`, id, enum.POPayRefund, enum.POPayDue)
			if amt := f.scalar(`SELECT amount FROM po_payments WHERE id = $1`, refund); amt != want {
				t.Fatalf("refund amount %d want %d", amt, want)
			}
			if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF1","paid_on":"2026-11-16"}`, &f.fin, 0, ppv(refund)); r.Code != 200 {
				t.Fatalf("refund register: %d %s", r.Code, r.Body)
			}
			if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, ppv(refund)); r.Code != 200 {
				t.Fatalf("refund review: %d %s", r.Code, r.Body)
			}
			if p := f.po(id); p.Status != enum.POClosed || p.Refunded != want {
				t.Fatalf("not closed %+v", p)
			}
			f.invariantsOK()
		})
	}
}

// 已建好的应付结清批次：下一批预付到账时不再抵扣这部分应付（否则同一笔应付既被预付抵掉、又被现金付一次），批次照常能登记。
func TestPOOffsetKeepsOpenSettleBatch(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	for range 3 {
		f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	}
	if p := f.po(id); p.Status != enum.POExhausted || p.PayableBalance != 100_000_000 {
		t.Fatalf("exhausted %+v", p)
	}
	if r := f.call(f.s.handlePayableSettle, "POST", `{"amount_micros":60000000}`, &f.fin, 0, pv(id)); r.Code != 200 {
		t.Fatalf("payable settle: %d %s", r.Code, r.Body)
	}
	f.s.RunMonitor(f.ctx) // 下一批转待付款
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 2))); r.Code != 200 {
		t.Fatalf("register 2: %d %s", r.Code, r.Body)
	}
	// 只抵扣没进结清批次的 40 元
	if p := f.po(id); p.Status != enum.POActive || p.PayableOffset != 40_000_000 || p.PayableBalance != 60_000_000 || p.PrepayBalance != 460_000_000 {
		t.Fatalf("after pay2 %+v", p)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"PS1","paid_on":"2026-11-16"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPayableSettle, 1))); r.Code != 200 {
		t.Fatalf("register settle: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.PayableBalance != 0 || p.PayableSettled != 60_000_000 {
		t.Fatalf("after settle %+v", p)
	}
	f.invariantsOK()
}

// 待复核的退还批次：复核期间在途调用又抵扣了余额，复核照样能通过——按余额记退还，多退部分记应付（refund_excess），结清后关闭。
func TestPORefundReviewAfterLateConsume(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"双方协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate: %d %s", r.Code, r.Body)
	}
	f.setting("po_payment_review_threshold", "100000000")
	refund := f.batch(id, enum.POPayRefund, 1)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF1","paid_on":"2026-11-16"}`, &f.fin, 0, ppv(refund)); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_review"`) {
		t.Fatalf("refund register: %d %s", r.Code, r.Body)
	}
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 复核期间入账的在途调用
	f.s.RunMonitor(f.ctx)
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, ppv(refund)); r.Code != 200 {
		t.Fatalf("refund review: %d %s", r.Code, r.Body)
	}
	p := f.po(id)
	if p.Status != enum.POTerminated || p.PrepayBalance != 0 || p.Refunded != 300_000_000 || p.PayableBalance != 200_000_000 {
		t.Fatalf("after refund review %+v", p)
	}
	if n := f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2 AND payable_delta = 200000000`, id, enum.POLedRefundExcess); n != 1 {
		t.Fatalf("refund_excess ledger %d", n)
	}
	f.invariantsOK()
	f.call(f.s.handlePayableSettle, "POST", `{"amount_micros":200000000}`, &f.fin, 0, pv(id))
	ps := f.batch(id, enum.POPayPayableSettle, 1)
	f.call(f.s.handleRegister, "POST", `{"bank_ref":"PS1","paid_on":"2026-11-17"}`, &f.fin, 0, ppv(ps))
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true}`, &f.fin2, 0, ppv(ps)); r.Code != 200 {
		t.Fatalf("settle review: %d %s", r.Code, r.Body)
	}
	if p = f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// 穿透告警按「每次用完」算：一次用完最多一条；停在已用完等付款超过 7 天不会每天重复告警。
func TestPOOvershootAlertPerEpisode(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	for range 3 {
		f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	}
	count := func() int64 { return f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1`, RuleOvershoot) }
	f.s.RunMonitor(f.ctx)
	if n := count(); n != 1 {
		t.Fatalf("overshoot alert %d", n)
	}
	for range 10 {
		f.clk.Advance(24 * time.Hour)
		f.s.RunMonitor(f.ctx)
	}
	if n := count(); n != 1 {
		t.Fatalf("repeated overshoot alerts %d", n)
	}
	// 下一批到账后新的一轮没有穿透：不告警
	f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-11-25"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 2)))
	f.consume(id, it.ID, lid, 50_000_000, 12_500_000)
	f.clk.Advance(24 * time.Hour)
	f.s.RunMonitor(f.ctx)
	if n := count(); n != 1 {
		t.Fatalf("alert without new overshoot %d", n)
	}
}

// 发起与复核分离：超管改过别人的草稿并提交，就不能再做财务复核（也不能做超管审批）。
func TestPOEditorCannotReview(t *testing.T) {
	f := newFx(t)
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	if r := f.call(f.s.handleUpdate, "PUT", poBody(f.supplier, f.open, ""), &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("super update: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSubmit, "POST", "", &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("super submit: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.super, 0, pv(id)); r.Code != 403 {
		t.Fatalf("editor reviews own changes: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id)); r.Code != 200 {
		t.Fatalf("finance review: %d %s", r.Code, r.Body)
	}
}

// 供应商视角的时间线不含内部动作（复核、售价调整、追加预付申请）的事件与备注。
func TestPOSupplierTimelineHidesInternal(t *testing.T) {
	f := newFx(t)
	id, it, _ := f.livePO()
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":100000000,"reason":"内部：供应商好说话，多压点量"}`, &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("top up: %d %s", r.Code, r.Body)
	}
	ip := map[string]string{"id": ids.Format(ids.PurchaseOrder, id), "item_id": ids.Format(ids.POItem, it.ID)}
	if r := f.call(f.s.handleSalePriceRequest, "POST", `{"price_in_micros_per_m":2200000,"price_out_micros_per_m":8800000,"price_cache_read_micros_per_m":550000,"price_cache_write_micros_per_m":2200000,"reason":"内部定价理由"}`, &f.ops, 0, ip); r.Code != 200 {
		t.Fatalf("sale request: %d %s", r.Code, r.Body)
	}
	r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id))
	if r.Code != 200 {
		t.Fatalf("seller get %d", r.Code)
	}
	for _, s := range []string{`"action":"reviewed"`, `"action":"submitted"`, `"action":"created"`, `"action":"top_up_requested"`, `"action":"sale_price_requested"`, "内部"} {
		if strings.Contains(r.Body, s) {
			t.Fatalf("supplier sees %s: %s", s, r.Body)
		}
	}
	if !strings.Contains(r.Body, `"action":"activated"`) || !strings.Contains(r.Body, `"action":"approved"`) {
		t.Fatalf("supplier timeline missing public events: %s", r.Body)
	}
	if r := f.call(f.s.handleGet, "GET", "", &f.ops, 0, pv(id)); !strings.Contains(r.Body, `"action":"sale_price_requested"`) {
		t.Fatalf("admin timeline missing internal events")
	}
}

// 每日不变式核对用到的部分索引存在（usage_records 按月分区，不能每天顺序扫全部历史）。
func TestUsagePOItemIndex(t *testing.T) {
	f := newFx(t)
	if n := f.scalar(`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'usage_records' AND indexname = 'usage_records_po_item_idx'`); n != 1 {
		t.Fatalf("index missing")
	}
}

// 审查修正：平台采购登记专票时也查结算申请里卖家在用的发票（供应商就是卖家），同号拦下；结算申请撤掉后可以登记。
func TestStatementInvoiceChecksSellerInvoices(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.postpayLive()
	f.consume(id, it.ID, lid, 106_000_000, 0)
	f.ledgerAt(id, bj(2026, 11, 20, 12))
	f.clk.Set(bj(2026, 12, 3, 9))
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	f.call(f.s.handleSellerStatementConfirm, "POST", "", nil, f.supplier, sv(sid))
	rid := ids.New()
	f.exec(`INSERT INTO settlement_requests (id, request_no, seller_id, statement_ids, amount, payout_account_snapshot, status)
		VALUES ($1::bigint, 'SR-X-'||$1::text, $2, '{1}', 10000, '{}', $3)`, rid, f.supplier, enum.SettleReviewing)
	f.exec(`INSERT INTO seller_invoices (id, seller_id, settlement_request_id, invoice_no, amount, file_key) VALUES ($1, $2, $3, '77001234', 10000, 'k')`,
		ids.New(), f.supplier, rid)
	reg := func() resp {
		return f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"77001234","amount_micros":106000000,"tax_rate_ppm":60000,"invoice_date":"2026-12-03","file_key":"k"}`,
			&f.fin, 0, sv(sid))
	}
	if r := reg(); r.Code != 409 || !strings.Contains(r.Body, "结算申请") {
		t.Fatalf("number used by settlement request must be rejected %d %s", r.Code, r.Body)
	}
	f.exec(`UPDATE settlement_requests SET status = $2 WHERE id = $1`, rid, enum.SettleCanceled)
	if r := reg(); r.Code != 200 {
		t.Fatalf("after request canceled %d %s", r.Code, r.Body)
	}
}
