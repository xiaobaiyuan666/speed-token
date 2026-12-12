package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 买家资金与争议的员工待办：「退款需人工处理」只计系统判过、要人办的；单管理员模式下「充值单转人工」「争议裁决超期」不出现；
// 争议待办计入申请复核（breakdown.appeal）。
func TestBuyerTodosD84(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(bg, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	oid := ids.New()
	exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status) VALUES ($1, 'RC-D84-1', $2, 100000000, 1, 2)`, oid, f.buyer)
	refund := func(no string, checked bool, reason *string, retry bool) {
		t.Helper()
		var at, next any
		if checked {
			at = f.now
		}
		if retry {
			next = f.now.Add(time.Minute)
		}
		// 一张订单同一时刻只能有一张进行中的退款单（recharge_refunds_active_uq），每张退款单配一张自己的订单
		rid := ids.New()
		exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status) VALUES ($1, 'RC-'||$2, $3, 100000000, 1, 2)`, rid, no, f.buyer)
		exec(`INSERT INTO recharge_refunds (id, refund_no, order_id, user_id, requested_amount, status, settle_wait_until, auto_checked_at, manual_reason, next_retry_at,
			channel_error) VALUES ($1, $2, $3, $4, 10000000, $5, now(), $6, $7, $8, CASE WHEN $8::timestamptz IS NULL THEN NULL ELSE 'insufficient_funds' END)`,
			ids.New(), no, rid, f.buyer, enum.RefundReviewing, at, reason, next)
	}
	human := "超过系统直接退款上限"
	breaker := payment.ManualBreakerRecheck
	refund("RF-D84-1", false, nil, false)     // 系统还没判（刚进待审核）
	refund("RF-D84-2", true, &human, false)   // 要人办
	refund("RF-D84-3", true, &breaker, false) // 熔断，次日自动重判
	refund("RF-D84-4", true, nil, true)       // 排着自动重试
	refund("RF-D84-5", false, nil, false)     // 系统判了几次都出错、进待审核超过 1 小时：自动任务停摆时不能藏起来
	exec(`UPDATE recharge_refunds SET created_at = now() - interval '2 hours' WHERE refund_no = 'RF-D84-5'`)
	exec(`INSERT INTO recharge_order_handoffs (id, order_id, note, created_by) VALUES ($1, $2, '跟进', 3)`, ids.New(), oid)
	did := ids.New()
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, decision_basis, decided_at, seller_appeal, escalated_at)
		VALUES ($1, 'DP-D84-A', $2, $3, 1, $4, '证据不足', now(), '{"reason":"不服"}', now())`, did, f.buyer, f.seller, enum.DisputeRejected)
	exec(`INSERT INTO disputes (id, dispute_no, buyer_id, seller_id, reason, status, escalated_at)
		VALUES ($1, 'DP-D84-B', $2, $3, 1, $4, now())`, ids.New(), f.buyer, f.seller, enum.DisputeArbitrating)

	todos := func() map[string]map[string]any {
		r := call(t, f.h.adminTodosOnly, testfx.StaffCtx(bg, 3, enum.RoleSuper), "/api/admin/todos")
		if r.Code != 200 {
			t.Fatalf("%d %s", r.Code, r.Raw)
		}
		out := map[string]map[string]any{}
		for _, x := range r.Body["items"].([]any) {
			m := x.(map[string]any)
			out[m["type"].(string)] = m
		}
		return out
	}
	m := todos()
	if num(m["refund_reviews"]["count"]) != 2 {
		t.Fatalf("refund_reviews counts human ones + ones the job never judged (stuck > 1h): %v", m["refund_reviews"])
	}
	if m["recharge_handoffs"] == nil || m["disputes_escalated"] == nil {
		t.Fatalf("multi-staff mode keeps handoffs and escalated todos: %v", m)
	}
	d := m["disputes"]
	if num(d["count"]) != 2 || num(d["breakdown"].(map[string]any)["appeal"]) != 1 {
		t.Fatalf("disputes with appeal breakdown %v", d)
	}
	dbtest.SingleAdmin(t, p, true)
	m = todos()
	if m["recharge_handoffs"] != nil || m["disputes_escalated"] != nil {
		t.Fatalf("single admin hides handoffs / escalated: %v %v", m["recharge_handoffs"], m["disputes_escalated"])
	}
}
