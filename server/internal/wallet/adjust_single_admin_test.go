package wallet

import (
	"errors"
	"testing"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 调账单「复核人不能是发起人」跟随单管理员模式开关；开着时同一人复核通过入账并写审计。
func TestAdjustmentSingleAdmin(t *testing.T) {
	f := newFx(t)
	uid := f.user()
	sup := ids.New()
	mk := func() *Adjustment {
		a, err := CreateAdjustment(f.ctx, f.d, Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift, Amount: 1_000_000, Reason: "补偿", ApplicantID: sup})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := mk()
	if _, err := ReviewAdjustment(f.ctx, f.d, a.ID, sup, true, ""); !forbidden(err) {
		t.Fatalf("off: want forbidden, got %v", err)
	}
	dbtest.SingleAdmin(t, f.pool, true)
	got, err := ReviewAdjustment(f.ctx, f.d, a.ID, sup, true, "单管理员复核")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.ApprovalApproved || got.ReviewerID == nil || *got.ReviewerID != sup {
		t.Fatalf("approved %+v", got)
	}
	var gift int64
	if err := f.pool.QueryRow(f.ctx, `SELECT gift FROM wallets WHERE user_id = $1`, uid).Scan(&gift); err != nil || gift != 1_000_000 {
		t.Fatalf("gift %d %v", gift, err)
	}
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND after->>'rule' = 'adjustment.review'`,
		approval.AuditAction, ids.Format(ids.Adjustment, a.ID)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit %d %v", n, err)
	}
	// 关掉恢复四眼
	dbtest.SingleAdmin(t, f.pool, false)
	b := mk()
	if _, err := ReviewAdjustment(f.ctx, f.d, b.ID, sup, false, "驳回"); !forbidden(err) {
		t.Fatalf("off again: %v", err)
	}
}

func forbidden(err error) bool {
	var he *httpx.Error
	return errors.As(err, &he) && he.Code == httpx.CodeForbidden
}
