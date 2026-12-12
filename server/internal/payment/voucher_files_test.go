package payment

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 对公转账凭证最多 3 个文件（file_ids），整组替换；管理端返回 voucher_keys。
func TestOfflineVoucherFiles(t *testing.T) {
	f := newFx(t)
	h := &handlers{s: f.s}
	ent := f.newUser("13700000019", enum.KYCEnterprise)
	other := f.newUser("13700000020", enum.KYCEnterprise)
	res, err := f.s.Create(f.ctx, CreateRequest{UserID: ent, Amount: 50_000_000, Channel: enum.ChannelOffline})
	if err != nil {
		t.Fatal(err)
	}
	no := res.Order.OrderNo
	file := func(owner int64, purpose int16, key string) string {
		id := ids.New()
		f.exec(`INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, $2, $3, 1, $4, 'image/png', 1, 'x')`,
			id, key, purpose, owner)
		return ids.Format(ids.File, id)
	}
	a, b, c, d := file(ent, enum.FileTransferVchr, "transfer_voucher/a.png"), file(ent, enum.FileTransferVchr, "transfer_voucher/b.png"),
		file(ent, enum.FileTransferVchr, "transfer_voucher/c.png"), file(ent, enum.FileTransferVchr, "transfer_voucher/d.png")
	kyc := file(ent, enum.FileKYC, "kyc/x.png")
	foreign := file(other, enum.FileTransferVchr, "transfer_voucher/o.png")
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/console/wallet/recharge-orders/"+no+"/voucher", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("order_no", no)
		req = req.WithContext(auth.WithUser(req.Context(), &auth.Session{Realm: "user", SubjectID: ent}))
		rec := httptest.NewRecorder()
		httpx.Handle(h.submitVoucher).ServeHTTP(rec, req)
		return rec
	}
	for body, want := range map[string]int{
		`{}`: 400,
		`{"file_ids":["` + a + `","` + b + `","` + c + `","` + d + `"]}`: 400,
		`{"file_ids":["` + kyc + `"]}`:                                   400,
		`{"file_ids":["` + foreign + `"]}`:                               404,
		`{"file_ids":["bad"]}`:                                           400,
	} {
		if rec := post(body); rec.Code != want {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	// 旧写法 file_id 仍可用
	if rec := post(`{"file_id":"` + a + `"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"voucher_count":1`) {
		t.Fatalf("single %d %s", rec.Code, rec.Body)
	}
	rec := post(`{"file_ids":["` + b + `","` + c + `","` + b + `"]}`)
	if rec.Code != 200 {
		t.Fatalf("multi %d %s", rec.Code, rec.Body)
	}
	var v map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	if v["voucher_count"] != float64(2) || v["voucher_submitted"] != true {
		t.Fatalf("view %v", v)
	}
	o, err := getOrderByNo(f.ctx, f.s.DB, no)
	if err != nil {
		t.Fatal(err)
	}
	av, err := h.adminView(f.ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if av.VoucherKey == nil || *av.VoucherKey != "transfer_voucher/b.png" || len(av.VoucherKeys) != 2 || av.VoucherKeys[1] != "transfer_voucher/c.png" {
		t.Fatalf("admin view %+v %v", av.VoucherKey, av.VoucherKeys)
	}
}

// 退款列表带用户手机号脱敏、企业名称，可按退款单号、订单号、用户、关键字筛选。
func TestAdminRefundListFilters(t *testing.T) {
	f := newFx(t)
	h := &handlers{s: f.s}
	no := f.pay(f.user, 100_000_000)
	rf, err := f.s.ApplyRefund(f.ctx, f.user, no, 100_000_000)
	if err != nil {
		t.Fatal(err)
	}
	var phone string
	if err := f.pool.QueryRow(f.ctx, `SELECT phone FROM users WHERE id = $1`, f.user).Scan(&phone); err != nil {
		t.Fatal(err)
	}
	list := func(q string) (int, map[string]any) {
		req := httptest.NewRequest("GET", "/api/admin/recharge-refunds"+q, nil)
		req = req.WithContext(auth.WithStaff(req.Context(), &auth.Session{Realm: "staff", SubjectID: 9, Role: enum.RoleFinance}))
		rec := httptest.NewRecorder()
		httpx.Handle(h.adminListRefunds).ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	code, out := list("")
	if code != 200 || out["total"].(float64) != 1 {
		t.Fatalf("all %d %v", code, out)
	}
	it := out["items"].([]any)[0].(map[string]any)
	if pm, _ := it["user_phone_masked"].(string); !strings.Contains(pm, "****") || it["enterprise_name"] != nil {
		t.Fatalf("names %v", it)
	}
	for q, want := range map[string]float64{
		"?refund_no=" + rf.RefundNo: 1, "?refund_no=RF-none": 0, "?order_no=" + no: 1, "?order_no=RC-none": 0,
		"?user_id=" + ids.Format(ids.User, f.user): 1, "?user_id=" + ids.Format(ids.User, ids.New()): 0,
		"?keyword=" + phone: 1, "?keyword=" + phone[len(phone)-4:]: 1, "?keyword=不存在的公司": 0,
	} {
		if code, out := list(q); code != 200 || out["total"].(float64) != want {
			t.Errorf("%s: %d %v", q, code, out["total"])
		}
	}
	if code, _ := list("?user_id=bad"); code != 400 {
		t.Fatalf("bad user id %d", code)
	}
}
