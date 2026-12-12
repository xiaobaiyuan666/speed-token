package account

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// regDev 用指定设备标识注册（不设密码）。
func (e *env) regDev(device string) int64 {
	e.t.Helper()
	phone := randPhone()
	j := newJar()
	j.device = device
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil); r.code != 200 {
		e.t.Fatalf("code %d %s", r.code, r.body)
	}
	var lr loginResp
	if r := e.do(j, "POST", "/api/auth/register", map[string]any{"phone": phone, "code": "000000",
		"agreement_ids": []string{e.ua, e.pv}}, &lr); r.code != 201 {
		e.t.Fatalf("register %d %s", r.code, r.body)
	}
	uid, _ := ids.Parse(ids.User, lr.UserID)
	return uid
}

// trialOf 返回钱包赠送余额、可退部分与发放记录（金额、原因）。
func (e *env) trialOf(uid int64) (gift, refundable, amount int64, reason string) {
	e.t.Helper()
	var why *string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT w.gift, w.cash_refundable, g.amount, g.skip_reason FROM wallets w
		JOIN trial_credit_grants g ON g.user_id = w.user_id WHERE w.user_id = $1`, uid).Scan(&gift, &refundable, &amount, &why); err != nil {
		e.t.Fatal(err)
	}
	if why != nil {
		reason = *why
	}
	return
}

func (e *env) setSetting(key, value string) {
	e.t.Helper()
	if _, err := e.d.DB.Exec(e.ctx, `UPDATE system_settings SET value = $2::jsonb WHERE key = $1`, key, value); err != nil {
		e.t.Fatal(err)
	}
	e.d.Settings = settings.New(e.d.DB)
}

// 新用户体验额度：注册即发 ¥1 赠送余额（不进可退金额）、额度同步等引擎用户建好；
// 同设备第二次、同 IP 当天第 4 次、当天合计到顶的照常注册但不发；trial_credit_amount=0 关闭。
func TestTrialCreditOnRegister(t *testing.T) {
	e := newEnv(t)
	e.d.Settings = settings.New(e.d.DB)

	a := e.regDev("device-a-0001")
	gift, refundable, amount, reason := e.trialOf(a)
	if gift != 1_000_000 || refundable != 0 || amount != 1_000_000 || reason != "" {
		t.Fatalf("first grant gift=%d refundable=%d amount=%d reason=%q", gift, refundable, amount, reason)
	}
	var remark string
	var ref int16
	if err := e.d.DB.QueryRow(e.ctx, `SELECT remark, ref_type FROM wallet_transactions WHERE user_id = $1 AND ledger = $2 AND type = $3`,
		a, enum.LedgerGift, enum.WTxGift).Scan(&remark, &ref); err != nil || remark != "新用户体验额度" || ref != enum.RefGiftGrant {
		t.Fatalf("gift tx %q %d %v", remark, ref, err)
	}
	// user.budget 依赖 user.create（引擎用户建好后再同步额度）
	var dep, createID int64
	ext := ids.Format(ids.User, a)
	if err := e.d.DB.QueryRow(e.ctx, `SELECT COALESCE(b.depends_on, 0), c.id FROM engine_sync_tasks b JOIN engine_sync_tasks c ON c.object_id = b.object_id AND c.kind = $3
		WHERE b.kind = $1 AND b.object_id = $2`, outbox.KindUserBudget, ext, outbox.KindUserCreate).Scan(&dep, &createID); err != nil || dep != createID {
		t.Fatalf("budget task depends_on=%d create=%d err=%v", dep, createID, err)
	}

	var info struct {
		AmountMicros int64 `json:"amount_micros"`
	}
	if r := e.do(nil, "GET", "/api/auth/trial-credit", nil, &info); r.code != 200 || info.AmountMicros != 1_000_000 {
		t.Fatalf("trial-credit info %d %+v", r.code, info)
	}
	var cnt int
	if err := e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM trial_credit_grants`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("grant rows %d %v", cnt, err)
	}

	// 同一设备再注册：不发
	b := e.regDev("device-a-0001")
	if gift, _, amount, reason := e.trialOf(b); gift != 0 || amount != 0 || reason != TrialSkipDevice {
		t.Fatalf("same device gift=%d amount=%d reason=%q", gift, amount, reason)
	}
	// 同一 IP 当天第 2、3 次照发，第 4 次不发（默认 3 次）
	for _, d := range []string{"device-c-0001", "device-d-0001"} {
		if gift, _, _, _ := e.trialOf(e.regDev(d)); gift != 1_000_000 {
			t.Fatalf("%s gift=%d", d, gift)
		}
	}
	if gift, _, _, reason := e.trialOf(e.regDev("device-e-0001")); gift != 0 || reason != TrialSkipIPDaily {
		t.Fatalf("ip daily gift=%d reason=%q", gift, reason)
	}
	// IPv6 按 /64 计：同一 /64 里换个地址也算同一个 IP
	e.ip = "2001:db8::1234:5678"
	if gift, _, _, reason := e.trialOf(e.regDev("device-e-0002")); gift != 0 || reason != TrialSkipIPDaily {
		t.Fatalf("same /64 gift=%d reason=%q", gift, reason)
	}

	// 没有设备标识：不发
	if gift, _, _, reason := e.trialOf(e.regDev("")); gift != 0 || reason != TrialSkipNoDevice {
		t.Fatalf("no device gift=%d reason=%q", gift, reason)
	}

	// 全平台当天合计到顶（换一个 IP，避开单 IP 上限）
	e.ip = "2001:db9::beef:1"
	e.setSetting(settings.TrialCreditDailyTotal, "3500000")
	if gift, _, _, reason := e.trialOf(e.regDev("device-f-0001")); gift != 0 || reason != TrialSkipDailyTotal {
		t.Fatalf("daily total gift=%d reason=%q", gift, reason)
	}

	// 关闭
	e.setSetting(settings.TrialCreditDailyTotal, "300000000")
	e.setSetting(settings.TrialCreditAmount, "0")
	if gift, _, _, reason := e.trialOf(e.regDev("device-g-0001")); gift != 0 || reason != TrialSkipDisabled {
		t.Fatalf("disabled gift=%d reason=%q", gift, reason)
	}
	e.setSetting(settings.TrialCreditAmount, "1000000")
	if gift, _, _, _ := e.trialOf(e.regDev("device-h-0001")); gift != 1_000_000 {
		t.Fatalf("re-enabled gift=%d", gift)
	}
}

// 同一 /24 网段里换着地址、同一浏览器紧接着注册的账号与已领过的账号弱信号得分达到 60（网段 25 + 24 小时内 15 + UA 20 + 注册接近 10），不发；
// 同一 IPv4 地址仍交给单 IP 每天上限管（不按关联挡），换一个不相干的网段照发。
func TestTrialCreditRelatedSubnet(t *testing.T) {
	e := newEnv(t)
	e.d.Settings = settings.New(e.d.DB)
	e.ip = "198.51.100.10"
	if gift, _, _, reason := e.trialOf(e.regDev("device-r-0001")); gift != 1_000_000 {
		t.Fatalf("first gift=%d reason=%q", gift, reason)
	}
	// 同一地址第 2 次：ip_daily 还没到，照发
	if gift, _, _, reason := e.trialOf(e.regDev("device-r-0002")); gift != 1_000_000 {
		t.Fatalf("same ip gift=%d reason=%q", gift, reason)
	}
	e.ip = "198.51.100.77"
	if gift, _, _, reason := e.trialOf(e.regDev("device-r-0003")); gift != 0 || reason != TrialSkipRelated {
		t.Fatalf("same /24 gift=%d reason=%q", gift, reason)
	}
	e.ip = "203.0.113.5"
	if gift, _, _, reason := e.trialOf(e.regDev("device-r-0004")); gift != 1_000_000 {
		t.Fatalf("other network gift=%d reason=%q", gift, reason)
	}
}
