package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestMultiApprovalPaymentsAndPrices(t *testing.T) {
	f := newFx(t)
	id, it, _ := f.livePO()
	f.setting("po_review_threshold", "1000000000")
	f.setting("po_payment_review_threshold", "100000000")
	pay := f.batch(id, enum.POPayPrepay, 2)
	f.exec(`UPDATE po_payments SET status = $2, due_at = now() WHERE id = $1`, pay, enum.POPayDue)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(pay)); r.Code != 200 {
		t.Fatalf("register: %s", r.Body)
	}
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":200000000,"reason":"扩容"}`, &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("topup: %s", r.Body)
	}
	tb := f.scalar(`SELECT id FROM po_payments WHERE po_id=$1 AND requested_by IS NOT NULL`, id)
	for _, tc := range []struct {
		todo     string
		staff    *staff
		expected string
	}{
		{"payment", &f.fin, `"total":0`}, {"payment", &f.fin2, ids.Format(ids.POPayment, pay)},
		{"topup", &f.fin, `"total":0`}, {"topup", &f.super, `"top_up_super":true`},
	} {
		r := f.call(f.s.handlePayments, "GET", "", tc.staff, 0, map[string]string{"?": "todo=" + tc.todo})
		if r.Code != 200 || !strings.Contains(r.Body, tc.expected) {
			t.Fatalf("%s %d: %s", tc.todo, tc.staff.ID, r.Body)
		}
	}
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":false,"note":" "}`, &f.super, 0, ppv(tb)); r.Code != 400 {
		t.Fatalf("missing reason: %s", r.Body)
	}
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":false,"note":"暂不扩容"}`, &f.super, 0, ppv(tb)); r.Code != 200 || !strings.Contains(r.Body, `"top_up_pending":false`) {
		t.Fatalf("rejected: %s", r.Body)
	}
	if r := f.call(f.s.handlePaymentReview, "POST", `{"approve":true,"note":"内部凭证复核通过"}`, &f.fin2, 0, ppv(pay)); r.Code != 200 {
		t.Fatalf("review: %s", r.Body)
	}
	if f.scalar(`SELECT count(*) FROM po_events WHERE po_id=$1 AND action='approval_note' AND actor_id=$2`, id, f.fin2.ID) != 1 {
		t.Fatal("missing internal review note")
	}
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id)); r.Code != 200 || strings.Contains(r.Body, "内部凭证复核通过") {
		t.Fatalf("supplier timeline: %s", r.Body)
	}
	ip := map[string]string{"id": ids.Format(ids.PurchaseOrder, id), "item_id": ids.Format(ids.POItem, it.ID)}
	body := `{"price_in_micros_per_m":2200000,"price_out_micros_per_m":8800000,"price_cache_read_micros_per_m":550000,"price_cache_write_micros_per_m":2200000,"floor_override":true,"reason":"合同约定"}`
	if r := f.call(f.s.handleSalePriceRequest, "POST", body, &f.ops, 0, ip); r.Code != 200 {
		t.Fatalf("request: %s", r.Body)
	}
	for _, tc := range []struct {
		staff    *staff
		expected string
	}{{&f.fin, `"total":0`}, {&f.super, `"total":1`}} {
		r := f.call(f.s.handleSalePrices, "GET", "", tc.staff, 0, map[string]string{"?": "status=pending&for_me=1"})
		if r.Code != 200 || !strings.Contains(r.Body, tc.expected) {
			t.Fatalf("sale prices %d: %s", tc.staff.ID, r.Body)
		}
	}
}

// 超线采购单和扣款都经过两步。验证每一步的分页结果按员工过滤，并随着状态流转消失。
func TestMultiApprovalOrderAndDeduction(t *testing.T) {
	f := newFx(t)
	f.setting("po_review_threshold", "500000000")
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatal(r.Body)
	}
	check := func(deduction bool, todo string, st *staff, n int) {
		t.Helper()
		handler := f.s.handleList
		if deduction {
			handler = f.s.handleDeductionList
		}
		r := f.call(handler, "GET", "", st, 0, map[string]string{"?": "for_me=1&todo=" + todo})
		if r.Code != 200 || !strings.Contains(r.Body, fmt.Sprintf(`"total":%d`, n)) {
			t.Fatalf("queue %s for %d: %s", todo, st.ID, r.Body)
		}
	}
	reviewer := staff{ID: f.fin.ID, Role: enum.RoleSuper}
	author := staff{ID: f.ops.ID, Role: enum.RoleSuper}
	check(false, "review", &author, 0)
	check(false, "review", &f.fin, 1)
	if r := f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id)); r.Code != 200 {
		t.Fatal(r.Body)
	}
	check(false, "review", &f.fin, 0)
	check(false, "approve", &f.fin2, 0)
	check(false, "approve", &reviewer, 0)
	check(false, "approve", &f.super, 1)
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true,"note":"已核实采购总额"}`, &f.super, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, "已核实采购总额") {
		t.Fatal(r.Body)
	}
	check(false, "approve", &f.super, 0)
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id)); r.Code != 200 || strings.Contains(r.Body, "已核实采购总额") {
		t.Fatal(r.Body)
	}
	if r := f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id)); r.Code != 200 {
		t.Fatal(r.Body)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 1))); r.Code != 200 {
		t.Fatal(r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	f.activateListing(*items[0].PlatformListingID)
	if _, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.setting("po_deduction_super_threshold", "5000000")
	now := f.clk.Now()
	body := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`, ts(now.Add(-time.Hour)), ts(now))
	ded := dedID(t, f.call(f.s.handleDeductionCreate, "POST", body, &f.ops, 0, pv(id)))
	check(true, "review", &author, 0)
	check(true, "review", &f.fin, 1)
	if r := f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(ded)); r.Code != 200 || !strings.Contains(r.Body, "pending_super") {
		t.Fatal(r.Body)
	}
	check(true, "approve", &reviewer, 0)
	check(true, "approve", &author, 0)
	check(true, "approve", &f.fin2, 0)
	check(true, "approve", &f.super, 1)
	if r := f.call(f.s.handleDeductionApprove, "POST", `{"approve":true,"note":"合同条款已核实"}`, &f.super, 0, dv(ded)); r.Code != 200 || !strings.Contains(r.Body, "notified") {
		t.Fatal(r.Body)
	}
	check(true, "approve", &f.super, 0)
}
