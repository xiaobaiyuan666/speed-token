package procurement

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement"
)

// 第二步的数据库测试：参考价折扣锁定、质量扣款全流程与分摊、追偿暂挂联动与抵扣、保证金、后付采购对账单与发票、等级联动、掉包自动扣款。

func dv(id int64) map[string]string { return map[string]string{"id": ids.Format(ids.PODeduction, id)} }
func sv(id int64) map[string]string { return map[string]string{"id": ids.Format(ids.POStatement, id)} }

func dedID(t *testing.T, r resp) int64 {
	t.Helper()
	id, err := ids.Parse(ids.PODeduction, r.json(t)["id"].(string))
	if err != nil {
		t.Fatalf("deduction id %s", r.Body)
	}
	return id
}

func (f *fx) ded(id int64) *Deduction {
	f.t.Helper()
	d, err := GetDeduction(f.ctx, f.pool, id, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// settleSvc 是同一测试库上的 settlement.Service（过账、核对卖家资金恒等式）。
func (f *fx) settleSvc() *settlement.Service {
	return &settlement.Service{DB: f.pool, Settings: f.d.Settings, Clock: f.clk, Log: slog.Default()}
}

// openDeal 给供应商在开放市场记一笔已过账的成交（成交额 gross，服务费 8%），返回明细 ID。
func (f *fx) openDeal(gross int64) int64 {
	f.t.Helper()
	buyer := f.user("137"+fmt.Sprint(time.Now().UnixNano()%100000000), enum.KYCIndividual, false)
	uid, eid := ids.New(), ids.New()
	fee := gross * 8 / 100
	f.exec(`INSERT INTO usage_records (id, litellm_call_id, user_id, seller_id, listing_id, model_code, fee_rate_ppm, usage_source, call_type, buyer_cost,
		paid_by_cash_refundable, platform_fee, seller_income, billing_state, request_time, ended_at, source, in_tokens, out_tokens)
		VALUES ($1, $2, $3, $4, $5, 'deepseek-chat', 80000, 1, 1, $6, $6, $7, $8, 1, $9, $9, 1, 100, 200)`,
		uid, ids.NewRequestID(), buyer, f.supplier, f.open, gross, fee, gross-fee, f.clk.Now())
	f.exec(`INSERT INTO settlement_entries (id, seller_id, type, usage_record_id, buyer_id, gross_amount, platform_fee, seller_income, status, release_at)
		VALUES ($1, $2, 1, $3, $4, $5, $6, $7, 2, $8)`, eid, f.supplier, uid, buyer, gross, fee, gross-fee, f.clk.Now().AddDate(0, 0, 8))
	for {
		n, err := f.settleSvc().PostPending(f.ctx, 0)
		if err != nil {
			f.t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	return eid
}

func (f *fx) settleInvariantsOK() {
	f.t.Helper()
	v, err := f.settleSvc().CheckInvariants(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(v) > 0 {
		f.t.Fatalf("settlement invariants: %+v", v)
	}
}

// 参考价折扣：草稿按当前参考价试算；提交审批时以当时参考价锁定为采购价快照，之后参考价变动不影响已提交的单。
func TestPORefDiscountLock(t *testing.T) {
	f := newFx(t)
	body := strings.Replace(poBody(f.supplier, f.open, ""), `"cost_in_micros_per_m":1000000`, `"price_mode":"ref_discount","discount_ppm":500000,"cost_in_micros_per_m":1000000`, 1)
	r := f.call(f.s.handleCreate, "POST", body, &f.ops, 0, nil)
	if r.Code != 200 || !strings.Contains(r.Body, `"price_mode":"ref_discount"`) || !strings.Contains(r.Body, `"ref_locked_at":null`) {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	id := idOf(t, r)
	items, _ := Items(f.ctx, f.pool, id)
	if it := items[0]; it.Cost.In != 1_000_000 || it.Cost.Out != 4_000_000 || it.Cost.CacheRead != 250_000 || it.Cost.CacheWrite != 1_000_000 || it.RefLockedAt != nil {
		t.Fatalf("draft cost %+v", it)
	}
	// 没填折扣、折扣越界
	if r := f.call(f.s.handleCreate, "POST", strings.Replace(body, `"discount_ppm":500000`, `"discount_ppm":0`, 1), &f.ops, 0, nil); r.Code != 400 {
		t.Fatalf("bad discount: %d", r.Code)
	}
	// 提交前参考价降到 1.6 / 6.4 元：提交时按新参考价 × 50% 锁定（0.8 / 3.2），四舍五入到 0.0001 元
	f.exec(`UPDATE models_catalog SET ref_price_in = 1600000, ref_price_out = 6400000, ref_price_cache_read = 333333 WHERE model_code = 'deepseek-chat'`)
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("submit: %d %s", r.Code, r.Body)
	}
	items, _ = Items(f.ctx, f.pool, id)
	it := items[0]
	if it.Cost.In != 800_000 || it.Cost.Out != 3_200_000 || it.Cost.CacheRead != 166_700 || it.RefLockedAt == nil || it.Ref == nil || it.Ref.In != 1_600_000 {
		t.Fatalf("locked cost %+v ref %+v", it.Cost, it.Ref)
	}
	// 之后参考价再变，已提交的单不变（入账算价读采购行的 cost_*）
	f.exec(`UPDATE models_catalog SET ref_price_in = 3000000, ref_price_out = 9000000 WHERE model_code = 'deepseek-chat'`)
	c, err := ItemCostOf(f.ctx, f.pool, it.ID)
	if err != nil || c.Prices.In != 800_000 || c.Prices.Out != 3_200_000 {
		t.Fatalf("cost after ref change %+v %v", c, err)
	}
	if RefDiscountPrice(1_234_567, 850_000) != 1_049_400 { // 1.234567 × 0.85 = 1.04938195 → 1.0494
		t.Fatalf("rounding %d", RefDiscountPrice(1_234_567, 850_000))
	}
}

// 质量扣款（预付单）：试算 → 发起 → 发起人不能复核 → 财务复核 → 通知供应商 → 申辩 → 财务改金额 → 生效（从预付余额扣）；
// 超过预付余额的部分记追偿应收 → 开放市场收入按金额暂挂 → 财务把暂挂收入直接抵扣 → 暂挂解除；台账与两套不变式都平。
func TestPODeductionPrepayAndHold(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 200 元，余额 300
	start := f.clk.Now().Add(-time.Hour)
	f.clk.Advance(time.Minute)
	now := f.clk.Now()
	av := fmt.Sprintf(`{"rule":"availability","period_from":"%s","period_to":"%s","inputs":{"measured_availability_ppm":970000},
		"reason":"11 月实测可用率 97%%","evidence":{"text":"平台探活记录","files":["po/evidence/1.png"]}}`, ts(start), ts(now))
	r := f.call(f.s.handleDeductionPreview, "POST", av, &f.ops, 0, pv(id))
	if r.Code != 200 || r.json(t)["calc_amount_micros"].(float64) != 20_000_000 || r.json(t)["base_cost_micros"].(float64) != 200_000_000 {
		t.Fatalf("preview: %d %s", r.Code, r.Body) // 低于 99% 两档 × 5% = 10% × 200 元
	}
	// 实测不低于目标：不扣
	if r := f.call(f.s.handleDeductionPreview, "POST", strings.Replace(av, "970000", "995000", 1), &f.ops, 0, pv(id)); r.Code != 400 {
		t.Fatalf("not below target: %d", r.Code)
	}
	// 金额不能高于计算值
	if r := f.call(f.s.handleDeductionCreate, "POST", strings.Replace(av, `"reason"`, `"amount_micros":30000000,"reason"`, 1), &f.ops, 0, pv(id)); r.Code != 400 {
		t.Fatalf("above calc: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleDeductionCreate, "POST", av, &f.ops, 0, pv(id))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_review"`) {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	d1 := dedID(t, r)
	// 供应商在复核通过前看不到
	if r := f.call(f.s.handleSellerDeductionGet, "GET", "", nil, f.supplier, dv(d1)); r.Code != 404 {
		t.Fatalf("supplier sees pending: %d", r.Code)
	}
	opsAsFin := staff{ID: f.ops.ID, Role: enum.RoleFinance}
	if r := f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &opsAsFin, 0, dv(d1)); r.Code != 403 {
		t.Fatalf("self review: %d", r.Code)
	}
	if r := f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(d1)); r.Code != 200 || !strings.Contains(r.Body, `"status":"notified"`) {
		t.Fatalf("review: %d %s", r.Code, r.Body)
	}
	if n := f.scalar(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = 56`, f.supplier); n != 1 {
		t.Fatalf("deduction message %d", n)
	}
	if r := f.call(f.s.handleSellerDeductionList, "GET", "", nil, f.supplier, nil); r.Code != 200 || !strings.Contains(r.Body, `"total":1`) || strings.Contains(r.Body, `"reviewed_by"`) {
		t.Fatalf("seller list: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleSellerDeductionAppeal, "POST", `{"reason":"那几天是上游原厂故障"}`, nil, f.supplier, dv(d1)); r.Code != 200 || !strings.Contains(r.Body, `"status":"appealed"`) {
		t.Fatalf("appeal: %d %s", r.Code, r.Body)
	}
	r = f.call(f.s.handleDeductionDecide, "POST", `{"decision":"amend","amount_micros":15000000,"note":"扣除原厂公告故障时段"}`, &f.fin, 0, dv(d1))
	if r.Code != 200 || !strings.Contains(r.Body, `"status":"effective"`) || !strings.Contains(r.Body, `"from_prepay_micros":15000000`) {
		t.Fatalf("decide: %d %s", r.Code, r.Body)
	}
	p := f.po(id)
	if p.PrepayBalance != 315_000_000 || p.Recovered != 15_000_000 || p.DeductionTotal != 15_000_000 {
		t.Fatalf("after deduction %+v", p)
	}
	f.invariantsOK()

	// 第二张：合同其他约定 800 元，预付余额只够 315 元 → 其余 485 元记追偿应收；开放市场收入按金额暂挂
	e1 := f.openDeal(300_000_000) // 收入 276 元
	e2 := f.openDeal(400_000_000) // 收入 368 元（更新，先挂）
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":800000000,"reason":"违反独家约定的违约金","evidence":{"text":"合同第 9 条"}}`, ts(start), ts(now))
	r = f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id))
	d2 := dedID(t, r)
	f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(d2))
	r = f.call(f.s.handleSellerDeductionAccept, "POST", "", nil, f.supplier, dv(d2))
	if r.Code != 200 || !strings.Contains(r.Body, `"from_prepay_micros":315000000`) || !strings.Contains(r.Body, `"to_receivable_micros":485000000`) {
		t.Fatalf("accept: %d %s", r.Code, r.Body)
	}
	held := func(e int64) bool {
		return f.scalar(`SELECT hold_flags & 256 FROM settlement_entries WHERE id = $1`, e) != 0
	}
	if !held(e2) || !held(e1) { // 368 < 485，两笔都挂
		t.Fatalf("holds e1 %v e2 %v", held(e1), held(e2))
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 暂挂抵扣：368 + 276 都还在 pending，抵 400 元
	r = f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":400000000}`, &f.fin, 0, dv(d2))
	if r.Code != 200 || !strings.Contains(r.Body, `"outstanding_micros":85000000`) || !strings.Contains(r.Body, `"kind":"hold_offset"`) {
		t.Fatalf("offset: %d %s", r.Code, r.Body)
	}
	// 按整条消耗最早到期的暂挂明细：e1 276 + e2 368 都被用到，e2 只用了 124，余下 244 另记一条带暂挂的调整明细，盖住剩下的 85 元
	if held(e2) || held(e1) {
		t.Fatalf("after offset holds e1 %v e2 %v", held(e1), held(e2))
	}
	remEntry := f.scalar(`SELECT id FROM settlement_entries WHERE seller_id = $1 AND type = 6 AND seller_income = 244000000 AND hold_flags = 256`, f.supplier)
	if remEntry == 0 {
		t.Fatal("remainder adjustment entry not held")
	}
	bal, _ := settlement.GetBalances(f.ctx, f.pool, f.supplier)
	if bal.Pending != 644_000_000-400_000_000 || bal.Debt != 0 {
		t.Fatalf("seller balances %+v", bal)
	}
	f.settleInvariantsOK()
	// 超过未收回部分不行；余下 85 元由供应商付款（追偿收款批次）
	if r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"hold","amount_micros":90000000}`, &f.fin, 0, dv(d2)); r.Code != 409 {
		t.Fatalf("over offset: %d", r.Code)
	}
	r = f.call(f.s.handleDeductionReceipt, "POST", `{"amount_micros":85000000,"bank_ref":"RC1","paid_on":"2026-11-14"}`, &f.fin, 0, dv(d2))
	if r.Code != 200 || !strings.Contains(r.Body, `"outstanding_micros":0`) {
		t.Fatalf("receipt: %d %s", r.Code, r.Body)
	}
	if held(remEntry) {
		t.Fatal("hold not released after full recovery")
	}
	if res, err := f.s.RunMonitor(f.ctx); err != nil {
		t.Fatalf("monitor %+v %v", res, err)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 运营撤销尚未生效的扣款（同一时段已有可用率扣款单，不能再发起同期可用率扣款，这里用「其他」）
	ob = fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":10000000,"reason":"违约金","evidence":{"text":"合同"}}`, ts(start), ts(now))
	r = f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id))
	d3 := dedID(t, r)
	if r := f.call(f.s.handleDeductionWithdraw, "POST", `{"reason":"重复发起"}`, &f.ops, 0, dv(d3)); r.Code != 200 || !strings.Contains(r.Body, `"status":"withdrawn"`) {
		t.Fatalf("withdraw: %d %s", r.Code, r.Body)
	}
}

// 后付月结：故障超时扣款冲抵应付（两次 → 建议终止）；次月 3 日出采购对账单；供应商提异议 → 财务维持 → 逾期视为确认 → 登记专票 → 付款 → 已付款。
func TestPOPostpayDeductionStatement(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	b := strings.Replace(postpayExclusiveBody(f), `"exclusive":true`, `"exclusive":false`, 1)
	b = strings.Replace(b, `"sale_in_micros_per_m":1500000`, `"sale_in_micros_per_m":2000000`, 1)
	id := idOf(t, f.call(f.s.handleCreate, "POST", b, &f.ops, 0, nil))
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	if r := f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id)); r.Code != 200 {
		t.Fatalf("confirm %d %s", r.Code, r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	lid := *items[0].PlatformListingID
	f.activateListing(lid)
	f.s.RunMonitor(f.ctx)
	f.consume(id, items[0].ID, lid, 10_000_000, 0) // 10 元，记应付
	f.clk.Advance(101 * time.Hour)
	inc := f.clk.Now().Add(-100 * time.Hour)
	rb := fmt.Sprintf(`{"rule":"response","inputs":{"incident_at":"%s","responded_at":"%s"},"reason":"故障 72 小时未修复","evidence":{"text":"工单记录"}}`,
		ts(inc), ts(inc.Add(2*time.Hour)))
	for i := 0; i < 2; i++ {
		r := f.call(f.s.handleDeductionCreate, "POST", rb, &f.ops, 0, pv(id))
		if r.Code != 200 {
			t.Fatalf("create: %d %s", r.Code, r.Body)
		}
		var basis Calc
		_ = json.Unmarshal([]byte(r.Body), &struct {
			Basis *Calc `json:"basis"`
		}{&basis})
		if basis.RatioPPM != 70_000 || len(basis.Breached) != 2 { // 响应及时；方案 24h、修复 72h 超时：2% + 5%
			t.Fatalf("calc %+v", basis)
		}
		did := dedID(t, r)
		f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did))
		if r := f.call(f.s.handleSellerDeductionAccept, "POST", "", nil, f.supplier, dv(did)); r.Code != 200 || !strings.Contains(r.Body, `"from_payable_micros":700000`) {
			t.Fatalf("accept: %d %s", r.Code, r.Body)
		}
	}
	p := f.po(id)
	if p.PayableBalance != 8_600_000 || p.PayableDeducted != 1_400_000 || p.TerminateSuggestedAt == nil {
		t.Fatalf("postpay after deductions %+v", p)
	}
	f.invariantsOK()
	// 按台账入账时间归月。固定在模拟时钟的 11 月，避免跨月运行时落入真实账期。
	f.ledgerAt(id, f.clk.Now())
	f.clk.Set(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC))
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.Statements != 1 {
		t.Fatalf("statement gen %+v %v", res, err)
	}
	sid := f.scalar(`SELECT id FROM po_statements WHERE po_id = $1`, id)
	r := f.call(f.s.handleSellerStatementGet, "GET", "", nil, f.supplier, sv(sid))
	if r.Code != 200 || !strings.Contains(r.Body, `"period":"2026-11"`) || !strings.Contains(r.Body, `"cost_micros":10000000`) ||
		!strings.Contains(r.Body, `"deductions_micros":1400000`) || !strings.Contains(r.Body, `"net_payable_micros":8600000`) {
		t.Fatalf("statement: %d %s", r.Code, r.Body)
	}
	if res, _ := f.s.RunMonitor(f.ctx); res.Statements != 0 {
		t.Fatalf("statement regenerated %+v", res)
	}
	if r := f.call(f.s.handleSellerStatementDispute, "POST", `{"reason":"条数对不上"}`, nil, f.supplier, sv(sid)); r.Code != 200 || !strings.Contains(r.Body, `"status":"disputed"`) {
		t.Fatalf("dispute: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementResolve, "POST", `{"action":"maintain","note":"按平台计量逐条核对无误"}`, &f.fin, 0, sv(sid)); r.Code != 200 || !strings.Contains(r.Body, `"status":"pending_confirm"`) {
		t.Fatalf("resolve: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"F1","amount_micros":8600000,"tax_rate_ppm":60000,"invoice_date":"2026-12-05","file_key":"inv/1.pdf"}`, &f.fin, 0, sv(sid)); r.Code != 409 {
		t.Fatalf("invoice before confirm: %d", r.Code)
	}
	f.clk.Advance(8 * 24 * time.Hour) // 逾期视为确认
	f.s.RunMonitor(f.ctx)
	x, _ := GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtConfirmed || !x.AutoConfirmed {
		t.Fatalf("auto confirm %+v", x)
	}
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"F1","amount_micros":8000000,"tax_rate_ppm":60000,"invoice_date":"2026-12-05","file_key":"inv/1.pdf"}`, &f.fin, 0, sv(sid)); r.Code != 400 {
		t.Fatalf("invoice amount mismatch: %d", r.Code)
	}
	if r := f.call(f.s.handleStatementInvoice, "POST", `{"invoice_no":"F1","amount_micros":8600000,"tax_rate_ppm":60000,"invoice_date":"2026-12-05","file_key":"inv/1.pdf"}`, &f.fin, 0, sv(sid)); r.Code != 200 || !strings.Contains(r.Body, `"status":"invoiced"`) {
		t.Fatalf("invoice: %d %s", r.Code, r.Body)
	}
	if r := f.stmtPay(sv(sid)); r.Code != 200 {
		t.Fatalf("pay: %d %s", r.Code, r.Body)
	}
	pid := f.scalar(`SELECT payment_id FROM po_statements WHERE id = $1`, sid)
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"PAY1","paid_on":"2026-12-12"}`, &f.fin, 0, ppv(pid)); r.Code != 200 {
		t.Fatalf("register: %d %s", r.Code, r.Body)
	}
	x, _ = GetStatement(f.ctx, f.pool, sid, false)
	if x.Status != enum.POStmtPaid || f.po(id).PayableBalance != 0 {
		t.Fatalf("paid %+v %+v", x, f.po(id))
	}
	f.invariantsOK()
}

// 履约保证金：中转类 + 预付 → 提交时算定 20%；签署后生成收取批次，未到账前不能登记预付；到账记入卖家 deposit 科目；
// 扣款超过预付余额 → 保证金抵扣一部分 → 现金收回其余；终止结清关单后任务生成保证金退还批次，登记后 deposit 科目归零；两套不变式都平。
func TestPODepositFlow(t *testing.T) {
	f := newFx(t)
	f.checkAccounting() // 用例结束时核对会计分录与台账
	f.depositOn()
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id))
	if p := f.po(id); p.DepositRequired != 200_000_000 {
		t.Fatalf("deposit required %d", p.DepositRequired)
	}
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id))
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 1))); r.Code != 409 || !strings.Contains(r.Body, "保证金") {
		t.Fatalf("prepay before deposit: %d %s", r.Code, r.Body)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"DP1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayDepositIn, 1))); r.Code != 200 {
		t.Fatalf("deposit register: %d %s", r.Code, r.Body)
	}
	if bal, _ := settlement.GetBalances(f.ctx, f.pool, f.supplier); bal.Deposit != 200_000_000 {
		t.Fatalf("seller deposit %+v", bal)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 1))); r.Code != 200 {
		t.Fatalf("prepay register: %d %s", r.Code, r.Body)
	}
	items, _ := Items(f.ctx, f.pool, id)
	f.activateListing(*items[0].PlatformListingID)
	f.s.RunMonitor(f.ctx)
	if f.po(id).Status != enum.POActive {
		t.Fatal("not active")
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 扣 800 元：预付余额 500 → 从预付扣 500，追偿应收 300
	now := f.clk.Now()
	ob := fmt.Sprintf(`{"rule":"other","period_from":"%s","period_to":"%s","amount_micros":800000000,"reason":"违约金","evidence":{"text":"合同"}}`,
		ts(now.Add(-time.Hour)), ts(now))
	did := dedID(t, f.call(f.s.handleDeductionCreate, "POST", ob, &f.ops, 0, pv(id)))
	f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did))
	f.call(f.s.handleSellerDeductionAccept, "POST", "", nil, f.supplier, dv(did))
	if d := f.ded(did); d.FromPrepay != 500_000_000 || d.ToReceivable != 300_000_000 {
		t.Fatalf("split %+v", d)
	}
	r := f.call(f.s.handleDeductionOffset, "POST", `{"source":"deposit","amount_micros":120000000}`, &f.fin, 0, dv(did))
	if r.Code != 200 || !strings.Contains(r.Body, `"outstanding_micros":180000000`) {
		t.Fatalf("deposit offset: %d %s", r.Code, r.Body)
	}
	if p := f.po(id); p.DepositUsed != 120_000_000 || p.DepositHeld() != 80_000_000 {
		t.Fatalf("deposit used %+v", p)
	}
	f.call(f.s.handleDeductionReceipt, "POST", `{"amount_micros":180000000,"bank_ref":"RC1","paid_on":"2026-11-14"}`, &f.fin, 0, dv(did))
	if d := f.ded(did); d.Outstanding() != 0 {
		t.Fatalf("outstanding %+v", d)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
	// 终止 → 退还未用预付（余额 1000 = 500 + 扣款加回的 500）→ 关单 → 任务生成保证金退还 80 元
	if r := f.call(f.s.handleTerminate, "POST", `{"reason":"违约终止"}`, &f.super, 0, pv(id)); r.Code != 200 {
		t.Fatalf("terminate: %d %s", r.Code, r.Body)
	}
	refund := f.scalar(`SELECT id FROM po_payments WHERE po_id = $1 AND kind = $2 AND status = $3`, id, enum.POPayRefund, enum.POPayDue)
	if amt := f.scalar(`SELECT amount FROM po_payments WHERE id = $1`, refund); amt != 1_000_000_000 {
		t.Fatalf("refund amount %d", amt)
	}
	// 1000 元超过复核阈值吗？默认 5 万，不超
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"RF1","paid_on":"2026-11-15"}`, &f.fin, 0, ppv(refund)); r.Code != 200 {
		t.Fatalf("refund register: %d %s", r.Code, r.Body)
	}
	if f.po(id).Status != enum.POClosed {
		t.Fatalf("not closed %+v", f.po(id))
	}
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.DepositRefunds != 1 {
		t.Fatalf("deposit refund %+v %v", res, err)
	}
	dr := f.batch(id, enum.POPayDepositRefund, 1)
	if amt := f.scalar(`SELECT amount FROM po_payments WHERE id = $1`, dr); amt != 80_000_000 {
		t.Fatalf("deposit refund amount %d", amt)
	}
	if r := f.call(f.s.handleRegister, "POST", `{"bank_ref":"DR1","paid_on":"2026-11-16"}`, &f.fin, 0, ppv(dr)); r.Code != 200 {
		t.Fatalf("deposit refund register: %d %s", r.Code, r.Body)
	}
	if bal, _ := settlement.GetBalances(f.ctx, f.pool, f.supplier); bal.Deposit != 0 {
		t.Fatalf("seller deposit after refund %+v", bal)
	}
	if res, _ := f.s.RunMonitor(f.ctx); res.DepositRefunds != 0 {
		t.Fatalf("refund again %+v", res)
	}
	f.invariantsOK()
	f.settleInvariantsOK()
}

// 等级联动（固定口径）：观察 → 预付上限 ×0.5、不再要求复核意见、到期一律不顺延；暂停 → 平台采购挂牌暂停、标建议终止。
func TestPOGradeLinkage(t *testing.T) {
	f := newFx(t)
	setGrade := func(g int) {
		f.exec(`INSERT INTO seller_grades (seller_id, grade, grade_day, computed_at, changed_at) VALUES ($1, $2, '2026-11-14', $3, $3)
			ON CONFLICT (seller_id) DO UPDATE SET grade = $2, changed_at = $3`, f.supplier, g, f.clk.Now())
	}
	setGrade(3)
	id := idOf(t, f.call(f.s.handleCreate, "POST", poBody(f.supplier, f.open, ""), &f.ops, 0, nil))
	f.setting("po_prepay_new_cap", "1500000000") // 首单上限 1500 元 × 0.5 = 750 < 1000
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 400 || !strings.Contains(r.Body, "watch") {
		t.Fatalf("watch cap: %d %s", r.Code, r.Body)
	}
	f.setting("po_prepay_new_cap", "10000000000")
	if r := f.call(f.s.handleSubmit, "POST", "", &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("submit without grade note: %d %s", r.Code, r.Body)
	}
	r := f.call(f.s.handleGet, "GET", "", &f.ops, 0, pv(id))
	if !strings.Contains(r.Body, `"grade":"watch"`) || strings.Contains(r.Body, `"grade_review_required"`) || !strings.Contains(r.Body, `"prepay_cap_factor_ppm":500000`) {
		t.Fatalf("detail grade: %s", r.Body)
	}
	f.call(f.s.handleReview, "POST", `{"approve":true}`, &f.fin, 0, pv(id))
	f.call(f.s.handleSellerConfirm, "POST", `{"agreement_id":"`+ids.Format(ids.Agreement, f.agr)+`"}`, nil, f.supplier, pv(id))
	f.call(f.s.handleRegister, "POST", `{"bank_ref":"BK1","paid_on":"2026-11-14"}`, &f.fin, 0, ppv(f.batch(id, enum.POPayPrepay, 1)))
	items, _ := Items(f.ctx, f.pool, id)
	lid := *items[0].PlatformListingID
	f.activateListing(lid)
	f.s.RunMonitor(f.ctx)
	// 观察期间追加预付不再要复核意见（多人模式进财务审批）；到期一律不顺延，直接结清
	if r := f.call(f.s.handleTopUp, "POST", `{"amount_micros":100000000,"reason":"加量"}`, &f.ops, 0, pv(id)); r.Code != 200 {
		t.Fatalf("top-up while watch: %d %s", r.Code, r.Body)
	}
	f.clk.Set(f.po(id).ValidTo.Add(time.Minute))
	res, err := f.s.RunMonitor(f.ctx)
	if err != nil || res.NotExtended != 1 || res.Extended != 0 || f.po(id).Status != enum.POSettling {
		t.Fatalf("no extend %+v %v %+v", res, err, f.po(id))
	}

	// 暂停：另开一张单（等级先回正常），上线后等级变暂停 → 挂牌暂停 po_supplier、建议终止
	f2 := newFx(t)
	id2, _, lid2 := f2.livePO()
	f2.exec(`INSERT INTO seller_grades (seller_id, grade, grade_day, computed_at, changed_at) VALUES ($1, 4, '2026-11-14', now(), now())`, f2.supplier)
	f2.s.RunMonitor(f2.ctx)
	if l, _ := asset.GetListing(f2.ctx, f2.pool, lid2, false); l.Status != enum.ListingPaused || *l.PauseReason != enum.PausePOSupplier {
		t.Fatalf("suspended gate %+v", l)
	}
	if p := f2.po(id2); p.TerminateSuggestedAt == nil {
		t.Fatalf("terminate not suggested %+v", p)
	}
	if r := f2.call(f2.s.handleTodo, "GET", "", &f2.ops, 0, nil); !strings.Contains(r.Body, `"terminate_suggested":1`) {
		t.Fatalf("todo: %s", r.Body)
	}
}

// 验真 / 抽检认定掉包：任务自动生成待复核扣款单（认定时段采购成本全额扣回），不重复生成；复核后申辩期满自动生效，标建议终止。
func TestPOSubstitutionAuto(t *testing.T) {
	f := newFx(t)
	id, it, lid := f.livePO()
	f.consume(id, it.ID, lid, 100_000_000, 25_000_000) // 200 元
	f.clk.Advance(time.Minute)
	// 上架验真失败不算（trigger 1）；例行抽检身份组失败算
	for _, trig := range []int{1, 2} {
		f.exec(`INSERT INTO verification_reports (id, listing_id, trigger, items, verdict, state, started_at, finished_at)
			VALUES ($1, $2, $3, '{"groups":{"identity":{"status":"fail"}}}', 2, 3, $4, $4)`, ids.New(), f.open, trig, f.clk.Now())
	}
	res, err := f.s.RunMonitor(f.ctx)
	if err != nil || res.DeductionsAuto != 1 {
		t.Fatalf("auto %+v %v", res, err)
	}
	if res, _ := f.s.RunMonitor(f.ctx); res.DeductionsAuto != 0 {
		t.Fatalf("duplicated %+v", res)
	}
	did := f.scalar(`SELECT id FROM po_deductions WHERE po_id = $1`, id)
	d := f.ded(did)
	if !d.Auto || d.Rule != enum.PODedSubstitution || d.Amount != 200_000_000 || d.Status != enum.PODedPendingReview || d.SourceReportID == nil {
		t.Fatalf("auto deduction %+v", d)
	}
	f.call(f.s.handleDeductionReview, "POST", `{"approve":true}`, &f.fin, 0, dv(did))
	f.clk.Advance(8 * 24 * time.Hour)
	if res, err := f.s.RunMonitor(f.ctx); err != nil || res.DeductionsEffective != 1 {
		t.Fatalf("effective %+v %v", res, err)
	}
	p := f.po(id)
	if p.PrepayBalance != 500_000_000 || p.TerminateSuggestedAt == nil {
		t.Fatalf("after substitution %+v", p)
	}
	f.invariantsOK()
}
