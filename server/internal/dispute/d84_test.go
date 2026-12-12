package dispute

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/settlement/settletest"
)

// 平台自营卖家的争议不转卖家回应——调用记录证明的部分直接按证明金额退款；证明不了的直接进待裁决。
func TestSelfOperatedDispute(t *testing.T) {
	e := setup(t)
	e.auto()
	e.Exec(`UPDATE seller_profiles SET is_self_operated = true WHERE user_id = $1`, e.seller)
	// r1 ¥10 状态码 500 可证明、r2 ¥5 正常 → 按证明的 ¥10 部分退款，不另等卖家
	e.usage(e.r1, "status_code = 500")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1, e.r2}, Reason: enum.DisputeOvercharge, Statement: "多收"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != enum.DisputeStatus(enum.DisputePartialRefund) || d.AutoRule == nil || *d.AutoRule != ruleSelfRefund.Name ||
		d.RefundMicros == nil || *d.RefundMicros != 10_000_000 {
		t.Fatalf("self-operated partial refund %+v", d)
	}
	if e.Int64(`SELECT count(*) FROM auto_actions WHERE rule = $1 AND breaker_group = 'dispute_refund'`, ruleSelfRefund.Name) != 1 {
		t.Fatal("breaker counted")
	}
	if e.Int64(`SELECT count(*) FROM messages WHERE user_id = $1`, e.seller) != 0 {
		t.Fatal("self-operated seller is not asked to reply")
	}
	// 证明不了（质量问题）→ 直接待裁决
	_, _, r3 := e.Deal(e.seller, e.buyer, 3_000_000, settletest.BJ(2026, 10, 30, 13))
	e.Post()
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{r3}, Reason: enum.DisputeQuality, Statement: "回答质量差"})
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputeArbitrating) || d2.SellerReplyDue != nil {
		t.Fatalf("unproven goes to arbitrating %+v %v", d2, err)
	}
	if e.Int64(`SELECT count(*) FROM dispute_events WHERE dispute_id = $1 AND kind = $2`, e.did(d2), EvToArbitrate) != 1 {
		t.Fatal("to_arbitrate event")
	}
	e.Invariants()
}

// 卖家回应期届满未回应、调用记录已证明且在上限内的，按证明金额退款结案（规则 dispute.no_reply_default），
// 卖家 7 天内可申请复核；证明不了的照旧待裁决。
func TestNoReplyDefaultRefund(t *testing.T) {
	e := setup(t)
	e.auto()
	e.set("dispute_auto_refund_count_30d", "0") // 次数上限到了：初筛不直接退，带着证明转卖家回应
	e.usage(e.r1, "status_code = 500")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatalf("forward %+v %v", d, err)
	}
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r2}, Reason: enum.DisputeQuality, Statement: "质量"})
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatalf("forward unproven %+v %v", d2, err)
	}
	e.Clk.Advance(49 * time.Hour)
	if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 2 {
		t.Fatalf("moved %d %v", moved, err)
	}
	if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 1 {
		t.Fatalf("no reply default %d %v", n, err)
	}
	r := mustLoad(t, e, e.did(d))
	if r.Status != enum.DisputeFullRefund || r.AutoRule == nil || *r.AutoRule != ruleNoReply.Name || *r.Refund != 10_000_000 {
		t.Fatalf("proven no-reply refunded %+v", r)
	}
	if r2 := mustLoad(t, e, e.did(d2)); r2.Status != enum.DisputeArbitrating {
		t.Fatalf("unproven stays arbitrating %+v", r2)
	}
	// 只判一次
	if n, _ := e.d.NoReplyDefault(e.Ctx); n != 0 {
		t.Fatal("once")
	}
	// 卖家 7 天（自然日）内可申请复核
	e.Clk.Advance(6 * 24 * time.Hour)
	if _, err := e.d.RequestAppeal(e.Ctx, e.seller, e.did(d), AsSeller, "我们其实回应了邮件"); err != nil {
		t.Fatal(err)
	}
	e.Invariants()
}

// 单管理员模式下裁决超期只记超期（裁决人就是超管本人，不再「升级超管」）。
func TestEscalateSingleAdminNote(t *testing.T) {
	e := setup(t)
	dbtest.SingleAdmin(t, e.DB, true)
	d, _ := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "x"})
	e.Clk.Advance(10 * 24 * time.Hour)
	if _, esc, err := e.d.ReplyDeadline(e.Ctx); err != nil || esc != 1 {
		t.Fatalf("%d %v", esc, err)
	}
	if e.Int64(`SELECT count(*) FROM dispute_events WHERE dispute_id = $1 AND kind = $2 AND note LIKE '%已标记超期%'`, e.did(d), EvEscalated) != 1 {
		t.Fatal("single admin escalate note")
	}
}

// 卖家未回应按证明金额退款也有边界——证明金额超过「争议自动退款单笔上限」、或买卖双方是关联方的，
// 不自动退，留在待裁决由平台裁决（不能因为卖家没回应就按超限金额退，也不能让关联方借未回应倒腾资金）。
func TestNoReplyDefaultKeepsCappedAndRelated(t *testing.T) {
	e := setup(t)
	e.auto()
	// 超过单笔上限：初筛带证明转卖家回应，期限过后仍不自动退
	e.set("dispute_auto_refund_max", "5000000") // ¥5，r1 是 ¥10
	e.usage(e.r1, "status_code = 500")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeSellerReply) {
		t.Fatalf("over cap forwards %+v %v", d, err)
	}
	e.Clk.Advance(49 * time.Hour)
	if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 1 {
		t.Fatalf("moved %d %v", moved, err)
	}
	if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 0 {
		t.Fatalf("over cap must not auto refund: %d %v", n, err)
	}
	r := mustLoad(t, e, e.did(d))
	if r.Status != enum.DisputeArbitrating || r.AutoRule != nil || r.Refund != nil {
		t.Fatalf("over cap stays arbitrating %+v", r)
	}
	if e.Int64(`SELECT count(*) FROM auto_actions WHERE rule = $1`, ruleNoReply.Name) != 0 {
		t.Fatal("no no_reply_default action")
	}
	if e.Int64(`SELECT refunded_amount FROM dispute_items WHERE dispute_id = $1`, e.did(d)) != 0 {
		t.Fatal("nothing refunded")
	}

	// 关联方：初筛留给运营（不自动退），运营转卖家后期限届满仍不自动退
	e.set("dispute_auto_refund_max", "50000000")
	a, b := min(e.buyer, e.seller), max(e.buyer, e.seller)
	e.Exec(`INSERT INTO account_suspects (id, user_a, user_b, score, status) VALUES ($1, $2, $3, 60, 1)`, ids.New(), a, b)
	_, _, r2 := e.Deal(e.seller, e.buyer, 8_000_000, settletest.BJ(2026, 10, 30, 14))
	e.Post()
	e.usage(r2, "status_code = 502")
	d2, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{r2}, Reason: enum.DisputeOvercharge})
	if err != nil || d2.Status != enum.DisputeStatus(enum.DisputeOpen) || len(e.triage(e.did(d2)).ManualReasons) == 0 {
		t.Fatalf("related stays manual %+v %v", d2, err)
	}
	e.Clk.Advance(time.Minute)
	if _, err := e.d.Decide(e.Ctx, 5, e.did(d2), DecideInput{Decision: "forward", Basis: "关联方先转卖家"}); err != nil {
		t.Fatal(err)
	}
	e.Clk.Advance(49 * time.Hour)
	if moved, _, err := e.d.ReplyDeadline(e.Ctx); err != nil || moved != 1 {
		t.Fatalf("moved2 %d %v", moved, err)
	}
	if n, err := e.d.NoReplyDefault(e.Ctx); err != nil || n != 0 {
		t.Fatalf("related must not auto refund: %d %v", n, err)
	}
	if r := mustLoad(t, e, e.did(d2)); r.Status != enum.DisputeArbitrating || r.AutoRule != nil {
		t.Fatalf("related stays arbitrating %+v", r)
	}
	e.Invariants()
}

// ④：平台自营卖家、证明金额超过单笔上限的，不自动退，直接进待裁决（管理员一次裁决）；证明不了的同理。
func TestSelfOperatedOverCapGoesArbitrating(t *testing.T) {
	e := setup(t)
	e.auto()
	e.Exec(`UPDATE seller_profiles SET is_self_operated = true WHERE user_id = $1`, e.seller)
	e.set("dispute_auto_refund_max", "5000000") // ¥5，r1 是 ¥10
	e.usage(e.r1, "status_code = 500")
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeOvercharge})
	if err != nil || d.Status != enum.DisputeStatus(enum.DisputeArbitrating) {
		t.Fatalf("self-operated over cap goes arbitrating %+v %v", d, err)
	}
	if e.Int64(`SELECT refunded_amount FROM dispute_items WHERE dispute_id = $1`, e.did(d)) != 0 ||
		e.Int64(`SELECT count(*) FROM auto_actions WHERE rule = $1`, ruleSelfRefund.Name) != 0 {
		t.Fatal("over cap self-operated must not refund")
	}
	if e.Int64(`SELECT count(*) FROM messages WHERE user_id = $1`, e.seller) != 0 {
		t.Fatal("self-operated seller is not asked to reply")
	}
	e.Invariants()
}
