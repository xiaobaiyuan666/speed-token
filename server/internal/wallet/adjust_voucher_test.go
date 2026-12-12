package wallet

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/platform/httpx"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 调账凭证（后台上传的文件，0–3 个），旧调用不带凭证照常。
func TestAdjustmentVoucherKeys(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	fin := ids.New()
	for _, k := range []string{"payout_voucher/a.pdf", "payout_voucher/b.pdf"} {
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, $2, 4, 2, $3, 'application/pdf', 1, 'x')`,
			ids.New(), k, fin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256) VALUES ($1, 'evidence/u.png', 5, 1, $2, 'image/png', 1, 'x')`,
		ids.New(), uid); err != nil {
		t.Fatal(err)
	}
	base := Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: 1_000_000, Reason: "补偿", ApplicantID: fin}
	bad := base
	bad.VoucherKeys = []string{"evidence/u.png"} // 用户上传的文件不能当调账凭证
	if _, err := CreateAdjustment(f.ctx, f.d, bad); err == nil {
		t.Fatal("user file must be rejected")
	}
	bad.VoucherKeys = []string{"a", "b", "c", "d"}
	if _, err := CreateAdjustment(f.ctx, f.d, bad); err == nil {
		t.Fatal("more than 3 must be rejected")
	}
	ok := base
	ok.VoucherKeys = []string{"payout_voucher/a.pdf", " payout_voucher/b.pdf", "payout_voucher/a.pdf"}
	a, err := CreateAdjustment(f.ctx, f.d, ok)
	if err != nil {
		t.Fatal(err)
	}
	v := viewAdjustment(a)
	if len(v.VoucherKeys) != 2 || v.VoucherKeys[1] != "payout_voucher/b.pdf" {
		t.Fatalf("keys %v", v.VoucherKeys)
	}
	got, err := scanAdj(f.pool.QueryRow(f.ctx, `SELECT `+adjCols+` FROM adjustments WHERE id = $1`, a.ID))
	if err != nil || len(got.VoucherKeys) != 2 {
		t.Fatalf("stored %v %v", got, err)
	}
	plain, err := CreateAdjustment(f.ctx, f.d, base)
	if err != nil || len(viewAdjustment(plain).VoucherKeys) != 0 {
		t.Fatalf("no vouchers %v %v", plain, err)
	}
}

// 调账单发起人、复核人显示名（display_name，未设时 username）。
func TestAdjustmentStaffNames(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	fin, sup := ids.New(), ids.New()
	f.exec(`INSERT INTO staff (id, username, password_hash, role, display_name) VALUES ($1, 'fin1', 'x', 2, '财务小李'), ($2, 'super1', 'x', 3, NULL)`, fin, sup)
	a, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: 1_000_000, Reason: "补偿", ApplicantID: fin})
	if err != nil {
		t.Fatal(err)
	}
	h := &handlers{d: f.d}
	list := func() map[string]any {
		req := httptest.NewRequest("GET", "/api/admin/adjustments", nil)
		w := httptest.NewRecorder()
		httpx.Handle(h.adminListAdjustments).ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != 200 {
			t.Fatalf("list %d %s", w.Code, w.Body)
		}
		return out["items"].([]any)[0].(map[string]any)
	}
	if it := list(); it["applicant_name"] != "财务小李" || it["reviewer_name"] != nil {
		t.Fatalf("pending names %v", it)
	}
	if _, err := ReviewAdjustment(f.ctx, f.d, a.ID, sup, false, "金额不对"); err != nil {
		t.Fatal(err)
	}
	if it := list(); it["applicant_name"] != "财务小李" || it["reviewer_name"] != "super1" {
		t.Fatalf("reviewed names %v", it)
	}
	req := httptest.NewRequest("GET", "/x", nil)
	if v := h.withNames(req, a); v.ApplicantName == nil || *v.ApplicantName != "财务小李" || v.ReviewerName != nil {
		t.Fatalf("single %+v", v)
	}
}
