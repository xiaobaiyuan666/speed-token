package payment

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 充值限额只读接口、对公转账的平台收款账户。
func TestRechargeLimitsAndOfflinePayee(t *testing.T) {
	f := newFx(t)
	h := &handlers{s: f.s}
	get := func(uid int64) rechargeLimits {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/console/wallet/recharge-limits", nil)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{Realm: "user", SubjectID: uid}))
		rec := httptest.NewRecorder()
		httpx.Handle(h.getRechargeLimits).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("limits %d %s", rec.Code, rec.Body)
		}
		var out rechargeLimits
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	l := get(f.user)
	if l.MinMicros != 10_000_000 || l.MaxOnlineMicros != 5_000_000_000 || !l.FirstRecharge || l.KYCType != "none" ||
		l.KYCRemainingMicros == nil || *l.KYCRemainingMicros != l.KYCRequiredAmountMicros || l.OfflinePayee != nil || l.OfflineRequiresKYC != "enterprise" {
		t.Fatalf("limits %+v", l)
	}
	f.pay(f.user, 20_000_000)
	l = get(f.user)
	if l.FirstRecharge || l.CumulativeMicros != 20_000_000 || *l.KYCRemainingMicros != l.KYCRequiredAmountMicros-20_000_000 {
		t.Fatalf("after pay %+v", l)
	}

	// 对公收款账户：迁移默认空值 → null；填写后订单响应与限额接口都带上
	ent := f.newUser("13700000009", enum.KYCEnterprise)
	if l := get(ent); l.KYCRemainingMicros != nil {
		t.Fatalf("enterprise remaining %+v", l)
	}
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 50_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	v, err := h.viewOrder(f.ctx, res.Order, "")
	if err != nil {
		t.Fatal(err)
	}
	if v.TransferRemark == nil || v.Payee != nil {
		t.Fatalf("payee should be null before configured: %+v", v)
	}
	f.exec(`UPDATE system_settings SET value = '{"name":"示例科技有限公司","bank":"示例银行北京分行","account":"1100 2200 3300"}' WHERE key = $1`, OfflinePayee)
	f.s.Settings.Invalidate()
	if v, err = h.viewOrder(f.ctx, res.Order, ""); err != nil || v.Payee == nil || v.Payee.Account != "1100 2200 3300" {
		t.Fatalf("payee %+v %v", v.Payee, err)
	}
	if l := get(ent); l.OfflinePayee == nil || l.OfflinePayee.Name != "示例科技有限公司" {
		t.Fatalf("limits payee %+v", l.OfflinePayee)
	}
}
