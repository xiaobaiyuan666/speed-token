package procurement

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/ids"
)

// 采购发起人关联拦截。发起运营人员绑定的手机号与供应商注册手机号相同 → 提交后强制超管审批、related_hit 带命中说明；
// 与供应商同组的财务不能复核；超管审批意见必填；解除绑定后重新提交不再命中。
func TestPORelatedStaffBlock(t *testing.T) {
	f := newFx(t)
	for _, s := range []staff{f.ops, f.ops2, f.fin, f.fin2, f.super} {
		f.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES ($1, $2, 'x', $3) ON CONFLICT (id) DO NOTHING`, s.ID, "st"+ids.Encode(s.ID), s.Role)
	}
	// 供应商的手机号信号（HMAC 值在测试里直接写同一个串）；运营 ops 绑定了同一个手机号
	f.exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 8, 'phone-supplier')`, ids.New(), f.supplier)
	f.exec(`INSERT INTO staff_identities (staff_id, phone_hash, phone_tail, updated_by) VALUES ($1, 'phone-supplier', '0001', $2)`, f.ops.ID, f.super.ID)

	r := f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil)
	id := idOf(t, r)
	r = f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"needs_super":true`) || !strings.Contains(r.Body, `"related_hit"`) || !strings.Contains(r.Body, `"via":["phone"]`) {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'related_hit'`, id); n != 1 {
		t.Fatalf("related_hit event %d", n)
	}
	// 财务 fin 绑定的本人账号就是供应商 → 回避
	f.exec(`INSERT INTO staff_identities (staff_id, linked_user_id, updated_by) VALUES ($1, $2, $3)`, f.fin.ID, f.supplier, f.super.ID)
	if r := f.call(f.s.handleReview, "POST", `{"approve":true,"note":"ok"}`, &f.fin, 0, pv(id)); r.Code != 403 || !strings.Contains(r.Body, "关联") {
		t.Fatalf("related reviewer: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleReview, "POST", `{"approve":true,"note":"ok"}`, &f.fin2, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approving"`) {
		t.Fatalf("review by fin2: %d %s", r.Code, r.Body)
	}
	// 超管审批意见必填
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true}`, &f.super, 0, pv(id)); r.Code != 400 || !strings.Contains(r.Body, "审批意见必填") {
		t.Fatalf("approve without note: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleApprove, "POST", `{"approve":true,"note":"该供应商价格最低，已核实与运营无利益往来"}`, &f.super, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"supplier_confirming"`) {
		t.Fatalf("approve: %d %s", r.Code, r.Body)
	}

	// 另一张单：ops2 发起、没有绑定 → 不命中；ops 解除绑定后重新起草提交也不命中
	f.exec(`DELETE FROM staff_identities`)
	f.exec(`UPDATE purchase_orders SET status = 11, canceled_at = now() WHERE id = $1`, id)
	f.exec(`UPDATE purchase_order_items SET live = false, reserve_active = false WHERE po_id = $1`, id) // 让出资产 × 模型（测试里直接置为已取消）
	r = f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil)
	id2 := idOf(t, r)
	r = f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id2))
	if r.Code != 200 || strings.Contains(r.Body, `"related_hit"`) || !strings.Contains(r.Body, `"needs_super":false`) {
		t.Fatalf("submit after unbind: %d %s", r.Code, r.Body)
	}
}

func (f *fx) insertStaffRows() {
	for _, s := range []staff{f.ops, f.ops2, f.fin, f.fin2, f.super} {
		f.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES ($1, $2, 'x', $3) ON CONFLICT (id) DO NOTHING`, s.ID, "st"+ids.Encode(s.ID), s.Role)
	}
}

// 提交时还没有关联、提交后超管才给起草运营绑定了与供应商相同的手机号——财务复核时按实时数据重新判断起草人，
// 补写 related_hit、改为须超管审批（不直接发给供应商），超管审批意见必填。
func TestPORelatedAfterSubmit(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	f.exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 8, 'phone-supplier')`, ids.New(), f.supplier)
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"needs_super":false`) || strings.Contains(r.Body, `"related_hit"`) {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	f.exec(`INSERT INTO staff_identities (staff_id, phone_hash, phone_tail, updated_by) VALUES ($1, 'phone-supplier', '0001', $2)`, f.ops.ID, f.super.ID)
	r = f.call(f.s.handleReview, "POST", `{"approve":true,"note":"ok"}`, &f.fin, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approving"`) || !strings.Contains(r.Body, `"needs_super":true`) {
		t.Fatalf("review should escalate: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'related_hit' AND note LIKE '财务复核时发现%'`, id); n != 1 {
		t.Fatalf("related_hit event %d", n)
	}
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true}`, &f.super, 0, pv(id)); r.Code != 400 || !strings.Contains(r.Body, "审批意见必填") {
		t.Fatalf("approve without note: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleApprove, "POST", `{"approve":true,"note":"已核实价格与市场一致"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("approve: %d %s", r.Code, r.Body)
	}
}

// 追加预付的关联拦截——申请人与供应商同组时财务不能批、须超管且意见必填；审批人自己与供应商同组须回避。
func TestPOTopUpRelated(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	id, _, _ := f.livePO()
	f.exec(`INSERT INTO identity_signals (id, user_id, kind, value_hash) VALUES ($1, $2, 8, 'phone-supplier')`, ids.New(), f.supplier)
	f.exec(`INSERT INTO staff_identities (staff_id, phone_hash, phone_tail, updated_by) VALUES ($1, 'phone-supplier', '0001', $2)`, f.ops2.ID, f.super.ID)
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":100000000,"reason":"加量"}`, &f.ops2, 0, pv(id)); r.Code != 200 {
		t.Fatalf("top-up: %d %s", r.Code, r.Body)
	}
	tb := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND requested_by IS NOT NULL`, id)
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":true}`, &f.fin, 0, ppv(tb)); r.Code != 403 || !strings.Contains(r.Body, "超管") {
		t.Fatalf("finance approve related top-up: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":true}`, &f.super, 0, ppv(tb)); r.Code != 400 || !strings.Contains(r.Body, "审批意见必填") {
		t.Fatalf("super without note: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM purchase_orders WHERE id = $1 AND related_hit IS NOT NULL`, id); n != 0 {
		t.Fatal("rolled back request should not persist related_hit")
	}
	// 超管自己绑定了供应商本人账号 → 回避
	f.exec(`INSERT INTO staff_identities (staff_id, linked_user_id, updated_by) VALUES ($1, $2, $1)`, f.super.ID, f.supplier)
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":true,"note":"量确实不够用"}`, &f.super, 0, ppv(tb)); r.Code != 403 || !strings.Contains(r.Body, "回避") {
		t.Fatalf("related super: %d %s", r.Code, r.Body)
	}
	f.exec(`DELETE FROM staff_identities WHERE staff_id = $1`, f.super.ID)
	if r := f.call(f.s.handleTopUpApprove, "POST", `{"approve":true,"note":"量确实不够用，已核实"}`, &f.super, 0, ppv(tb)); r.Code != 200 {
		t.Fatalf("super approve: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM purchase_orders WHERE id = $1 AND related_hit IS NOT NULL`, id); n != 1 {
		t.Fatal("related_hit not recorded on top-up")
	}
}
