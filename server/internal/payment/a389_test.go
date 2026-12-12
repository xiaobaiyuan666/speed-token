package payment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/paychan"
)

// 退款详情时间线与等待期消费、标橙阈值；充值单转人工与按支付时间筛选。

func (f *fx) newStaff(name string) (int64, context.Context) {
	f.t.Helper()
	id := ids.New()
	f.exec(`INSERT INTO staff (id, username, password_hash, role) VALUES ($1, $2, 'x', $3)`, id, name, enum.RoleFinance)
	return id, auth.WithStaff(context.Background(), &auth.Session{Realm: "staff", SubjectID: id, Role: enum.RoleFinance})
}

// call 以财务身份调一个管理端 handler；path 里的 {…} 按 vals 填 PathValue。
func (f *fx) call(ctx context.Context, h httpx.HandlerFunc, method, target, body string, vals map[string]string) (int, []byte) {
	f.t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(ctx)
	for k, v := range vals {
		req.SetPathValue(k, v)
	}
	rec := httptest.NewRecorder()
	httpx.Handle(h).ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func TestRefundDetailEventsAndConsumed(t *testing.T) {
	f, st := newStubFx(t)
	h := &handlers{s: f.s}
	_, sctx := f.newStaff("fin_li")
	no := f.pay(f.user, 100_000_000)
	uctx := auth.WithUser(f.ctx, &auth.Session{Realm: "user", SubjectID: f.user})
	rf, err := f.s.ApplyRefund(uctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// 等待期间落账一笔在途消费 30 元：重算可退 70，详情里等待期消费 30 元 1 批
	f.consume(f.user, 30_000_000)
	// 时间线与等待期窗口混用应用时钟（退款单）和库时钟（流水、审计）；本机 colima 虚拟机时钟会慢几十毫秒，这里把两头钉死，避免误判
	f.exec(`UPDATE recharge_refunds SET created_at = created_at - interval '1 second' WHERE refund_no = $1`, rf.RefundNo)
	f.exec(`UPDATE recharge_orders SET paid_at = paid_at - interval '1 minute' WHERE order_no = $1`, no)
	f.settleNow()
	got := f.refund(rf.RefundNo)
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	if _, err := f.s.ApproveRefund(sctx, ids.New(), got.ID, ""); err != nil {
		t.Fatal(err)
	}
	st.set(func(c *stubChannel) {
		c.refundErr, c.refundRes = nil, paychan.RefundResult{ChannelRefundNo: "WXOK", Done: true}
	})
	if r, err := f.s.RetryRefund(sctx, ids.New(), got.ID, ""); err != nil || r.Status != enum.RefundDone {
		t.Fatalf("retry %+v %v", r, err)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge_refund.channel_failed' AND actor_type = $2`,
		rf.RefundNo, enum.ActorSystem); n != 1 {
		t.Fatalf("channel_failed audit %d", n)
	}

	get := func() refundDetailView {
		t.Helper()
		code, body := f.call(sctx, h.adminGetRefund, "GET", "/api/admin/recharge-refunds/x", "", map[string]string{"id": ids.Format(ids.RechargeRefund, got.ID)})
		if code != 200 {
			t.Fatalf("detail %d %s", code, body)
		}
		var d refundDetailView
		if err := json.Unmarshal(body, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := get()
	var kinds []string
	for _, e := range d.Events {
		kinds = append(kinds, e.Kind)
	}
	if strings.Join(kinds, ",") != "recharge,apply,settled,approve,channel_failed,retry,done" {
		t.Fatalf("events %v", kinds)
	}
	if d.Events[1].Actor != "买家" || d.Events[3].Actor != "fin_li" || d.Events[4].Actor != "系统" || d.Events[4].Detail == nil ||
		*d.Events[4].Detail != "insufficient_funds" || !strings.Contains(d.Events[6].Label, "70.00") {
		t.Fatalf("event details %+v", d.Events)
	}
	if d.ConsumedDuringWait != 30_000_000 || d.ConsumedDuringWaitN != 1 || got.SettledAt == nil || !d.ConsumedWindowEndedAt.Equal(got.SettledAt.UTC()) {
		t.Fatalf("consumed %d n=%d end=%v", d.ConsumedDuringWait, d.ConsumedDuringWaitN, d.ConsumedWindowEndedAt)
	}
	if d.Refunds30d == nil || *d.Refunds30d != 1 || d.Refunds30dWarn == nil || *d.Refunds30dWarn != 3 {
		t.Fatalf("30d %v warn %v", d.Refunds30d, d.Refunds30dWarn)
	}
	// 阈值来自系统设置 refund_frequent_30d（迁移默认 3）
	if v := f.scalar(`SELECT value::bigint FROM system_settings WHERE key = $1`, SettingRefundFrequent30d); v != 3 {
		t.Fatalf("default %d", v)
	}
	f.setSetting(SettingRefundFrequent30d, 0)
	if d := get(); *d.Refunds30dWarn != 0 {
		t.Fatalf("warn after change %d", *d.Refunds30dWarn)
	}
	// 买家端不返回阈值
	if v, err := h.viewRefund(f.ctx, got, false); err != nil || v.Refunds30dWarn != nil {
		t.Fatalf("console view %+v %v", v.Refunds30dWarn, err)
	}

	// 还在等待的：统计到现在
	u2 := f.newUser("13700000389", enum.KYCNone)
	no2 := f.pay(u2, 50_000_000)
	rf2, err := f.s.ApplyRefund(f.ctx, u2, no2, 50_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if end := consumeWindowEnd(rf2, f.clk.Now()); !end.Equal(f.clk.Now()) {
		t.Fatalf("settling end %v", end)
	}
	code, _ := f.call(sctx, h.adminGetRefund, "GET", "/x", "", map[string]string{"id": ids.Format(ids.RechargeRefund, ids.New())})
	if code != 404 {
		t.Fatalf("missing refund %d", code)
	}
}

func TestRechargeHandoffAndPaidFilter(t *testing.T) {
	f := newFx(t)
	h := &handlers{s: f.s}
	_, sctx := f.newStaff("fin_wang")
	paidNo := f.pay(f.user, 20_000_000)
	pendingNo, err := f.create(f.user, 30_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// 关单后到账的异常单
	ab, err := f.create(f.user, 40_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE recharge_orders SET status = $2, close_reason = 'expired' WHERE order_no = $1`, ab, enum.RechargeClosed)
	f.notifyPaid(ab, 40_000_000)
	if f.status(ab) != enum.RechargeAbnormal {
		t.Fatalf("not abnormal %d", f.status(ab))
	}

	handoff := func(no, body string, close bool) (int, adminOrderView) {
		t.Helper()
		code, b := f.call(sctx, h.adminHandoff(close), "POST", "/x", body, map[string]string{"order_no": no})
		var v adminOrderView
		if code == 200 {
			if err := json.Unmarshal(b, &v); err != nil {
				t.Fatal(err)
			}
		}
		return code, v
	}
	if c, _ := handoff(ab, `{"note":"  "}`, false); c != 400 {
		t.Fatalf("empty note %d", c)
	}
	if c, _ := handoff("RC_NOPE", `{"note":"x"}`, false); c != 404 {
		t.Fatalf("missing order %d", c)
	}
	c, v := handoff(ab, `{"note":"渠道查得到但用户说付了两次"}`, false)
	if c != 200 || v.Handoff == nil || v.Handoff.CreatedBy != "fin_wang" || v.Handoff.Note != "渠道查得到但用户说付了两次" || f.status(ab) != enum.RechargeAbnormal {
		t.Fatalf("handoff %d %+v status %d", c, v.Handoff, f.status(ab))
	}
	if c, _ := handoff(ab, `{"note":"再来"}`, false); c != 409 {
		t.Fatalf("second handoff %d", c)
	}
	list := func(q string) []adminOrderView {
		t.Helper()
		code, b := f.call(sctx, h.adminListOrders, "GET", "/api/admin/recharge-orders?"+q, "", nil)
		if code != 200 {
			t.Fatalf("list %s: %d %s", q, code, b)
		}
		var out struct {
			Items []adminOrderView `json:"items"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out.Items
	}
	if l := list("handoff=open"); len(l) != 1 || l[0].OrderNo != ab {
		t.Fatalf("handoff filter %+v", l)
	}
	if c, _ := f.call(sctx, h.adminListOrders, "GET", "/x?handoff=closed", "", nil); c != 400 {
		t.Fatalf("bad handoff param %d", c)
	}
	// 关闭：处理结果必填
	if c, _ := handoff(ab, `{"note":""}`, true); c != 400 {
		t.Fatalf("close empty %d", c)
	}
	if c, v := handoff(ab, `{"note":"已联系渠道核实只付了一次"}`, true); c != 200 || v.Handoff != nil {
		t.Fatalf("close %d %+v", c, v.Handoff)
	}
	if c, _ := handoff(ab, `{"note":"again"}`, true); c != 409 {
		t.Fatalf("close twice %d", c)
	}
	if l := list("handoff=open"); len(l) != 0 {
		t.Fatalf("closed still listed %+v", l)
	}
	// 再转人工，然后补单入账：系统顺手关闭
	if c, _ := handoff(ab, `{"note":"等渠道回复"}`, false); c != 200 {
		t.Fatalf("handoff again %d", c)
	}
	code, b := f.call(sctx, h.adminRepair, "POST", "/x", `{"action":"credit","note":"关单后到账补单"}`, map[string]string{"order_no": ab})
	if code != 200 {
		t.Fatalf("credit %d %s", code, b)
	}
	if n := f.scalar(`SELECT count(*) FROM recharge_order_handoffs h JOIN recharge_orders o ON o.id = h.order_id
		WHERE o.order_no = $1 AND h.closed_at IS NOT NULL AND h.closed_by IS NULL AND h.close_note LIKE '%已补单入账%'`, ab); n != 1 {
		t.Fatalf("auto close %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action LIKE 'recharge_order.handoff%'`, ab); n != 4 {
		t.Fatalf("handoff audits %d", n)
	}

	// 按支付时间筛：未支付的不出现；区间外的不出现
	now := time.Now().UTC()
	from := now.Add(-time.Hour).Format(time.RFC3339)
	to := now.Add(time.Hour).Format(time.RFC3339)
	got := map[string]bool{}
	for _, o := range list("paid_from=" + from + "&paid_to=" + to) {
		got[o.OrderNo] = true
	}
	if !got[paidNo] || !got[ab] || got[pendingNo] {
		t.Fatalf("paid range %v", got)
	}
	if l := list("paid_from=" + now.Add(2*time.Hour).Format(time.RFC3339)); len(l) != 0 {
		t.Fatalf("future paid_from %d", len(l))
	}
	if c, _ := f.call(sctx, h.adminListOrders, "GET", "/x?paid_to=yesterday", "", nil); c != 400 {
		t.Fatalf("bad paid_to %d", c)
	}
}

// 复核：原路退回发起时不关「转人工」（渠道可能失败）；退回单到「已退回」时在同一事务里关。
func TestHandoffClosesOnlyWhenReturnDone(t *testing.T) {
	f, st := newStubFx(t)
	h := &handlers{s: f.s}
	_, sctx := f.newStaff("fin_zhao")
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000) // 金额不符 → 异常
	if err := f.s.Handoff(sctx, ids.New(), no, "用户说付了 100 元"); err != nil {
		t.Fatal(err)
	}
	open := func() int64 {
		return f.scalar(`SELECT count(*) FROM recharge_order_handoffs h JOIN recharge_orders o ON o.id = h.order_id
			WHERE o.order_no = $1 AND h.closed_at IS NULL`, no)
	}
	// 渠道明确失败：退回失败转人工，转人工记录继续挂着
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	if code, b := f.call(sctx, h.adminRepair, "POST", "/x", `{"action":"return","note":"原路退"}`, map[string]string{"order_no": no}); code != 200 {
		t.Fatalf("return %d %s", code, b)
	}
	if open() != 1 {
		t.Fatal("failed return must keep handoff open")
	}
	// 结果不明：退回中，也不关
	st.set(func(c *stubChannel) { c.refundErr = errors.New("stub: context deadline exceeded") })
	if code, b := f.call(sctx, h.adminRepair, "POST", "/x", `{"action":"return","note":"重试"}`, map[string]string{"order_no": no}); code != 200 {
		t.Fatalf("retry %d %s", code, b)
	}
	if open() != 1 {
		t.Fatal("processing return must keep handoff open")
	}
	var returnNo string
	if err := f.s.DB.QueryRow(f.ctx, `SELECT r.return_no FROM recharge_returns r JOIN recharge_orders o ON o.id = r.order_id WHERE o.order_no = $1`, no).Scan(&returnNo); err != nil {
		t.Fatal(err)
	}
	// 退款回调报成功：已退回，同时关闭
	if err := f.s.CompleteRefund(f.ctx, returnNo, "WXRF389"); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeRefunded || open() != 0 {
		t.Fatalf("status %d open %d", f.status(no), open())
	}
	if n := f.scalar(`SELECT count(*) FROM recharge_order_handoffs h JOIN recharge_orders o ON o.id = h.order_id
		WHERE o.order_no = $1 AND h.closed_by IS NULL AND h.close_note LIKE '%原路退回%'`, no); n != 1 {
		t.Fatalf("auto close note %d", n)
	}
	// 回调重放：幂等，不再写审计
	if err := f.s.CompleteRefund(f.ctx, returnNo, "WXRF389"); err != nil {
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge_order.handoff_close'`, no); n != 1 {
		t.Fatalf("close audits %d", n)
	}
}
