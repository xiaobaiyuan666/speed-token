package settlement

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/signing"
)

func (k *kit) call(h http.Handler, method, path, body string, userID int64, staff *Staff, pathVals map[string]string) *httptest.ResponseRecorder {
	k.t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	ctx := context.Background()
	if userID != 0 {
		ctx = auth.WithUser(ctx, &auth.Session{SubjectID: userID})
	}
	if staff != nil {
		ctx = auth.WithStaff(ctx, &auth.Session{SubjectID: staff.ID, Role: staff.Role})
	}
	r = r.WithContext(ctx)
	for kk, v := range pathVals {
		r.SetPathValue(kk, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestHTTPSellerFlow(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCIndividual, "s", true)
	buyer := k.user(enum.KYCIndividual, "b", false)
	k.deal(seller, buyer, 123_456_789, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	fin := &Staff{ID: 3, Role: enum.RoleFinance}

	// 出单（管理端）
	rec := k.call(httpx.Handle(k.s.handleGenerate), "POST", "/api/admin/statements/generate", `{"period":"2026-10"}`, 0, fin, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"created_count":1`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := k.call(httpx.Handle(k.s.handleGenerate), "POST", "/", `{"period":"2026-11"}`, 0, fin, nil); rec.Code != 400 {
		t.Fatalf("unfinished month: %d", rec.Code)
	}
	// 卖家列表：枚举是英文码，金额是整数微元
	rec = k.call(httpx.Handle(k.s.handleSellerStatements), "GET", "/api/console/sell/statements", "", seller, nil, nil)
	var list struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || list.Total != 1 {
		t.Fatalf("%s", rec.Body)
	}
	st := list.Items[0]
	if st["status"] != "pending_confirm" || st["payable_amount_micros"].(float64) <= 0 || st["can_request"] != false {
		t.Fatalf("%v", st)
	}
	sid := st["id"].(string)
	// 提异议必填说明
	if rec := k.call(httpx.Handle(k.s.handleSellerDispute), "POST", "/", `{"note":""}`, seller, nil, map[string]string{"id": sid}); rec.Code != 400 {
		t.Fatalf("empty note: %d", rec.Code)
	}
	rec = k.call(httpx.Handle(k.s.handleSellerDispute), "POST", "/", `{"note":"金额不对"}`, seller, nil, map[string]string{"id": sid})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"disputed"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = k.call(k.s.handleStatementAction("resolve-dispute"), "POST", "/", `{"decision":"maintain","note":"核对无误"}`, 0, fin, map[string]string{"id": sid})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"pending_confirm"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// 别人的对账单 404
	if rec := k.call(httpx.Handle(k.s.handleConfirm), "POST", "/", "", buyer, nil, map[string]string{"id": sid}); rec.Code != 404 {
		t.Fatalf("other user: %d", rec.Code)
	}
	if rec := k.call(httpx.Handle(k.s.handleConfirm), "POST", "/", "", seller, nil, map[string]string{"id": sid}); rec.Code != 200 {
		t.Fatalf("confirm %d %s", rec.Code, rec.Body)
	}
	rec = k.call(k.s.handleStatementAction("lock"), "POST", "/", "", 0, fin, map[string]string{"id": sid})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"locked"`) || !strings.Contains(rec.Body.String(), `"can_transfer":true`) {
		t.Fatalf("lock %d %s", rec.Code, rec.Body)
	}
	// 收款账户：户名必须与实名一致；个人只能对私（先记一条敏感个人信息单独同意）
	k.spiConsent(seller)
	rec = k.call(httpx.Handle(k.s.handleCreatePayout), "POST", "/", `{"holder_name":"别人","account_no":"6222020000001234","bank_name":"工行","account_kind":"personal"}`,
		seller, nil, nil)
	if rec.Code != 400 {
		t.Fatalf("holder mismatch: %d", rec.Code)
	}
	body := `{"holder_name":"` + k.name(seller) + `","account_no":"6222020000001234","bank_name":"工行","account_kind":"corporate"}`
	if rec := k.call(httpx.Handle(k.s.handleCreatePayout), "POST", "/", body, seller, nil, nil); rec.Code != 400 {
		t.Fatalf("individual corporate: %d", rec.Code)
	}
	body = strings.Replace(body, "corporate", "personal", 1)
	rec = k.call(httpx.Handle(k.s.handleCreatePayout), "POST", "/", body, seller, nil, nil)
	if rec.Code != 201 || strings.Contains(rec.Body.String(), "6222020000001234") || !strings.Contains(rec.Body.String(), `"account_no_tail":"1234"`) {
		t.Fatalf("create payout %d %s", rec.Code, rec.Body)
	}
	var acc map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &acc)
	// 个人卖家发起结算申请：403 individual_settlement_disabled
	rec = k.call(httpx.Handle(k.s.handleCreateRequest), "POST", "/", `{"statement_ids":["`+sid+`"],"payout_account_id":"`+acc["id"].(string)+`"}`, seller, nil, nil)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"code":"individual_settlement_disabled"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// 台账：带余额与随时转上限；空筛选返回 []
	rec = k.call(httpx.Handle(k.s.handleLedger), "GET", "/api/console/sell/ledger?account=transferred", "", seller, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"items":[]`) || !strings.Contains(rec.Body.String(), `"balances":`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = k.call(httpx.Handle(k.s.handleLedger), "GET", "/api/console/sell/ledger?account=payable", "", seller, nil, nil)
	if !strings.Contains(rec.Body.String(), `"type":"release"`) || !strings.Contains(rec.Body.String(), `"ref_type":"post_batch"`) {
		t.Fatalf("%s", rec.Body)
	}
	if rec := k.call(httpx.Handle(k.s.handleLedger), "GET", "/?account=bogus", "", seller, nil, nil); rec.Code != 400 {
		t.Fatal("bad enum should be 400")
	}
	// 管理端结算流水：带买家、支付来源、费率快照
	rec = k.call(httpx.Handle(k.s.handleAdminEntries), "GET", "/api/admin/settlement-entries?seller_id="+ids.Format(ids.User, seller)+"&type=deal", "", 0, fin, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"fee_rate_ppm":80000`) || !strings.Contains(rec.Body.String(), `"buyer_id":"usr_`) ||
		!strings.Contains(rec.Body.String(), `"hold_flags":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// 暂挂请求体必须带 flag
	eid := ids.Format(ids.SettlementEntry, k.int64(`SELECT id FROM settlement_entries WHERE seller_id = $1 LIMIT 1`, seller))
	if rec := k.call(k.s.handleEntryAction(ActionHold), "POST", "/", `{"reason":"x"}`, 0, fin, map[string]string{"id": eid}); rec.Code != 400 {
		t.Fatalf("flag required: %d", rec.Code)
	}
	if rec := k.call(k.s.handleEntryAction(ActionHold), "POST", "/", `{"flag":"chargeback","reason":"支付争议"}`, 0, fin, map[string]string{"id": eid}); rec.Code != 202 {
		t.Fatalf("hold request: %d", rec.Code)
	}
	// 保证金
	rec = k.call(httpx.Handle(k.s.handleDeposit), "POST", "/", `{"direction":"in","amount_micros":5000000,"note":"按协议缴纳"}`, 0, fin,
		map[string]string{"id": ids.Format(ids.User, seller)})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"deposit_micros":5000000`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	k.invariants()
}

// spiConsent 记一条收款账户场景的单独同意（当前版本、测试时钟的此刻），模拟前端弹窗点「同意」。
func (k *kit) spiConsent(userID int64) {
	k.t.Helper()
	k.exec(`INSERT INTO sensitive_pi_consents (id, user_id, scene, version, consented_at) VALUES ($1, $2, $3, $4, $5)`,
		ids.New(), userID, signing.ConsentScenePayout, signing.ConsentVersions[signing.ConsentScenePayout], k.clk.Now())
}

// 添加收款账户、修改账号信息须有敏感个人信息单独同意（未撤回、当前版本、30 分钟内）；只设默认不需要。
func TestHTTPPayoutSensitiveConsent(t *testing.T) {
	k := newKit(t)
	seller := k.user(enum.KYCIndividual, "spi", true)
	body := fmt.Sprintf(`{"holder_name":%q,"account_no":"6222020000005678","bank_name":"招商银行","account_kind":"personal"}`, k.name(seller))
	create := func() *httptest.ResponseRecorder {
		return k.call(httpx.Handle(k.s.handleCreatePayout), "POST", "/api/console/sell/payout-accounts", body, seller, nil, nil)
	}
	consent := func(ver string, at time.Time, withdrawn bool) {
		k.exec(`INSERT INTO sensitive_pi_consents (id, user_id, scene, version, consented_at, withdrawn) VALUES ($1, $2, $3, $4, $5, $6)`,
			ids.New(), seller, signing.ConsentScenePayout, ver, at, withdrawn)
	}
	wantRejected := func(rec *httptest.ResponseRecorder, why string) {
		t.Helper()
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"code":"sensitive_consent_required"`) || !strings.Contains(rec.Body.String(), `"next":"sensitive_consent"`) {
			t.Fatalf("%s: %d %s", why, rec.Code, rec.Body)
		}
	}
	cur := signing.ConsentVersions[signing.ConsentScenePayout]
	wantRejected(create(), "no consent")
	consent("spi-payout-old", k.clk.Now(), false)
	wantRejected(create(), "stale version")
	consent(cur, k.clk.Now().Add(-signing.ConsentWindow-time.Minute), false)
	wantRejected(create(), "expired consent")
	// 实名场景的同意不能用于收款账户
	k.exec(`INSERT INTO sensitive_pi_consents (id, user_id, scene, version, consented_at) VALUES ($1, $2, $3, $4, $5)`,
		ids.New(), seller, signing.ConsentSceneKYC, signing.ConsentVersions[signing.ConsentSceneKYC], k.clk.Now())
	wantRejected(create(), "other scene")
	k.clk.Advance(time.Minute) // 判定看最新一条：比上面的旧版本记录晚
	consent(cur, k.clk.Now().Add(-time.Second), false)
	rec := create()
	if rec.Code != 201 {
		t.Fatalf("with consent: %d %s", rec.Code, rec.Body)
	}
	var acc struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &acc)
	// 撤回后（最新一条 withdrawn）改账号被拒；只设默认不校验
	consent(cur, k.clk.Now(), true)
	upd := func(b string) *httptest.ResponseRecorder {
		return k.call(httpx.Handle(k.s.handleUpdatePayout), "PATCH", "/", b, seller, nil, map[string]string{"id": acc.ID})
	}
	wantRejected(upd(`{"account_no":"6222020000009999"}`), "withdrawn")
	if rec := upd(`{"is_default":true}`); rec.Code != 200 {
		t.Fatalf("set default: %d %s", rec.Code, rec.Body)
	}
	k.clk.Advance(time.Second)
	consent(cur, k.clk.Now(), false)
	if rec := upd(`{"account_no":"6222020000009999"}`); rec.Code != 200 {
		t.Fatalf("update with consent: %d %s", rec.Code, rec.Body)
	}
}
