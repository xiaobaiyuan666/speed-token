package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 平台采购内置自动化：单管理员模式下发起即生效、例外仍进人工、存量中间状态一次性处理。

func (f *fx) singleAdmin(on bool) { dbtest.SingleAdmin(f.t, f.pool, on) }

func (f *fx) oneStepAudits(rule string) int64 {
	return f.scalar(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND after->>'rule' = $1`, rule)
}

// 提交即发给供应商（复核人记提交人、审计 approval.one_step）；有售价下限豁免的提交说明至少 5 个字、写进时间线；
// 审批中心不再有采购单复核计数。
func TestD84SubmitSendsToSupplier(t *testing.T) {
	f := newFx(t)
	f.singleAdmin(true)
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"supplier_confirming"`) {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	p := f.po(id)
	if p.ReviewedBy == nil || *p.ReviewedBy != f.ops.ID || p.ApprovedBy != nil || p.ConfirmDeadline == nil || p.PayoutAccountID == nil {
		t.Fatalf("po %+v", p)
	}
	if f.oneStepAudits("purchase_order.review") != 1 || f.msgs("收到平台采购单，待你确认") != 1 {
		t.Fatal("one-step audit / supplier notice missing")
	}
	if r := f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id)); r.Code != 409 {
		t.Fatalf("no review step left: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleTodo, "GET", "", &f.fin, 0, nil); r.Code != 200 || strings.Contains(r.Body, `"po_review"`) || strings.Contains(r.Body, `"po_approve"`) {
		t.Fatalf("todo: %s", r.Body)
	}

	// 售价下限豁免：没写说明 → 400，整笔不生效；写明理由 → 发出，审批人也记提交人
	body := strings.Replace(poBody(f.supplier, f.open, ""), `"exclusive":false`, `"exclusive":false,"sale_floor_override":true`, 1)
	// 同一来源挂牌不能同时在两张生效单上：把第一张单（连同它的采购行 live 标记）作废后再发起
	f.exec(`UPDATE purchase_orders SET status = $2 WHERE id = $1`, id, enum.POCanceled)
	f.exec(`UPDATE purchase_order_items SET live = false WHERE po_id = $1`, id)
	id2 := idOf(t, f.call(f.s.handleCreate, "POST", body, &f.ops, 0, nil))
	if r := f.call(f.s.handleSubmit, "POST", `{"note":"好"}`, &f.ops, 0, pv(id2)); r.Code != 400 || !strings.Contains(r.Body, "豁免") {
		t.Fatalf("override without note: %d %s", r.Code, r.Body)
	}
	if f.po(id2).Status != enum.PODraft {
		t.Fatal("rejected submit must stay draft")
	}
	if r := f.call(f.s.handleSubmit, "POST", `{"note":"合同约定可低于开放挂牌价"}`, &f.ops, 0, pv(id2)); r.Code != 200 || !strings.Contains(r.Body, `"status":"supplier_confirming"`) {
		t.Fatalf("override with note: %d %s", r.Code, r.Body)
	}
	if p := f.po(id2); p.ApprovedBy == nil || !p.NeedsSuper || f.oneStepAudits("purchase_order.approve") != 1 ||
		f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'override_note'`, id2) != 1 {
		t.Fatalf("override one-step %+v", p)
	}
	// 供应商看不到提交说明
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id2)); r.Code != 200 || strings.Contains(r.Body, "合同约定可低于") {
		t.Fatalf("seller view leaks note: %s", r.Body)
	}
}

// 付款登记超过复核门槛也登记即生效；追加预付发起即转待付款（预付总额增加）；人工发起的扣款发起即通知供应商（超门槛的审批人也记发起人）。
func TestD84PaymentTopUpDeductionOneStep(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO() // 多人模式下走完复核，上线
	f.singleAdmin(true)
	f.setting("po_payment_review_threshold", "100000000") // 100 元
	pay2 := f.batch(id, enum.POPayPrepay, 2)
	f.exec(`UPDATE po_payments SET status = $2, due_at = now() WHERE id = $1`, pay2, enum.POPayDue)
	r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK2","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(pay2))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"done"`) {
		t.Fatalf("register over threshold: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.PrepayBalance != 1_000_000_000 || f.oneStepAudits("po_payment.review") != 1 {
		t.Fatalf("payment applied %+v", p)
	}

	before := f.po(id).PrepayTotal
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":200000000,"reason":"用量上涨"}`, &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("top-up: %d %s", r.Code, r.Body)
	}
	tb := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND requested_by IS NOT NULL`, id)
	x, _ := GetPayment(f.ctx, f.pool, tb, false)
	if x.Status != enum.POPayDue || x.ApprovedBy == nil || *x.ApprovedBy != f.ops.ID || f.po(id).PrepayTotal != before+200_000_000 ||
		f.oneStepAudits("po_payment.top_up_approve") != 1 {
		t.Fatalf("top-up one step %+v total %d", x, f.po(id).PrepayTotal)
	}
	// 超过上限的追加：发起时硬校验拦下，什么都不写
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":900000000000,"reason":"超额"}`, &f.ops, 0, pv(id)); r.Code != 409 || !strings.Contains(r.Body, "上限") {
		t.Fatalf("over cap: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_payments WHERE po_id = $1 AND requested_by IS NOT NULL`, id); n != 1 {
		t.Fatalf("rejected top-up left a row: %d", n)
	}

	f.setting("po_deduction_super_threshold", "5000000") // 5 元
	now := f.clk.Now()
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`,
		ts(now.Add(-time.Hour)), ts(now))
	r = f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"notified"`) {
		t.Fatalf("deduction one step: %d %s", r.Code, r.Body)
	}
	d := f.ded(dedID(t, r))
	if d.ReviewedBy == nil || d.ApprovedBy == nil || d.AppealDeadline == nil || f.msgs("平台采购质量扣款通知") != 1 || f.oneStepAudits("po_deduction.review") != 1 {
		t.Fatalf("deduction %+v", d)
	}
	f.invariantsOK()
}

// 自营售价：不符合自动通过条件的，发起时返回原因（不写入）；勾选「已知悉」（confirm）后发起即生效。
func TestD84SalePriceConfirm(t *testing.T) {
	f := newFx(t)
	id, it, _ := f.livePO()
	f.singleAdmin(true)
	ip := map[string]string{"id": ids.Format(ids.PurchaseOrder, id), "item_id": ids.Format(ids.POItem, it.ID)}
	body := `{"price_in_micros_per_m":2200000,"price_out_micros_per_m":8800000,"price_cache_read_micros_per_m":550000,"price_cache_write_micros_per_m":2200000,"floor_override":true,"reason":"合同约定"%s}`
	r := f.call(f.s.handleSalePriceRequest, "POST", fmt.Sprintf(body, ""), &f.ops, 0, ip)
	if r.Code != 409 || !strings.Contains(r.Body, "豁免售价下限") || !strings.Contains(r.Body, "已知悉") {
		t.Fatalf("needs confirm: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM po_sale_price_requests`); n != 0 {
		t.Fatalf("unconfirmed request written: %d", n)
	}
	r = f.call(f.s.handleSalePriceRequest, "POST", fmt.Sprintf(body, `,"confirm":true`), &f.ops, 0, ip)
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) || f.oneStepAudits("po_sale_price.review") != 1 {
		t.Fatalf("confirmed: %d %s", r.Code, r.Body)
	}
	if f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'sale_price_approved' AND note LIKE '%已知悉%'`, id) != 1 {
		t.Fatal("reason not in timeline")
	}
}

// 供应商申请初审通过即通过（写档案、系统起草采购单），不再进待复核。
func TestD84SupplierInitialApproves(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	f.singleAdmin(true)
	lic := f.fileOf(f.supplier, enum.FileSupplierQual, "营业执照.pdf")
	app := extID(t, f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil), ids.SupplierApp)
	f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(lic, ""), nil, f.supplier, av(app))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("submit %d %s", r.Code, r.Body)
	}
	r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"pass","note":"资质齐全"}`, &f.ops, 0, av(app))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) || !strings.Contains(r.Body, `"profile_version":1`) {
		t.Fatalf("initial = approve: %d %s", r.Code, r.Body)
	}
	if f.oneStepAudits("supplier_application.review") != 1 ||
		f.scalar(`SELECT count(*) FROM purchase_orders WHERE supplier_app_id = $1 AND created_by IS NULL`, app) != 1 {
		t.Fatal("one-step audit / system draft missing")
	}
	if r := f.call(f.s.handleTodo, "GET", "", &f.ops, 0, nil); strings.Contains(r.Body, "supplier_apps_review") {
		t.Fatalf("todo: %s", r.Body)
	}
}

// 掉包扣款：灰区经人工不予放行的（已有人判断过）起草即通知供应商；身份组失败的留「待财务复核」确认一次（见 TestPOSubstitutionAuto）。
func TestD84GraySubstitutionNotifies(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 200 元
	f.clk.Advance(time.Minute)
	f.exec(`INSERT INTO verification_reports (id, listing_id, trigger, items, verdict, state, started_at, finished_at, decision, decision_note, decided_by, decided_at)
		VALUES ($1, $2, 2, '{"groups":{"identity":{"status":"gray"}}}', 3, 3, $3, $3, $4, '人工判定不予放行', 201, $3)`,
		ids.New(), f.open, f.clk.Now(), enum.ApprovalRejected)
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.DeductionsAuto != 1 {
		t.Fatalf("gray auto %+v %v", res, err)
	}
	d := f.ded(f.scalar(`SELECT id FROM po_deductions WHERE po_id = $1`, id))
	if d.Status != enum.PODedNotified || d.AppealDeadline == nil || d.Amount != 200_000_000 || f.msgs("平台采购质量扣款通知") != 1 {
		t.Fatalf("gray rejected must notify directly: %+v", d)
	}
	f.invariantsOK()
}

// 不按对账单付款的采购单终止 / 结清后还有应付：系统按应付余额建应付结清批次（有未裁定的申辩时不建）；付清后关单。
func TestD84AutoPayableSettle(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000)
	f.consume(id, it.ID, lid, 50_000_000, 12_500_000)
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"双方协商终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate: %d %s", r.Code, r.Body)
	}
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 在途调用：应付 200 元
	if p := f.po(id); p.Status != enum.POTerminated || p.PayableBalance != 200_000_000 {
		t.Fatalf("payable %+v", p)
	}
	f.monitor()
	ps := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3 AND amount = 200000000`, id, enum.POPayPayableSettle, enum.POPayDue)
	if ps == 0 || f.autoCount(rulePayableSettle.Name) != 1 {
		t.Fatal("payable settlement not created")
	}
	f.monitor()
	if n := f.scalar(`SELECT count(*) FROM po_payments WHERE po_id = $1 AND kind = $2`, id, enum.POPayPayableSettle); n != 1 {
		t.Fatalf("duplicated %d", n)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK9","paid_on":"2026-11-20"}`, &f.fin, 0, ppv(ps)); r.Code != 200 {
		t.Fatalf("register: %d %s", r.Code, r.Body)
	}
	f.monitor()
	if p := f.po(id); p.Status != enum.POClosed {
		t.Fatalf("not closed %+v", p)
	}
	f.invariantsOK()
}

// 已确认、等供应商开票的采购对账单：确认满 3 天起每 3 天提醒一次；确认超过 30 天还没开票才进员工待办。
func TestD84StatementInvoiceReminder(t *testing.T) {
	f := newFx(t)
	sid, _ := f.postpayConfirmed()
	const title = "平台采购对账单待开票"
	f.monitor()
	if f.msgs(title) != 0 {
		t.Fatal("reminded too early")
	}
	f.clk.Advance(3*24*time.Hour + time.Minute)
	f.monitor()
	f.monitor()
	if f.msgs(title) != 1 {
		t.Fatalf("first reminder %d", f.msgs(title))
	}
	f.clk.Advance(3*24*time.Hour + time.Minute)
	f.monitor()
	if f.msgs(title) != 2 {
		t.Fatalf("second reminder %d", f.msgs(title))
	}
	if r := f.call(f.s.handleTodo, "GET", "", &f.fin, 0, nil); !strings.Contains(r.Body, `"statements_to_invoice":0`) {
		t.Fatalf("not yet a staff todo: %s", r.Body)
	}
	f.clk.Advance(30 * 24 * time.Hour)
	if r := f.call(f.s.handleTodo, "GET", "", &f.fin, 0, nil); !strings.Contains(r.Body, `"statements_to_invoice":1`) {
		t.Fatalf("staff todo after 30 days: %s", r.Body)
	}
	if x, _ := GetStatement(f.ctx, f.pool, sid, false); x.Status != enum.POStmtConfirmed {
		t.Fatalf("statement %+v", x)
	}
}

// 提交即发出，所以系统预检的黄 / 红项改在提交时列出来：不勾选「已知悉」（confirm）提交不出去、草稿原样不动；
// 勾选后发出，把已确认的项写进时间线。多人模式仍由复核人看预检，提交不受这条限制。
func TestD84SubmitRequiresPrecheckAck(t *testing.T) {
	f := newFx(t)
	f.singleAdmin(true)
	// 采购价高于官方参考价（ref_in 每百万 2 元 → 采购 2.5 元）→ 预检黄项
	body := strings.Replace(poBody(f.supplier, f.open, ""), `"cost_in_micros_per_m":1000000,"cost_out_micros_per_m":4000000`,
		`"cost_in_micros_per_m":2500000,"cost_out_micros_per_m":8000000`, 1)
	body = strings.Replace(body, `"sale_in_micros_per_m":2000000,"sale_out_micros_per_m":8000000`,
		`"sale_in_micros_per_m":2800000,"sale_out_micros_per_m":8000000`, 1)
	id := idOf(t, f.call(f.s.handleCreate, "POST", body, &f.ops, 0, nil))
	r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	if r.Code != 409 || !strings.Contains(r.Body, "系统预检") || !strings.Contains(r.Body, "参考价") {
		t.Fatalf("submit without ack: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.Status != enum.PODraft || p.SubmittedAt != nil {
		t.Fatalf("rejected submit must leave the draft untouched: %+v", p)
	}
	// 手动核实过的相同内容（precheck 接口自己给出的黄项），勾选后提交
	if r := f.call(f.s.handlePrecheck, "GET", "", &f.ops, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"status":"warn"`) {
		t.Fatalf("precheck: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleSubmit, "POST", `{"note":"供应商报价单已核对","confirm":true}`, &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"supplier_confirming"`) {
		t.Fatalf("submit with ack: %d %s", r.Code, r.Body)
	}
	if f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'precheck_acked'`, id) != 1 {
		t.Fatal("acknowledged items not in the timeline")
	}
	if r := f.call(f.s.handleSellerGet, "GET", "", nil, f.supplier, pv(id)); strings.Contains(r.Body, "precheck_acked") || strings.Contains(r.Body, "参考价") {
		t.Fatalf("seller must not see the internal precheck ack: %s", r.Body)
	}
}

// 多人模式下提交仍只是提交（进待复核），不要求勾选预检黄项；监控任务也不替人推进待复核的单。
func TestD84MultiAdminKeepsTwoSteps(t *testing.T) {
	f := newFx(t)
	f.singleAdmin(false)
	body := strings.Replace(poBody(f.supplier, f.open, ""), `"cost_in_micros_per_m":1000000,"cost_out_micros_per_m":4000000`,
		`"cost_in_micros_per_m":2500000,"cost_out_micros_per_m":8000000`, 1)
	body = strings.Replace(body, `"sale_in_micros_per_m":2000000,"sale_out_micros_per_m":8000000`,
		`"sale_in_micros_per_m":2800000,"sale_out_micros_per_m":8000000`, 1)
	id := idOf(t, f.call(f.s.handleCreate, "POST", body, &f.ops, 0, nil))
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"status":"approving"`) {
		t.Fatalf("multi-step submit: %d %s", r.Code, r.Body)
	}
	res, err := f.s.RunMonitor(f.ctx)
	if err != nil || f.po(id).Status != enum.POApproving {
		t.Fatalf("multi admin must keep the review step: %+v %v", res, err)
	}
}

// 标了「建议发起终止」的单子到期时：剩余预付一律退还、不按 POForfeit 作废（平台已付出去的钱要收回来），
// 没有标的照旧按合同作废。
func TestD84TerminateSuggestedExpiryRefunds(t *testing.T) {
	for _, suggested := range []bool{true, false} {
		t.Run(map[bool]string{true: "suggested", false: "normal"}[suggested], func(t *testing.T) {
			f := newFx(t)
			id, _, _ := f.livePO()
			bal := f.po(id).PrepayBalance
			if bal <= 0 {
				t.Fatalf("fixture prepay balance %d", bal)
			}
			f.exec(`UPDATE purchase_orders SET unused_policy = $2 WHERE id = $1`, id, enum.POForfeit)
			if suggested {
				f.exec(`UPDATE purchase_orders SET terminate_suggested_at = $2 WHERE id = $1`, id, f.clk.Now())
			}
			p := f.po(id)
			f.clk.Set(p.ValidTo.Add(time.Minute))
			f.monitor()
			p = f.po(id)
			refund := f.scalar(`SELECT COALESCE(sum(amount), 0)::bigint FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`,
				id, enum.POPayRefund, enum.POPayDue)
			if suggested {
				if p.Forfeited != 0 || p.PrepayBalance != bal || refund != floorFen(bal) ||
					f.scalar(`SELECT count(*) FROM po_ledger WHERE po_id = $1 AND kind = $2`, id, enum.POLedForfeit) != 0 {
					t.Fatalf("terminate-suggested expiry must refund %+v refund %d", p, refund)
				}
			} else if p.Forfeited != bal || p.PrepayBalance != 0 || refund != 0 {
				t.Fatalf("plain forfeit policy must still forfeit %+v refund %d", p, refund)
			}
			f.invariantsOK()
		})
	}
}
