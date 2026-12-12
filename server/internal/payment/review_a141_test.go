package payment

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/risk/riskcore"
)

// 异常订单发起过原路退回（退回中、退回失败）后不能再「补入账」，否则渠道之后报成功时同一笔钱既进钱包又退回买家。
func TestRepairCreditBlockedWhileReturning(t *testing.T) {
	f, st := newStubFx(t)
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000) // 金额不符 → 异常
	st.set(func(c *stubChannel) { c.refundErr = errors.New("stub: context deadline exceeded") })
	rt, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "金额不符原路退")
	if err != nil || rt.Status != ReturnProcessing {
		t.Fatalf("start %+v %v", rt, err)
	}
	if _, _, err := f.s.Repair(f.ctx, ids.New(), no, "credit", "补单"); code(err) != httpx.CodeConflict {
		t.Fatalf("credit while returning: %v", err)
	}
	// 渠道明确失败 → 退回失败，同样不能补入账（失败后渠道仍可能报成功）
	if err := f.s.failReturn(f.ctx, rt.ReturnNo, "insufficient_funds"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.Repair(f.ctx, ids.New(), no, "credit", "补单"); code(err) != httpx.CodeConflict {
		t.Fatalf("credit after failed return: %v", err)
	}
	if err := f.s.CompleteRefund(f.ctx, rt.ReturnNo, "WXRF1"); err != nil {
		t.Fatal(err)
	}
	if f.status(no) != enum.RechargeRefunded || f.wallet(f.user).CashRefundable != 0 {
		t.Fatalf("status %d wallet %d", f.status(no), f.wallet(f.user).CashRefundable)
	}
}

// 已人工登记「已在商户后台退回」后渠道又报原路退款成功 → 不静默跳过：记「疑似重复退回」告警与系统审计（每张退回单一条）。
func TestManualThenChannelSuccessFlagsDoubleReturn(t *testing.T) {
	f, st := newStubFx(t)
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000)
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	rt, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "金额不符原路退")
	if err != nil || rt.Status != ReturnFailed {
		t.Fatalf("start %+v %v", rt, err)
	}
	// 登记前查渠道：没退成功（stub 查退款返回失败）→ 允许登记
	if _, err := f.s.ManualReturn(f.ctx, ids.New(), no, 0, "已在微信商户后台全额退回", "4200009"); err != nil {
		t.Fatal(err)
	}
	if st.refundQueries != 1 {
		t.Fatalf("must query channel before manual: %d", st.refundQueries)
	}
	if err := f.s.CompleteRefund(f.ctx, rt.ReturnNo, "4200009"); err != nil { // 同一笔（登记时填的单号）：不是重复
		t.Fatal(err)
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1`, riskcore.RuleDoubleReturn); n != 0 {
		t.Fatalf("same refund no flagged %d", n)
	}
	for range 2 {
		if err := f.s.CompleteRefund(f.ctx, rt.ReturnNo, "WXRF-LATE"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM risk_events WHERE rule_code = $1 AND status = 1 AND subject_id = $2`, riskcore.RuleDoubleReturn, f.user); n != 1 {
		t.Fatalf("double return alerts %d", n)
	}
	if n := f.scalar(`SELECT count(*) FROM audit_logs WHERE object_id = $1 AND action = 'recharge_return.double_suspected' AND actor_type = $2`,
		rt.ReturnNo, enum.ActorSystem); n != 1 {
		t.Fatalf("audit %d", n)
	}
	if s := f.scalar(`SELECT status FROM recharge_returns WHERE return_no = $1`, rt.ReturnNo); int16(s) != ReturnManual {
		t.Fatalf("status %d", s)
	}
}

// 人工登记前查渠道，渠道其实已退成功 → 按成功记、拒绝登记；还在处理 → 拒绝。
func TestManualReturnChecksChannelFirst(t *testing.T) {
	f, st := newStubFx(t)
	no, err := f.create(f.user, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	f.notifyPaid(no, 60_000_000)
	st.set(func(c *stubChannel) { c.refundErr = errStubNoMoney })
	rt, err := f.s.StartAbnormalReturn(f.ctx, ids.New(), no, "金额不符原路退")
	if err != nil || rt.Status != ReturnFailed {
		t.Fatalf("start %+v %v", rt, err)
	}
	st.set(func(c *stubChannel) { c.queryErr = paychan.ErrRefundProcessing })
	if _, err := f.s.ManualReturn(f.ctx, ids.New(), no, 0, "商户后台退回", ""); code(err) != httpx.CodeConflict {
		t.Fatalf("processing: %v", err)
	}
	st.set(func(c *stubChannel) {
		c.queryErr = nil
		c.queryRes = paychan.RefundNotify{Success: true, ChannelRefundNo: "WXRF7"}
	})
	if _, err := f.s.ManualReturn(f.ctx, ids.New(), no, 0, "商户后台退回", ""); code(err) != httpx.CodeConflict {
		t.Fatalf("already done at channel: %v", err)
	}
	if s := f.scalar(`SELECT status FROM recharge_returns WHERE return_no = $1`, rt.ReturnNo); int16(s) != ReturnDone || f.status(no) != enum.RechargeRefunded {
		t.Fatalf("return %d order %d", s, f.status(no))
	}
}

// 新单校验不过（超单笔上限、要实名）时不关旧的未付单，买家手里那张还能付。
func TestSupersedeOnlyAfterNewOrderPassesChecks(t *testing.T) {
	f := newFx(t)
	a, err := f.create(f.user, 300_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.create(f.user, 6_000_000_000); code(err) != httpx.CodeInvalidRequest {
		t.Fatalf("over online max: %v", err)
	}
	if f.status(a) != enum.RechargePending {
		t.Fatal("old order must stay pending when new order is rejected")
	}
	f.setBool(settings.BuyRequiresKYC, true)
	if _, err := f.create(f.user, 100_000_000); code(err) != httpx.CodeKYCRequired {
		t.Fatalf("kyc: %v", err)
	}
	if f.status(a) != enum.RechargePending {
		t.Fatal("old order must stay pending when KYC blocks")
	}
	f.setBool(settings.BuyRequiresKYC, false)
	if _, err := f.create(f.user, 100_000_000); err != nil {
		t.Fatal(err)
	}
	if f.status(a) != enum.RechargeClosed {
		t.Fatal("superseded after new order passes")
	}
}

// 开着顶替旧单时，「未实名还可充」与可选金额同口径（旧的未付在线单不占额度）。
func TestKYCRemainingMatchesSupersede(t *testing.T) {
	f := newFx(t)
	h := &handlers{s: f.s}
	get := func() rechargeLimits {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/console/wallet/recharge-limits", nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{Realm: "user", SubjectID: f.user}))
		rec := httptest.NewRecorder()
		httpx.Handle(h.getRechargeLimits).ServeHTTP(rec, req)
		var out rechargeLimits
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return out
	}
	f.pay(f.user, 400_000_000)
	f.pay(f.user, 400_000_000)
	if _, err := f.create(f.user, 150_000_000); err != nil {
		t.Fatal(err)
	}
	l := get()
	if *l.KYCRemainingMicros != 200_000_000 || l.OnlineMaxMicros != 200_000_000 {
		t.Fatalf("supersede on: remaining %d online max %d", *l.KYCRemainingMicros, l.OnlineMaxMicros)
	}
}
