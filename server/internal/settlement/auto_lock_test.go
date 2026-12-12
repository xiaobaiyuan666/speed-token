package settlement

import (
	"context"
	"encoding/json"
	"testing"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func (k *kit) confirmedStatement(gross int64) (seller int64, st *Statement) {
	k.t.Helper()
	seller = k.user(enum.KYCIndividual, "s"+ids.Encode(ids.New()), true)
	buyer := k.user(enum.KYCIndividual, "b"+ids.Encode(ids.New()), false)
	k.deal(seller, buyer, gross, bj(2026, 10, 3, 1))
	k.post()
	k.clk.Set(bj(2026, 11, 10, 3))
	k.release()
	if _, err := k.s.Generate(k.ctx, Period{2026, 10}, seller); err != nil {
		k.t.Fatal(err)
	}
	st = k.statementOf(seller, Period{2026, 10})
	if _, err := k.s.Confirm(k.ctx, seller, st.ID); err != nil {
		k.t.Fatal(err)
	}
	return seller, st
}

// 卖家确认后检查全过 → 系统锁定（locked_by 为空、审计 actor=系统 + 规则 + 依据、站内信）；
// 欠款、未结争议、认定程序、采购逾期只记录不拦（结算审核时再查）。规则内置，没有开关。
func TestStatementAutoLock(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	sellerA, a := k.confirmedStatement(100_000_000)
	_, b := k.confirmedStatement(80_000_000)
	k.exec(`UPDATE seller_balances SET debt = 5000000 WHERE seller_id = (SELECT seller_id FROM statements WHERE id = $1)`, b.ID)

	n, err := k.s.RunAutoLock(ctx)
	if err != nil || n != 2 {
		t.Fatalf("auto lock %d %v", n, err)
	}
	got, _ := getStmt(ctx, k.db, a.ID, false)
	if got.Status != enum.StatementLocked || got.LockedBy != nil || got.LockedAt == nil {
		t.Fatalf("A not auto locked %+v", got)
	}
	if k.int64(`SELECT count(*) FROM audit_logs WHERE action = 'statement.lock' AND object_id = $1 AND actor_type = $2 AND auto_rule = 'statement.auto_lock'
		AND auto_rule_version = 1 AND auto_basis ? 'payable_micros'`, ids.Format(ids.Statement, a.ID), enum.ActorSystem) != 1 {
		t.Fatal("auto lock audit")
	}
	if k.int64(`SELECT count(*) FROM messages WHERE user_id = $1 AND kind = $2`, sellerA, int64(notify.KindStatementLocked)) != 1 {
		t.Fatal("seller message")
	}
	d, err := k.s.statementDTO(ctx, k.db, got, true)
	if err != nil || !d.AutoLocked || d.LockedBy != nil {
		t.Fatalf("dto %+v %v", d, err)
	}
	// B：有欠款 → 只记录在 lock_check，照样锁定
	gb, _ := getStmt(ctx, k.db, b.ID, false)
	var lc map[string]any
	_ = json.Unmarshal(gb.LockCheck, &lc)
	if gb.Status != enum.StatementLocked || lc["blocked"] != nil || lc["debt_micros"] != float64(5000000) {
		t.Fatalf("B debt should be recorded only %s", gb.LockCheck)
	}
}

// 批量检查并锁定逐张返回结果；不是「已确认」的给原因。
func TestStatementBatchLock(t *testing.T) {
	k := newKit(t)
	_, a := k.confirmedStatement(100_000_000)
	_, b := k.confirmedStatement(60_000_000)
	res := k.s.BatchLock(k.ctx, 7, []int64{a.ID, b.ID, a.ID + 999})
	if len(res) != 3 || !res[0].Locked || !res[1].Locked || res[2].Locked || res[2].Reason == "" || res[0].StatementNo == "" {
		t.Fatalf("%+v", res)
	}
	res = k.s.BatchLock(k.ctx, 7, []int64{a.ID})
	if res[0].Locked || res[0].Reason == "" {
		t.Fatalf("already locked %+v", res)
	}
}
