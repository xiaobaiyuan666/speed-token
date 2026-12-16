package report

import (
	"context"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 审查修正的回归测试。

func approvalsOf(t *testing.T, r resp, typ string) []map[string]any {
	t.Helper()
	var out []map[string]any
	list, _ := r.Body["items"].([]any)
	for _, x := range list {
		if m := x.(map[string]any); m["type"] == typ {
			out = append(out, m)
		}
	}
	return out
}

func insertPO(t *testing.T, f *fixture, createdBy any, status int16, prepay int64) int64 {
	t.Helper()
	id := ids.New()
	if _, err := f.d.DB.Exec(context.Background(), `INSERT INTO purchase_orders (id, po_no, supplier_id, status, payment_terms, prepay_total, valid_from, valid_to, created_by, submitted_at)
		VALUES ($1::bigint, 'PO-WF-'||$1::text, $2, $3, 1, $4, $5, $6, $7, $5)`, id, f.seller, status, prepay, f.now.Add(-2*time.Hour), f.now.AddDate(0, 3, 0), createdBy); err != nil {
		t.Fatal(err)
	}
	return id
}

func poEvent(t *testing.T, f *fixture, po int64, action string, actor int64, at time.Time) {
	t.Helper()
	if _, err := f.d.DB.Exec(context.Background(), `INSERT INTO po_events (id, po_id, action, actor_type, actor_id, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		ids.New(), po, action, enum.ActorStaff, actor, at); err != nil {
		t.Fatal(err)
	}
}

// 对公入账复核：行里的金额是经办人登记的到账金额（真正入账的数），与订单金额不一致时标红且不给一键通过。
func TestWorkbenchOfflineCreditAmount(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	fa := staffRow(t, f, "fa", enum.RoleFinance)
	fb := staffRow(t, f, "fb", enum.RoleFinance)
	for _, c := range []struct {
		no     string
		credit int64
	}{{"RC-WF-BAD", 100_000_000_000}, {"RC-WF-OK", 10_000_000_000}} {
		if _, err := f.d.DB.Exec(bg, `INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status, expired_at, confirm_submitted_at, confirmed_by, confirm_payload)
			VALUES ($1, $2, $3, 10000000000, $4, $5, $6, $7, $8, jsonb_build_object('amount_micros', $9::bigint, 'note', '多付了'))`,
			ids.New(), c.no, f.buyer, enum.ChannelOffline, enum.RechargePending, f.now.Add(48*time.Hour), f.now.Add(-time.Hour), fa, c.credit); err != nil {
			t.Fatal(err)
		}
	}
	r := call(t, f.h.adminApprovals, testfx.StaffCtx(bg, fb, enum.RoleFinance), "/x")
	rows := approvalsOf(t, r, "offline_recharge_review")
	if len(rows) != 2 {
		t.Fatalf("rows %s", r.Raw)
	}
	for _, row := range rows {
		// 行的落点带订单号，落地页直接打开这一笔的详情抽屉
		if row["target"] != "/admin/recharge-orders?tab=offline&sub=offline_review&id="+row["ref"].(string) {
			t.Fatalf("row target %v", row)
		}
		switch row["ref"] {
		case "RC-WF-BAD":
			if num(row["amount_micros"]) != 100_000_000_000 || row["quick"] != nil || !strings.Contains(row["warn"].(string), "不一致") ||
				!strings.Contains(row["detail"].(string), "¥100,000.00") || !strings.Contains(row["detail"].(string), "¥10,000.00") || !strings.Contains(row["detail"].(string), "多付了") {
				t.Fatalf("mismatch row %v", row)
			}
		case "RC-WF-OK":
			if num(row["amount_micros"]) != 10_000_000_000 || row["quick"] != "offline_recharge" || row["warn"] != nil {
				t.Fatalf("ok row %v", row)
			}
		}
	}
	// 待办汇总的金额也是要入账的数
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, fb, enum.RoleFinance), "/x")
	if it := todoTypes(r, "items")["offline_recharge_review"]; it == nil || num(it["amount_micros"]) != 110_000_000_000 {
		t.Fatalf("todo %s", r.Raw)
	}
}

// 系统设置复核不再进工作台（单管理员模式下保存即生效）；告警类风控事件只通知运营（每条一次），不进待办。
func TestWorkbenchNoSettingReviewAndAlertNotes(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	if _, err := p.Exec(bg, `INSERT INTO system_settings (key, value, description) VALUES ('wf_plain_setting', 'false', 't') ON CONFLICT (key) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(bg, `INSERT INTO setting_change_requests (id, key, old_value, new_value, reason, requested_by) VALUES ($1, 'wf_plain_setting', 'false', 'true', '测试', $2)`,
		ids.New(), ops); err != nil {
		t.Fatal(err)
	}
	r := call(t, f.h.adminApprovals, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/x")
	if rows := approvalsOf(t, r, "setting_reviews"); len(rows) != 0 {
		t.Fatalf("setting reviews should not be in workbench %s", r.Raw)
	}
	// 告警类：买家超支告警推给运营与超管（财务不推）；条件恢复类（探针预算）与财务待办类（疑似重复退回）不推
	alert, probe, dbl := ids.New(), ids.New(), ids.New()
	for _, x := range []struct {
		id   int64
		rule string
	}{{alert, "buyer_overspend"}, {probe, "probe_budget_exceeded"}, {dbl, "recharge_double_return"}} {
		if _, err := p.Exec(bg, `INSERT INTO risk_events (id, rule_code, subject_type, subject_id, evidence, action, status, created_at)
			VALUES ($1, $2, 1, $3, '{}', 2, 1, $4)`, x.id, x.rule, f.seller, f.now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	n := &staffNotifier{h: f.h}
	notes, err := n.alertNotes(bg, []staffMember{{id: ops, role: enum.RoleOperator}, {id: sup, role: enum.RoleSuper}, {id: fin, role: enum.RoleFinance}}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("alert notes %+v", notes)
	}
	for _, x := range notes {
		// 管理端减负：同规则同小时合并（去重键 alert:规则码:小时）；只有 1 条时直接打开这条事件；标题是中文规则名
		if x.kind != "alert" || x.staff == fin || x.dedupe != "alert:buyer_overspend:"+f.now.Add(-time.Hour).UTC().Format("2006010215") ||
			x.target != "/admin/risk?tab=events&id="+ids.Format(ids.RiskEvent, alert) || x.title != "风控告警：买家欠款超过提醒线" {
			t.Fatalf("alert note %+v", x)
		}
	}
	// 风控待办不算告警类
	r = call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, ops, enum.RoleOperator), "/x")
	if it := todoTypes(r, "items")["risk_events"]; it != nil && num(it["count"]) != 0 {
		t.Fatalf("alerts should not count as risk todo %s", r.Raw)
	}
}

// 平台采购的复核 / 审批步骤（采购单复核与审批、付款登记复核、追加预付审批、售价复核、扣款超管审批、供应商入驻复核）
// 在单管理员模式下发起即生效，员工待办与「我的审批」里不再有这几类；扣款「待确认」（系统转人工的例外）照常计入。
func TestWorkbenchPOStepsRemoved(t *testing.T) {
	f := setup(t)
	dbtest.SingleAdmin(t, f.d.DB, true)
	bg := context.Background()
	p := f.d.DB
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	a := insertPO(t, f, ops, enum.POApproving, 1_000_000)
	if _, err := p.Exec(bg, `INSERT INTO po_payments (id, po_id, batch_no, kind, amount, status, requested_by) VALUES ($1, $2, 9, 1, 1000000, $3, $4)`,
		ids.New(), insertPO(t, f, ops, enum.POActive, 1_000_000), enum.POPayPlanned, ops); err != nil {
		t.Fatal(err)
	}
	for _, st := range []int16{enum.PODedPendingSuper, enum.PODedPendingReview} {
		d := ids.New()
		if _, err := p.Exec(bg, `INSERT INTO po_deductions (id, deduction_no, po_id, supplier_id, rule, period_from, period_to, calc_amount, amount, reason, status)
			VALUES ($1::bigint, 'DD-WF-'||$1::text, $2, $3, 4, $4::timestamptz - interval '1 day', $4, 1000000, 1000000, '测试', $5)`, d, a, f.seller, f.now, st); err != nil {
			t.Fatal(err)
		}
	}
	r := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, sup, enum.RoleSuper), "/x")
	items, waiting := todoTypes(r, "items"), todoTypes(r, "waiting")
	for _, k := range []string{"po_review", "po_approve", "po_payments_review", "po_top_ups", "po_sale_prices", "po_deductions_approve", "supplier_apps_review", "po_grade_review"} {
		if items[k] != nil || waiting[k] != nil {
			t.Fatalf("%s must be gone %s", k, r.Raw)
		}
	}
	if it := items["po_deductions_review"]; it == nil || num(it["count"]) != 1 {
		t.Fatalf("deduction exceptions still count %s", r.Raw)
	}
}

// 「你发起的单被复核」：采购单被退回、追加预付被驳回也通知。
func TestStaffNotifyReturnedAndTopUp(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	n := &staffNotifier{h: f.h}
	// 系统起草、ops 提交，财务退回
	po := insertPO(t, f, nil, enum.PODraft, 1_000_000)
	poEvent(t, f, po, "submitted", ops, f.now.Add(-2*time.Hour))
	poEvent(t, f, po, "returned", fin, f.now.Add(-time.Hour))
	// ops 申请的追加预付被驳回
	po2 := insertPO(t, f, ops, enum.POActive, 1_000_000)
	if _, err := p.Exec(bg, `INSERT INTO po_payments (id, po_id, batch_no, kind, amount, status, requested_by, fail_reason) VALUES ($1, $2, 9, 1, 1000000, $3, $4, '不需要')`,
		ids.New(), po2, enum.POPayCanceled, ops); err != nil {
		t.Fatal(err)
	}
	poEvent(t, f, po2, "top_up_rejected", fin, f.now)
	notes, err := n.reviewedNotes(bg, f.now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, x := range notes {
		if x.staff == ops {
			got[x.title] = true
			// 采购单的通知直接打开这一张的详情页；说明沿用默认
			if x.title == "你发起的采购单被退回草稿" && (x.target != "/admin/procurement/orders/"+ids.Format(ids.PurchaseOrder, po) || x.body != "第二人已处理，点开查看结论") {
				t.Fatalf("po note %+v", x)
			}
		}
	}
	if !got["你发起的采购单被退回草稿"] || !got["你发起的追加预付被驳回"] {
		t.Fatalf("notes %v", got)
	}
}

// 卖家统一待办带回 pause_max_days（我的挂牌「满 N 天自动下架」按它显示）。
func TestSellerTodosPauseMaxDays(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	if r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/x"); num(r.Body["pause_max_days"]) != 30 {
		t.Fatalf("default %s", r.Raw)
	}
	if _, err := f.d.DB.Exec(bg, `INSERT INTO system_settings (key, value, description) VALUES ('pause_max_days', '14', 't')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatal(err)
	}
	f.d.Settings.Invalidate()
	if r := call(t, f.h.sellerTodosAPI, testfx.UserCtx(bg, f.seller), "/x"); num(r.Body["pause_max_days"]) != 14 {
		t.Fatalf("14 %s", r.Raw)
	}
}

// 「我的审批」行落点带 id：已有参数用 &，没有用 ?，编号为空不加。
func TestWithID(t *testing.T) {
	for _, c := range []struct{ in, id, want string }{
		{"/admin/suppliers?tab=review", "sap_1", "/admin/suppliers?tab=review&id=sap_1"},
		{"/admin/disputes", "dsp_2", "/admin/disputes?id=dsp_2"},
		{"/admin/suppliers?tab=review", "", "/admin/suppliers?tab=review"},
	} {
		if got := withID(c.in, c.id); got != c.want {
			t.Fatalf("withID(%q, %q) = %q", c.in, c.id, got)
		}
	}
}

// 多人模式下「待我处理」和「等别人」按经办记录互斥，累计预付超过审批线只进超管队列。
func TestWorkbenchProcurementQueues(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	dbtest.SingleAdmin(t, f.d.DB, false)
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	a := insertPO(t, f, ops, enum.POApproving, 1_000_000)
	poEvent(t, f, a, "updated", sup, f.now)
	b := insertPO(t, f, ops, enum.POApproving, 1_000_000)
	if _, err := f.d.DB.Exec(bg, `UPDATE purchase_orders SET reviewed_by=$2, needs_super=true WHERE id=$1`, b, fin); err != nil {
		t.Fatal(err)
	}
	c := insertPO(t, f, ops, enum.POActive, 50_000_000_000)
	if _, err := f.d.DB.Exec(bg, `INSERT INTO po_payments (id, po_id, batch_no, kind, amount, status, requested_by) VALUES ($1, $2, 9, 1, 1000000, $3, $4)`, ids.New(), c, enum.POPayPlanned, ops); err != nil {
		t.Fatal(err)
	}
	fc := testfx.StaffCtx(bg, fin, enum.RoleFinance)
	sc := testfx.StaffCtx(bg, sup, enum.RoleSuper)
	r := call(t, f.h.adminTodosOnly, fc, "/x")
	items, waiting := todoTypes(r, "items"), todoTypes(r, "waiting")
	if num(items["po_review"]["count"]) != 1 || num(items["po_top_ups"]["count"]) != 0 || num(items["po_approve"]["count"]) != 0 || waiting["po_approve"]["target"] != "/admin/procurement?tab=orders&status=approving" {
		t.Fatalf("finance queues %s", r.Raw)
	}
	r = call(t, f.h.adminTodosOnly, sc, "/x")
	items, waiting = todoTypes(r, "items"), todoTypes(r, "waiting")
	if num(items["po_review"]["count"]) != 0 || num(waiting["po_review"]["count"]) != 1 || num(items["po_top_ups"]["count"]) != 1 || num(items["po_approve"]["count"]) != 1 {
		t.Fatalf("super queues %s", r.Raw)
	}
	r = call(t, f.h.adminApprovals, sc, "/x")
	rows := approvalsOf(t, r, "po_approve")
	if len(rows) != 1 || rows[0]["target"] != "/admin/procurement/orders/"+ids.Format(ids.PurchaseOrder, b)+"?from=approve" || len(approvalsOf(t, r, "po_review")) != 0 || len(approvalsOf(t, r, "po_top_ups")) != 1 {
		t.Fatalf("approvals %s", r.Raw)
	}
}
