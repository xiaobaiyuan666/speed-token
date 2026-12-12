package dispute

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement/settletest"
)

// 自动化用例（开关在用例里显式打开；默认值见迁移 20261117100001）。

func (e *env) set(key, val string) {
	e.Exec(`UPDATE system_settings SET value = $2 WHERE key = $1`, key, val)
	e.S.Settings.Invalidate()
}

// auto 打开系统初筛（setup 里为测运营手工路径关掉了）。
func (e *env) auto() { e.d.manualTriage = false }

func (e *env) did(dto *DTO) int64 {
	id, _ := ids.Parse(ids.Dispute, dto.ID)
	return id
}

func (e *env) triage(id int64) Triage {
	var b []byte
	if err := e.DB.QueryRow(e.Ctx, `SELECT auto_triage FROM disputes WHERE id = $1`, id).Scan(&b); err != nil {
		e.T.Fatal(err)
	}
	var t Triage
	_ = json.Unmarshal(b, &t)
	return t
}

func (e *env) usage(req, set string) {
	e.Exec(`UPDATE usage_records SET `+set+` WHERE litellm_call_id = $1`, req)
}

func TestAutoRefundProvenMisbilling(t *testing.T) {
	e := setup(t)
	e.usage(e.r1, "status_code = 500")
	// 内置：自动全额退款，系统记规则与依据，计入熔断
	e.auto()
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != enum.DisputeStatus(enum.DisputeFullRefund) || d.AutoRule == nil || *d.AutoRule != ruleAutoRefund.Name || *d.RefundMicros != 10_000_000 {
		t.Fatalf("%+v", d)
	}
	if tr := e.triage(e.did(d)); tr.Suggest != "full_refund" || !tr.AllProven || tr.Action != "auto_refund" || tr.Items[0].Anomalies[0] != AnomStatus {
		t.Fatalf("triage %+v", tr)
	}
	if v := e.Int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, e.buyer); v != 10_000_000 {
		t.Fatalf("buyer refund %d", v)
	}
	if e.Int64(`SELECT count(*) FROM auto_actions WHERE rule = $1 AND breaker_group = 'dispute_refund' AND amount = 10000000 AND fund`, ruleAutoRefund.Name) != 1 {
		t.Fatal("auto action with breaker")
	}
	if e.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'dispute.auto_refund' AND auto_rule = $1 AND actor_type = $2`, ruleAutoRefund.Name, enum.ActorSystem) != 1 {
		t.Fatal("audit with rule")
	}
	if e.hold(e.e1) != 0 {
		t.Fatal("hold released")
	}
	// 卖家对自动退款 7 天内（自然日，不按 3 个工作日）可申请复核；超管认定不该退 → 平台赔付卖家，不向买家追扣
	e.Clk.Advance(6 * 24 * time.Hour)
	if _, err := e.d.RequestAppeal(e.Ctx, e.seller, e.did(d), AsSeller, "上游确实返回了内容，不该退"); err != nil {
		t.Fatal(err)
	}
	before := e.Balances(e.seller)
	d, err = e.d.AppealDecide(e.Ctx, 9, e.did(d), AppealDecideInput{Conclusion: "核实上游返回 500 前已输出内容，计费成立", Decision: "compensate_seller"})
	if err != nil || d.SellerComp == nil || *d.SellerComp <= 0 {
		t.Fatalf("%+v %v", d, err)
	}
	after := e.Balances(e.seller)
	if after.Payable-before.Payable != *d.SellerComp {
		t.Fatalf("compensation to payable: %+v → %+v", before, after)
	}
	if e.Int64(`SELECT count(*) FROM settlement_entries WHERE type = $1 AND seller_id = $2`, enum.EntryCompensation, e.seller) != 1 {
		t.Fatal("compensation entry")
	}
	if v := e.Int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, e.buyer); v != 10_000_000 {
		t.Fatalf("buyer keeps refund %d", v)
	}
	e.Invariants()
}

func TestAutoRefundLimits(t *testing.T) {
	e := setup(t)
	e.auto()
	e.set("dispute_auto_refund_count_30d", "1")
	e.usage(e.r1, "status_code = 502")
	e.usage(e.r2, "status_code = 502")
	d1, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeAbnormal})
	if err != nil || d1.Status != enum.DisputeStatus(enum.DisputeFullRefund) {
		t.Fatalf("first auto %+v %v", d1, err)
	}
	// 同一买家 30 天内已到次数上限 →：带着证明转卖家回应（不留给运营）
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeAbnormal})
	if tr := e.triage(e.did(d2)); err != nil || d2.Status != enum.DisputeStatus(enum.DisputeSellerReply) || tr.Action != "forward" ||
		!strings.Contains(tr.SuggestBasis, "30 天内已自动退款") {
		t.Fatalf("limit %+v %v", d2, err)
	}
	if e.Int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND body LIKE '%已证明计费异常%'`, e.seller) != 1 {
		t.Fatal("seller sees the proven evidence")
	}
	// 关联方：同一卖家的另一买家与卖家是疑似关联 → 转人工
	_, _ = e.d.Withdraw(e.Ctx, e.buyer, e.did(d2))
	e.set("dispute_auto_refund_count_30d", "10")
	a, b := min(e.buyer, e.seller), max(e.buyer, e.seller)
	e.Exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status) VALUES ($1, $2, $3, 60, 1)`, ids.New(), a, b)
	d3, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeAbnormal})
	if err != nil || d3.Status != enum.DisputeStatus(enum.DisputeOpen) || len(e.triage(e.did(d3)).ManualReasons) == 0 {
		t.Fatalf("related %+v %v", d3, err)
	}
	e.Exec(`DELETE FROM account_suspects`)
	_, _ = e.d.Withdraw(e.Ctx, e.buyer, e.did(d3))
	// 单日熔断：熔断额小于这一单 → 转人工，记熔断
	e.set("dispute_auto_refund_daily_total", "1000000")
	d4, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeAbnormal})
	if err != nil || d4.Status != enum.DisputeStatus(enum.DisputeOpen) {
		t.Fatalf("breaker %+v %v", d4, err)
	}
	if e.Int64(`SELECT count(*) FROM auto_breaker_trips WHERE breaker_group = 'dispute_refund'`) != 1 {
		t.Fatal("breaker trip")
	}
	// 熔断转人工的，当天不重判；北京时间次日重新初筛一次，熔断恢复后自动退款
	if n, err := e.d.BreakerRecheck(e.Ctx); err != nil || n != 0 {
		t.Fatalf("same day %d %v", n, err)
	}
	e.set("dispute_auto_refund_daily_total", "2000000000")
	e.Clk.Advance(24 * time.Hour)
	if n, err := e.d.BreakerRecheck(e.Ctx); err != nil || n != 1 {
		t.Fatalf("next day %d %v", n, err)
	}
	if r := mustLoad(t, e, e.did(d4)); r.Status != enum.DisputeFullRefund {
		t.Fatalf("recheck refunds %+v", r)
	}
	e.Invariants()
}

func TestAutoRefundTokenMismatchOnlyWithTokenizer(t *testing.T) {
	e := setup(t)
	e.auto()
	// 字符估算（ratio）：计费比平台计数多一倍也不能自动退，只能转卖家 / 人工
	e.usage(e.r1, "meter_in = 40, meter_out = 90, count_method = 2, in_tokens = 1000, out_tokens = 2000")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatalf("ratio %+v %v", d, err)
	}
	if tr := e.triage(e.did(d)); tr.Items[0].Anomalies[0] != AnomTokensEstim || tr.Items[0].Proven {
		t.Fatalf("%+v", tr)
	}
	// 真实分词器：超容差即证明误计费 → 自动退款
	e.usage(e.r2, "meter_in = 40, meter_out = 90, count_method = 1, in_tokens = 1000, out_tokens = 2000")
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeOvercharge})
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputeFullRefund) {
		t.Fatalf("tokenizer %+v %v", d2, err)
	}
	// 在容差内的不算
	if it := judgeItem(usageMeta{inT: 100, outT: 200, meterIn: ptr(int64(98)), meterOut: ptr(int64(199)), countMethod: ptr(enum.CountTokenizer)}, tol{50_000, 100_000, 50}); it.Proven {
		t.Fatal("within tolerance")
	}
}

func ptr[T any](v T) *T { return &v }

// 审查修复：买家中途断开（499 / client_disconnected）已转发的内容照常计费，状态码只记异常、不算证明误计费。
func TestClientDisconnectNotProven(t *testing.T) {
	st := int16(499)
	it := judgeItem(usageMeta{status: &st, clientDisconnected: true}, tol{50_000, 100_000, 50})
	if it.Proven || len(it.Anomalies) != 1 || it.Anomalies[0] != AnomStatus {
		t.Fatalf("499 must not be proven %+v", it)
	}
	st5 := int16(500)
	if it := judgeItem(usageMeta{status: &st5}, tol{50_000, 100_000, 50}); !it.Proven {
		t.Fatal("500 without forwarded content is proven")
	}
	e := setup(t)
	e.auto()
	e.usage(e.r1, "status_code = 499, client_disconnected = true")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil || d.Status == enum.DisputeStatus(enum.DisputeFullRefund) {
		t.Fatalf("must not auto refund %+v %v", d, err)
	}
	if tr := e.triage(e.did(d)); tr.AllProven || tr.Suggest == "full_refund" || tr.SuggestMicros != 0 {
		t.Fatalf("triage %+v", tr)
	}
}

func TestAutoRejectAndResubmit(t *testing.T) {
	e := setup(t)
	e.auto()
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeRejected) || d.AutoRule == nil || *d.AutoRule != ruleAutoReject.Name {
		t.Fatalf("%+v %v", d, err)
	}
	// 卖家不打扰
	if e.Int64(`SELECT count(*) FROM messages WHERE user_id = $1`, e.seller) != 0 {
		t.Fatal("seller must not be notified")
	}
	bv, _ := e.d.dto(e.Ctx, e.DB, mustLoad(t, e, e.did(d)), AsBuyer)
	if !bv.CanResubmit || !bv.CanAppeal {
		t.Fatalf("buyer can resubmit and appeal: %+v", bv)
	}
	// 重提必须带说明或材料；过了原 7 天发起窗口仍可重提（请求结束于 10-30，现在推到 11-07）
	e.Clk.Set(e.Clk.Now().Add(6 * 24 * time.Hour))
	if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, ResubmitOf: e.did(d)}); code(err) != "invalid_request" {
		t.Fatalf("need material: %v", err)
	}
	if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeQuality, Statement: "x", ResubmitOf: e.did(d)}); code(err) != "invalid_request" {
		t.Fatalf("only original requests: %v", err)
	}
	r, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "附上请求样本：同一输入复现截断", ResubmitOf: e.did(d)})
	if err != nil || r.Status != enum.DisputeStatus(enum.DisputeSellerReply) || r.ResubmitOf == nil { // 带了材料：初筛后转卖家回应
		t.Fatalf("resubmit %+v %v", r, err)
	}
	_, _ = e.d.Withdraw(e.Ctx, e.buyer, e.did(r))
	if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "再来一次", ResubmitOf: e.did(d)}); code(err) != "conflict" {
		t.Fatalf("resubmit once: %v", err)
	}
}

func TestAutoForwardAndSellerAgree(t *testing.T) {
	e := setup(t)
	e.auto()
	// 全额同意 → 直接结案
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "回答质量差"})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) || d.SellerReplyDue == nil {
		t.Fatalf("forward %+v %v", d, err)
	}
	if e.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'dispute.forward' AND auto_rule = $1`, ruleAutoForward.Name) != 1 {
		t.Fatal("forward audit")
	}
	d, err = e.d.ReplyWith(e.Ctx, e.seller, e.did(d), ReplyInput{Decision: "agree_full"})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeFullRefund) || *d.RefundMicros != 10_000_000 || d.SellerOffer == nil {
		t.Fatalf("agree full %+v %v", d, err)
	}
	// 部分同意 → 先退这部分，买家接受结案
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeQuality, Statement: "部分截断"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.ReplyWith(e.Ctx, e.seller, e.did(d2), ReplyInput{Decision: "agree_partial", RefundAmount: 5_000_000}); code(err) != "invalid_request" {
		t.Fatalf("partial must be < remaining: %v", err)
	}
	d2, err = e.d.ReplyWith(e.Ctx, e.seller, e.did(d2), ReplyInput{Decision: "agree_partial", RefundAmount: 2_000_000})
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputeArbitrating) || d2.SellerOffer == nil || d2.SellerOffer.BuyerDeadline == nil {
		t.Fatalf("partial %+v %v", d2, err)
	}
	if v := e.Int64(`SELECT cash_refundable FROM wallets WHERE user_id = $1`, e.buyer); v != 12_000_000 {
		t.Fatalf("refund so far %d", v)
	}
	if _, err := e.d.Decide(e.Ctx, 5, e.did(d2), DecideInput{Decision: "reject", Basis: "x"}); code(err) != "conflict" {
		t.Fatal("operator waits for buyer")
	}
	d2, err = e.d.RespondOffer(e.Ctx, e.buyer, e.did(d2), true)
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputePartialRefund) || *d2.RefundMicros != 2_000_000 {
		t.Fatalf("accept %+v %v", d2, err)
	}
	if e.hold(e.e2) != 0 {
		t.Fatal("hold released")
	}
	e.Invariants()
}

func TestOfferDeemedAndContest(t *testing.T) {
	e := setup(t)
	e.auto()
	d, _ := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeQuality, Statement: "质量"})
	if _, err := e.d.ReplyWith(e.Ctx, e.seller, e.did(d), ReplyInput{Decision: "agree_partial", RefundAmount: 3_000_000}); err != nil {
		t.Fatal(err)
	}
	// 不表态满 48 小时视为接受（系统自动动作）
	e.Clk.Advance(49 * time.Hour)
	if n, err := e.d.OfferDeadline(e.Ctx); err != nil || n != 1 {
		t.Fatalf("deemed %d %v", n, err)
	}
	r := mustLoad(t, e, e.did(d))
	if r.Status != enum.DisputePartialRefund || parseOffer(r.SellerOffer).BuyerResponse == nil || *parseOffer(r.SellerOffer).BuyerResponse != "deemed" {
		t.Fatalf("%+v", r)
	}
	if e.Int64(`SELECT count(*) FROM auto_actions WHERE rule = $1`, ruleOfferDeemed.Name) != 1 {
		t.Fatal("deemed auto action")
	}
	e.Invariants()
}

func TestSellerAgreeRelatedGoesManual(t *testing.T) {
	e := setup(t)
	e.auto()
	e.Exec(`INSERT INTO related_party_links (id, buyer_id, seller_id, signal, status) VALUES ($1, $2, $3, 5, 1)`, ids.New(), e.buyer, e.seller)
	d, _ := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "质量"})
	d, err := e.d.ReplyWith(e.Ctx, e.seller, e.did(d), ReplyInput{Decision: "agree_full"})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeArbitrating) || d.SellerOffer == nil || d.SellerOffer.ManualReason == nil || d.RefundMicros != nil {
		t.Fatalf("related manual %+v %v", d, err)
	}
	// 证据卡：元数据正常、买家只有陈述 → 建议驳回
	c, err := e.d.evidenceCard(e.Ctx, e.DB, mustLoad(t, e, e.did(d)))
	if err != nil || c.Suggest != "review" && c.Suggest != "reject" || len(c.Items) != 1 {
		t.Fatalf("card %+v %v", c, err)
	}
}

func TestEscalateAudit(t *testing.T) {
	e := setup(t)
	d, _ := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "x"})
	e.Clk.Advance(10 * 24 * time.Hour)
	if _, esc, err := e.d.ReplyDeadline(e.Ctx); err != nil || esc != 1 {
		t.Fatalf("%d %v", esc, err)
	}
	if e.Int64(`SELECT count(*) FROM audit_logs WHERE action = 'dispute.escalate' AND object_id = $1`, d.ID) != 1 {
		t.Fatal("escalate audit")
	}
}

// 审查修复：同一请求先被运营部分退款结案，再发起争议被系统自动退剩下的部分；
// 卖家复核后平台赔付只赔这一笔争议冲掉的卖家收入，不把上一笔裁决退的部分也算进去。
func TestCompensateOnlyThisDispute(t *testing.T) {
	e := setup(t)
	d1, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "输出截断"})
	if err != nil {
		t.Fatal(err)
	}
	id1 := e.did(d1)
	if d1.Status == enum.DisputeStatus(enum.DisputeOpen) {
		if _, err := e.d.Decide(e.Ctx, 5, id1, DecideInput{Decision: "forward", Basis: "需卖家说明"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.d.Reply(e.Ctx, e.seller, id1, "上游正常", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Decide(e.Ctx, 5, id1, DecideInput{Decision: "partial_refund", Basis: "截断部分", EvidenceRefs: []string{"status_latency"}, RefundAmount: 3_000_000}); err != nil {
		t.Fatal(err)
	}
	first := e.Int64(`SELECT reversed_income FROM dispute_items WHERE dispute_id = $1`, id1)
	if first <= 0 {
		t.Fatalf("first reversed income %d", first)
	}
	e.usage(e.r1, "status_code = 500")
	e.auto()
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputeFullRefund) || *d2.RefundMicros != 7_000_000 {
		t.Fatalf("second auto refund %+v %v", d2, err)
	}
	id2 := e.did(d2)
	second := e.Int64(`SELECT reversed_income FROM dispute_items WHERE dispute_id = $1`, id2)
	if _, err := e.d.RequestAppeal(e.Ctx, e.seller, id2, AsSeller, "不该退"); err != nil {
		t.Fatal(err)
	}
	d2, err = e.d.AppealDecide(e.Ctx, 9, id2, AppealDecideInput{Conclusion: "计费成立", Decision: "compensate_seller"})
	if err != nil || d2.SellerComp == nil {
		t.Fatalf("%+v %v", d2, err)
	}
	if *d2.SellerComp != second || second <= 0 {
		t.Fatalf("compensation %d, want only this dispute's %d (first was %d)", *d2.SellerComp, second, first)
	}
	e.Invariants()
}

// 审查修复：同一买家并发提交多笔可证明的争议，30 天自动退款次数上限仍然有效（按买家、挂牌取锁后再数）。
func TestAutoRefundCountLimitConcurrent(t *testing.T) {
	e := setup(t)
	e.auto()
	e.set("dispute_auto_refund_count_30d", "1")
	var reqs []string
	for h := 12; h < 17; h++ {
		_, _, r := e.Deal(e.seller, e.buyer, 1_000_000, settletest.BJ(2026, 10, 30, h))
		reqs = append(reqs, r)
	}
	for _, r := range reqs {
		e.usage(r, "status_code = 500")
	}
	var wg sync.WaitGroup
	for _, r := range reqs {
		wg.Add(1)
		go func(r string) {
			defer wg.Done()
			if _, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{r}, Reason: enum.DisputeOvercharge}); err != nil {
				t.Error(err)
			}
		}(r)
	}
	wg.Wait()
	if n := e.Int64(`SELECT count(*) FROM disputes WHERE buyer_id = $1 AND status = $2`, e.buyer, enum.DisputeFullRefund); n != 1 {
		t.Fatalf("auto refunds %d, want 1", n)
	}
}

// 审查修复：卖家同意部分退款、买家不接受后，证据卡的建议金额扣掉已退的部分；已退的覆盖证明金额时建议驳回剩余部分。
func TestEvidenceSuggestNetOfRefunded(t *testing.T) {
	e := setup(t)
	e.auto()
	e.usage(e.r1, "status_code = 500") // r1 ¥10 可证明，r2 ¥5 不能证明 → 建议部分退款 ¥10
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeOvercharge, Statement: "多收"})
	if err != nil {
		t.Fatal(err)
	}
	if tr := e.triage(e.did(d)); tr.Suggest != "partial_refund" || tr.SuggestMicros != 10_000_000 {
		t.Fatalf("triage %+v", tr)
	}
	if _, err := e.d.ReplyWith(e.Ctx, e.seller, e.did(d), ReplyInput{Decision: "agree_partial", RefundAmount: 4_000_000}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.RespondOffer(e.Ctx, e.buyer, e.did(d), false); err != nil {
		t.Fatal(err)
	}
	c, err := e.d.evidenceCard(e.Ctx, e.DB, mustLoad(t, e, e.did(d)))
	if err != nil || c.Suggest != "partial_refund" || c.SuggestMicros != 6_000_000 {
		t.Fatalf("card %+v %v", c, err)
	}
	// 已退覆盖证明金额 → 建议驳回剩余部分
	e.Exec(`UPDATE dispute_items SET refunded_amount = amount WHERE dispute_id = $1 AND usage_record_id = (SELECT id FROM usage_records WHERE litellm_call_id = $2)`, e.did(d), e.r1)
	if c, err = e.d.evidenceCard(e.Ctx, e.DB, mustLoad(t, e, e.did(d))); err != nil || c.Suggest != "reject" || c.SuggestMicros != 0 {
		t.Fatalf("covered %+v %v", c, err)
	}
}

// 审查修复：超管待办「争议裁决超期」的落点（escalated=active）只列还没结案的；escalated=true 仍列全部升级过的。
func TestEscalatedListActiveOnly(t *testing.T) {
	e := setup(t)
	d1, _ := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "x"})
	d2, _ := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeQuality, Statement: "y"})
	e.Exec(`UPDATE disputes SET escalated_at = now() WHERE id IN ($1, $2)`, e.did(d1), e.did(d2))
	if _, err := e.d.Withdraw(e.Ctx, e.buyer, e.did(d2)); err != nil {
		t.Fatal(err)
	}
	list := func(q string) string {
		req := httptest.NewRequest("GET", "/api/admin/disputes?"+q, nil)
		req = req.WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 9, Role: enum.RoleSuper}))
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleList(AsAdmin)).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	if b := list("escalated=active"); !strings.Contains(b, `"total":1`) || !strings.Contains(b, d1.ID) || strings.Contains(b, d2.ID) {
		t.Fatalf("active %s", b)
	}
	if b := list("escalated=true"); !strings.Contains(b, `"total":2`) {
		t.Fatalf("all escalated %s", b)
	}
}
