package approval_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/wallet"
)

// Submit 两条路径：单管理员模式执行 apply 并记 approval.one_step；多人模式不执行、不记，留给第二人。
func TestSubmitBothPathsDB(t *testing.T) {
	pool := dbtest.New(t) // dbtest 建库后开关为 false（多人模式）
	ctx := context.Background()
	count := func(obj string) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND object_type = 'thing' AND object_id = $2`,
			approval.OneStepAuditAction, obj).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ran := 0
	apply := func() error { ran++; return nil }
	applied, err := approval.Submit(ctx, pool, "x.review", "thing", "thg_m", apply)
	if err != nil || applied || ran != 0 || count("thg_m") != 0 {
		t.Fatalf("multi: applied=%v ran=%d err=%v audit=%d", applied, ran, err, count("thg_m"))
	}
	dbtest.SingleAdmin(t, pool, true)
	applied, err = approval.Submit(ctx, pool, "x.review", "thing", "thg_s", apply)
	if err != nil || !applied || ran != 1 || count("thg_s") != 1 {
		t.Fatalf("single: applied=%v ran=%d err=%v audit=%d", applied, ran, err, count("thg_s"))
	}
	// apply 失败：原样返回，不记 one_step
	boom := errors.New("boom")
	applied, err = approval.Submit(ctx, pool, "x.review", "thing", "thg_f", func() error { return boom })
	if err != boom || applied || count("thg_f") != 0 {
		t.Fatalf("apply error: applied=%v err=%v audit=%d", applied, err, count("thg_f"))
	}
	// apply 可为 nil
	if applied, err = approval.Submit(ctx, pool, "x.review", "thing", "thg_n", nil); err != nil || !applied || count("thg_n") != 1 {
		t.Fatalf("nil apply: %v %v", applied, err)
	}
}

// 四眼路径端到端（多人模式，保留的两步）：以调账为例——发起后停在待复核、钱不动；
// 发起人自己复核被拒；另一人复核通过才记账，不记 approval.one_step / approval.single_admin_self。
func TestFourEyesEndToEndDB(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	dbtest.SingleAdmin(t, pool, false)
	d := wallet.Deps{DB: pool, Settings: settings.New(pool), Clock: clock.NewFake(time.Now().UTC()), SyncThreshold: wallet.DefaultSyncThreshold}
	uid := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, phone) VALUES ($1, '13900009901')`, uid); err != nil {
		t.Fatal(err)
	}
	applicant, reviewer := ids.New(), ids.New()
	gift := func() int64 {
		var g int64
		if err := pool.QueryRow(ctx, `SELECT COALESCE((SELECT gift FROM wallets WHERE user_id = $1), 0)`, uid).Scan(&g); err != nil {
			t.Fatal(err)
		}
		return g
	}

	a, err := wallet.CreateAdjustment(ctx, d, wallet.Adjustment{TargetType: enum.AdjustWallet, TargetID: uid, Ledger: enum.LedgerGift,
		Amount: 3_000_000, Reason: "补偿", ApplicantID: applicant})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != enum.ApprovalPending || a.ReviewerID != nil || gift() != 0 {
		t.Fatalf("submit should stay pending: %+v gift=%d", a, gift())
	}

	// 发起人不能自审
	if _, err := wallet.ReviewAdjustment(ctx, d, a.ID, applicant, true, ""); httpx.AsError(err).Code != httpx.CodeForbidden {
		t.Fatalf("self review: %v", err)
	}
	if gift() != 0 {
		t.Fatalf("self review must not post: gift=%d", gift())
	}

	// 第二人复核生效
	got, err := wallet.ReviewAdjustment(ctx, d, a.ID, reviewer, true, "核对无误")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != enum.ApprovalApproved || got.ReviewerID == nil || *got.ReviewerID != reviewer || gift() != 3_000_000 {
		t.Fatalf("second review: %+v gift=%d", got, gift())
	}
	// 已处理的不能再复核
	if _, err := wallet.ReviewAdjustment(ctx, d, a.ID, reviewer, true, ""); httpx.AsError(err).Code != httpx.CodeConflict {
		t.Fatalf("double review: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action IN ($1, $2) AND object_id = $3`,
		approval.OneStepAuditAction, approval.AuditAction, ids.Format(ids.Adjustment, a.ID)).Scan(&n); err != nil || n != 0 {
		t.Fatalf("four-eyes path must not record single-admin audits: %d %v", n, err)
	}
}
