package gateway

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 集成修复：买家有 SETTLING（等待在途结算）的退款单时，网关拦截其全部 Key（「提交即拦截」）；进入 REVIEWING 后恢复。
func TestRefundSettlingBlocksKeys(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-refund", "ok")
	uid, secret, _ := w.buyerKey(rich, keySpec{})
	order, refund := ids.New(), ids.New()
	w.exec(`INSERT INTO recharge_orders (id, order_no, user_id, amount, channel, status) VALUES ($1, $2, $3, 1000000, 1, 2)`,
		order, ids.NewNo("RC"), uid)
	w.exec(`INSERT INTO recharge_refunds (id, refund_no, order_id, user_id, requested_amount, status, settle_wait_until)
		VALUES ($1, $2, $3, $4, 10000, $5, now() + interval '15 minutes')`, refund, ids.NewNo("RF"), order, uid, enum.RefundSettling)

	r := w.do("POST", "/v1/chat/completions", chatBody("m-refund", nil), bearer(secret))
	if r.Status != 402 || r.code() != "insufficient_balance" {
		t.Fatalf("settling refund: %d %s", r.Status, r.Body)
	}
	if n := len(w.fe.requests()); n != 0 {
		t.Fatalf("engine must not be called, got %d", n)
	}
	// 申请时已冻结申请额、不停 Key 的等待结算退款单不拦
	w.exec(`UPDATE recharge_refunds SET keys_paused = false, held_amount = 10000, hold_ref_id = $2 WHERE id = $1`, refund, ids.New())
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-refund", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("keep-keys refund should not block: %d %s", r.Status, r.Body)
	}
	w.exec(`UPDATE recharge_refunds SET status = $2, keys_paused = true WHERE id = $1`, refund, enum.RefundReviewing)
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-refund", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("after settling: %d %s", r.Status, r.Body)
	}
}
