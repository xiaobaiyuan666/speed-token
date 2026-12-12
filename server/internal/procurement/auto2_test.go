package procurement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 可用率扣款自动起草、生效与提醒，售价自动通过、审批预检、入驻核对清单与联系人直接生效。

func (f *fx) autoCount(rule string) int64 {
	return f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = $1 AND outcome = 1`, rule)
}

func (f *fx) systemAudit(rule string) int64 {
	return f.scalar(`SELECT count(*) FROM audit_logs WHERE actor_type = $1 AND auto_rule = $2 AND auto_rule_version >= 1 AND auto_basis IS NOT NULL`,
		enum.ActorSystem, rule)
}

// probes 在平台采购挂牌上按 5 分钟一次写 n 次探活，每 failEvery 次失败一次（0 = 全成功）。
func (f *fx) probes(lid int64, from time.Time, n, failEvery int) {
	f.exec(`INSERT INTO verification_probe_calls (id, call_id, listing_id, seller_id, purpose, check_code, success, created_at)
		SELECT $5::bigint * 100000 + g, 'probe-' || $5::bigint || '-' || g, $1, $2, 3, 'L', ($4 = 0 OR g % $4 <> 0), $3::timestamptz + g * interval '5 minutes'
		FROM generate_series(0, $6 - 1) g`, lid, f.platform, from, failEvery, ids.New()%1_000_000_000, n)
}

// 考核期（北京自然月）结束 2 小时后按探活与网关算可用率；买家侧 4xx 不算失败、平台故障时段剔除；
// 低于目标起草待财务复核扣款单（系统、auto、证据带明细）；重复跑不重复起草；样本不足、开关关着不起草。
func TestPOAvailabilityAutoDraft(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 200 元采购成本
	p := f.po(id)
	live := p.GoingLiveAt.Truncate(5 * time.Minute).Add(5 * time.Minute)
	monthEnd := bj(2026, 12, 1, 0)
	slots := int(monthEnd.Sub(live) / (5 * time.Minute))
	f.probes(lid, live, slots, 20) // 95% 成功
	// 买家自己的 400、断开不算；上游 500 算失败（与探活同一格）
	for i, st := range []int{400, 404, 500} {
		f.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, usage_source, call_type, billing_state, status_code,
			request_time, source) VALUES ($1, $2, $3, $4, $5, 'deepseek-chat', 1, 1, 2, $6, $7, 1)`, ids.New(), ids.NewRequestID(), f.supplier, f.platform, lid, st,
			live.Add(time.Duration(i+1)*time.Hour+time.Second))
	}
	// 平台自身故障：出站名单未同步拦截一次（这一格及其后 5 分钟剔除）
	f.exec(`INSERT INTO egress_denied_logs (id, host, reason, listing_id, created_at) VALUES ($1, 'relay.example.com', 'host_not_allowed', $2, $3)`,
		ids.New(), lid, live.Add(10*time.Hour+time.Minute))

	// 考核期还没结束满 2 小时：不算
	f.clk.Set(monthEnd.Add(time.Hour))
	if n, err := f.s.RunAvailability(f.ctx); err != nil || n != 0 || f.scalar(`SELECT count(*) FROM po_availability_checks`) != 0 {
		t.Fatalf("too early: %d %v", n, err)
	}
	f.clk.Set(monthEnd.Add(3 * time.Hour))
	n, err := f.s.RunAvailability(f.ctx)
	if err != nil || n != 1 {
		t.Fatalf("run: %d %v", n, err)
	}
	var outcome int16
	var measured, excluded, observed, expected int64
	if err := f.pool.QueryRow(f.ctx, `SELECT outcome, measured_ppm, excluded_slots, observed_slots, expected_slots FROM po_availability_checks WHERE po_id = $1`, id).
		Scan(&outcome, &measured, &excluded, &observed, &expected); err != nil {
		t.Fatal(err)
	}
	if outcome != availDrafted || excluded < 1 || observed < expected*8/10 || measured >= 990_000 || measured < 940_000 {
		t.Fatalf("check outcome=%d measured=%d excluded=%d observed=%d expected=%d", outcome, measured, excluded, observed, expected)
	}
	var did int64
	var auto bool
	var status int16
	var amount int64
	var createdBy *int64
	var evidence string
	if err := f.pool.QueryRow(f.ctx, `SELECT id, auto, status, amount, created_by, evidence::text FROM po_deductions WHERE po_id = $1`, id).
		Scan(&did, &auto, &status, &amount, &createdBy, &evidence); err != nil {
		t.Fatal(err)
	}
	// 95% 左右低于 99%：4～5 档 × 5% × 200 元
	// 起草后直接通知供应商、进申辩期（金额不大、30 天内第 1 次）
	if !auto || status != enum.PODedNotified || createdBy != nil || (amount != 40_000_000 && amount != 50_000_000) || !strings.Contains(evidence, "平台实测可用率") {
		t.Fatalf("deduction auto=%v status=%d amount=%d by=%v ev=%s", auto, status, amount, createdBy, evidence)
	}
	if f.autoCount(ruleAvailabilityDraft.Name) != 1 || f.systemAudit(ruleAvailabilityDraft.Name) != 1 {
		t.Fatal("auto action / audit missing")
	}
	if d := f.ded(did); d.AppealDeadline == nil || f.msgs("平台采购质量扣款通知") != 1 {
		t.Fatalf("not notified: %+v", d)
	}
	// 再跑不重复
	if n, err := f.s.RunAvailability(f.ctx); err != nil || n != 0 || f.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1 AND rule = 1`, id) != 1 {
		t.Fatalf("rerun: %d %v", n, err)
	}
	// 预览：同一时段带出相同的可用率与试算金额
	r := f.call(f.s.handleAvailabilityPreview, "GET", "", &f.ops, 0, map[string]string{"id": ids.Format(ids.PurchaseOrder, id),
		"?": "period_from=" + ts(*p.GoingLiveAt) + "&period_to=" + ts(monthEnd)})
	if r.Code != 200 || !strings.Contains(r.Body, fmt.Sprintf(`"measured_ppm":%d`, measured)) || !strings.Contains(r.Body, fmt.Sprintf(`"calc_amount_micros":%d`, amount)) {
		t.Fatalf("preview: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleAvailabilityChecks, "GET", "", &f.ops, 0, pv(id)); r.Code != 200 || !strings.Contains(r.Body, `"outcome":"drafted"`) {
		t.Fatalf("checks: %d %s", r.Code, r.Body)
	}

	// 样本不足（只有 1/3 的格有观测）：不起草；金额超过扣款审批门槛：起草后留「待财务确认」（例外）
	f2 := newFx(t)
	id2, it2, lid2 := f2.livePO()
	f2.consume(id2, it2.ID, lid2, 100_000_000, 25_000_000)
	live2 := f2.po(id2).GoingLiveAt.Truncate(5 * time.Minute).Add(5 * time.Minute)
	f2.probes(lid2, live2, slots/3, 2)
	f2.clk.Set(monthEnd.Add(3 * time.Hour))
	if n, err := f2.s.RunAvailability(f2.ctx); err != nil || n != 0 || f2.scalar(`SELECT outcome FROM po_availability_checks WHERE po_id = $1`, id2) != int64(availFewSamples) {
		t.Fatalf("few samples: %d %v", n, err)
	}
	f3 := newFx(t)
	f3.setting("po_deduction_super_threshold", "1000000")
	id3, it3, lid3 := f3.livePO()
	f3.consume(id3, it3.ID, lid3, 100_000_000, 25_000_000)
	f3.probes(lid3, f3.po(id3).GoingLiveAt.Truncate(5*time.Minute).Add(5*time.Minute), slots, 2)
	f3.clk.Set(monthEnd.Add(3 * time.Hour))
	if n, err := f3.s.RunAvailability(f3.ctx); err != nil || n != 1 || f3.scalar(`SELECT outcome FROM po_availability_checks WHERE po_id = $1`, id3) != int64(availDrafted) ||
		f3.scalar(`SELECT count(*) FROM po_deductions WHERE status = $1 AND appeal_deadline IS NULL`, enum.PODedPendingReview) != 1 ||
		f3.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'deduction_manual' AND note LIKE '%门槛%'`, id3) != 1 {
		t.Fatalf("over threshold: %d %v", n, err)
	}
	// 反复出现：同一采购单 30 天内系统起草的可用率扣款单已有 2 张，第 3 张留「待财务确认」
	f4 := newFx(t)
	id4, it4, lid4 := f4.livePO()
	f4.consume(id4, it4.ID, lid4, 100_000_000, 25_000_000)
	f4.probes(lid4, f4.po(id4).GoingLiveAt.Truncate(5*time.Minute).Add(5*time.Minute), slots, 2)
	for range 2 {
		f4.exec(`INSERT INTO po_deductions (id, deduction_no, po_id, supplier_id, rule, status, auto, period_from, period_to, basis, evidence, calc_amount, amount, reason, created_at)
			VALUES ($1, $2, $3, $4, 1, $5, true, '2026-01-01', '2026-01-02', '{}', '{}', 1000000, 1000000, '历史', $6)`,
			ids.New(), ids.NewNo("DD"), id4, f4.supplier, enum.PODedNotified, monthEnd.Add(-24*time.Hour))
	}
	f4.clk.Set(monthEnd.Add(3 * time.Hour))
	if n, err := f4.s.RunAvailability(f4.ctx); err != nil || n != 1 ||
		f4.scalar(`SELECT count(*) FROM po_deductions WHERE po_id = $1 AND status = $2 AND period_from > '2026-02-01'`, id4, enum.PODedPendingReview) != 1 ||
		f4.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'deduction_manual' AND note LIKE '%第 3 次%'`, id4) != 1 {
		t.Fatalf("repeat: %d %v", n, err)
	}
}

// 申辩期满前 24 小时提醒一次；期满未申辩系统自动生效（审计记系统 + 规则；规则内置，没有「财务点生效」）。
func TestPODeductionAutoEffective(t *testing.T) {
	f := newFx(t)
	id, _, _ := f.livePO()
	mk := func() int64 {
		now := f.clk.Now()
		ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`,
			ts(now.Add(-time.Hour)), ts(now))
		did := dedID(t, f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id)))
		if r := f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did)); r.Code != 200 {
			t.Fatalf("review: %d %s", r.Code, r.Body)
		}
		return did
	}
	d1 := mk()
	f.clk.Advance(6*24*time.Hour + time.Hour)
	f.monitor()
	if f.ded(d1).RemindSentAt == nil || f.msgs("平台采购扣款申辩期快到了") != 1 {
		t.Fatal("reminder not sent")
	}
	f.monitor()
	if f.msgs("平台采购扣款申辩期快到了") != 1 {
		t.Fatal("reminder sent twice")
	}
	f.clk.Advance(24 * time.Hour)
	f.monitor()
	if f.ded(d1).Status != enum.PODedEffective || f.autoCount(ruleDeductionEffective.Name) != 1 || f.systemAudit(ruleDeductionEffective.Name) != 1 {
		t.Fatalf("auto effective: %+v", f.ded(d1))
	}
	f.invariantsOK()
}

// 符合规则（不低于采购价与开放挂牌价、不高于上限、单次降价 ≤ 20%、不豁免）自动通过；降价超 20%、豁免转人工（多人模式；单管理员模式见 TestD84SalePriceConfirm）；
// 同一采购行 7 天内第 4 次转人工（反复出现）。
func TestPOSalePriceAuto(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	ip := map[string]string{"id": ids.Format(ids.PurchaseOrder, id), "item_id": ids.Format(ids.POItem, it.ID)}
	req := func(in, out int64, extra string) resp {
		return f.call(f.s.handleSalePriceRequest, "POST", fmt.Sprintf(`{"price_in_micros_per_m":%d,"price_out_micros_per_m":%d,"price_cache_read_micros_per_m":500000,"price_cache_write_micros_per_m":%d,%s"reason":"跟随市场"}`,
			in, out, in, extra), &f.ops, 0, ip)
	}
	// 降 5%（2.0 → 1.9，仍高于开放挂牌 1.8）：自动通过，下一分钟生效
	r := req(1_900_000, 7_600_000, "")
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) || !strings.Contains(r.Body, `"auto_rule":"po_sale_price.auto_approve"`) || !strings.Contains(r.Body, `"reviewed_by":null`) {
		t.Fatalf("auto approve: %d %s", r.Code, r.Body)
	}
	if f.systemAudit(ruleSalePriceAuto.Name) != 1 {
		t.Fatal("audit missing")
	}
	f.clk.Advance(2 * time.Minute)
	if f.scalar(`SELECT price_in FROM listing_prices WHERE listing_id = $1 AND effective_from <= $2 AND canceled_at IS NULL ORDER BY effective_from DESC LIMIT 1`, lid, f.clk.Now()) != 1_900_000 {
		t.Fatal("price not scheduled")
	}
	// 豁免下限：转人工
	if r := req(2_000_000, 8_000_000, `"floor_override":true,`); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending"`) {
		t.Fatalf("override: %d %s", r.Code, r.Body)
	}
	f.exec(`UPDATE po_sale_price_requests SET status = 3 WHERE status = 1`)
	// 降价超 20%：开放挂牌降到 1.0 后，1.9 → 1.4（降 26%）转人工
	f.exec(`UPDATE listing_prices SET price_in = 1000000, price_out = 4000000, price_cache_write = 1000000 WHERE listing_id = $1`, f.open)
	if r := req(1_400_000, 7_600_000, ""); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending"`) {
		t.Fatalf("big drop: %d %s", r.Code, r.Body)
	}
	if f.scalar(`SELECT count(*) FROM po_events WHERE po_id = $1 AND action = 'sale_price_manual' AND note LIKE '%超过 20%%'`, id) != 1 {
		t.Fatal("manual reason not recorded")
	}
	f.exec(`UPDATE po_sale_price_requests SET status = 3 WHERE status = 1`)
	// 反复出现：已自动 1 次，再自动 2 次，第 4 次转人工
	for i, in := range []int64{1_950_000, 2_000_000} {
		if r := req(in, 7_800_000+int64(i)*100_000, ""); !strings.Contains(r.Body, `"status":"approved"`) {
			t.Fatalf("auto %d: %s", i, r.Body)
		}
	}
	if r := req(2_050_000, 8_000_000, ""); !strings.Contains(r.Body, `"status":"pending"`) {
		t.Fatalf("repeat: %s", r.Body)
	}
	if f.scalar(`SELECT count(*) FROM auto_actions WHERE rule = $1 AND outcome = 2`, ruleSalePriceAuto.Name) != 1 {
		t.Fatal("repeat escalate missing")
	}
}

// 审批页系统预检；全绿给预填意见；起草人看到「职责分离」红项；按预检通过仍走原复核接口。
func TestPOPrecheck(t *testing.T) {
	f := newFx(t)
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	r := f.call(f.s.handlePrecheck, "GET", "", &f.fin, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"all_pass":true`) || !strings.Contains(r.Body, "按系统预检通过") || !strings.Contains(r.Body, `"key":"prepay_cap"`) {
		t.Fatalf("precheck fin: %d %s", r.Code, r.Body)
	}
	note := r.json(t)["suggest_note"].(string)
	r = f.call(f.s.handlePrecheck, "GET", "", &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"all_pass":false`) || !strings.Contains(r.Body, "不可复核或审批") {
		t.Fatalf("precheck drafter: %d %s", r.Code, r.Body)
	}
	// 采购价高于参考价：黄
	f.exec(`UPDATE models_catalog SET ref_price_in = 500000 WHERE model_code = 'deepseek-chat'`)
	if r := f.call(f.s.handlePrecheck, "GET", "", &f.fin, 0, pv(id)); !strings.Contains(r.Body, `"all_pass":false`) || !strings.Contains(r.Body, "高于官方参考价") {
		t.Fatalf("price warn: %s", r.Body)
	}
	if r := f.call(f.s.handleReview, "POST", `{"approve":true,"note":"`+note+`"}`, &f.fin, 0, pv(id)); r.Code != 200 {
		t.Fatalf("review: %d %s", r.Code, r.Body)
	}
}

// 核对清单（实时数据、全绿给预填意见）；资料变更只改联系人提交即生效（系统、档案 +1）；改了价格的照旧两人审。
func TestSupplierChecklistAndContactChange(t *testing.T) {
	f := newFx(t)
	f.insertStaffRows()
	lic := f.fileOf(f.supplier, enum.FileSupplierQual, "营业执照.pdf")
	r := f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	app := extID(t, r, ids.SupplierApp)
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", f.appForm(lic, ""), nil, f.supplier, av(app)); r.Code != 200 {
		t.Fatalf("update: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(app)); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_initial"`) {
		t.Fatalf("submit onboard: %d %s", r.Code, r.Body) // 入驻申请不走联系人直通
	}
	r = f.call(f.s.handleAppChecklist, "GET", "", &f.ops, 0, av(app))
	if r.Code != 200 || !strings.Contains(r.Body, `"all_pass":true`) || !strings.Contains(r.Body, `"key":"listings"`) || !strings.Contains(r.Body, "系统核对清单全部通过") {
		t.Fatalf("checklist: %d %s", r.Code, r.Body)
	}
	// 收款账户未验证：黄，不再全绿
	f.exec(`UPDATE payout_accounts SET status = 1 WHERE user_id = $1`, f.supplier)
	if r := f.call(f.s.handleAppChecklist, "GET", "", &f.ops, 0, av(app)); !strings.Contains(r.Body, `"all_pass":false`) || !strings.Contains(r.Body, "对公收款账户") {
		t.Fatalf("checklist payout: %s", r.Body)
	}
	f.exec(`UPDATE payout_accounts SET status = 2 WHERE user_id = $1`, f.supplier)
	if r := f.call(f.s.handleAdminAppInitial, "POST", `{"action":"pass"}`, &f.ops, 0, av(app)); r.Code != 200 {
		t.Fatalf("initial: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleAppChecklist, "GET", "", &f.ops, 0, av(app)); !strings.Contains(r.Body, "复核须由其他人员完成") {
		t.Fatalf("checklist separation: %s", r.Body)
	}
	if r := f.call(f.s.handleAdminAppReview, "POST", `{"action":"approve"}`, &f.fin, 0, av(app)); r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) {
		t.Fatalf("review: %d %s", r.Code, r.Body)
	}
	// 资料变更：只改联系人 → 提交即生效
	r = f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	chg := extID(t, r, ids.SupplierApp)
	form := strings.Replace(f.appForm(lic, ""), `"phone":"13800000000"`, `"phone":"13800000001"`, 1)
	if r := f.call(f.s.handleSupplierAppUpdate, "PUT", form, nil, f.supplier, av(chg)); r.Code != 200 {
		t.Fatalf("update change: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(chg))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"approved"`) || !strings.Contains(r.Body, `"profile_version":2`) {
		t.Fatalf("contact change: %d %s", r.Code, r.Body)
	}
	if f.scalar(`SELECT count(*) FROM supplier_profiles WHERE user_id = $1 AND version = 2 AND contacts::text LIKE '%13800000001%'`, f.supplier) != 1 ||
		f.systemAudit(ruleContactChange.Name) != 1 {
		t.Fatal("profile not updated / audit missing")
	}
	// 改了报价：照旧两人审
	r = f.call(f.s.handleSupplierAppCreate, "POST", `{}`, nil, f.supplier, nil)
	chg2 := extID(t, r, ids.SupplierApp)
	form2 := strings.Replace(form, `"cost_in_micros_per_m":1000000`, `"cost_in_micros_per_m":1100000`, 1)
	f.call(f.s.handleSupplierAppUpdate, "PUT", form2, nil, f.supplier, av(chg2))
	if r := f.call(f.s.handleSupplierAppSubmit, "POST", "", nil, f.supplier, av(chg2)); !strings.Contains(r.Body, `"status":"pending_initial"`) {
		t.Fatalf("price change: %s", r.Body)
	}
}
