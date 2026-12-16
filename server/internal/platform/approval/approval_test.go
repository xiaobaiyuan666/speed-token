package approval_test

import (
	"context"
	"errors"
	"testing"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/dbtest"
)

func TestSingleAdminSwitchDB(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	// 迁移的默认值是 true（dbtest 为了让原有测试继续验证四眼，建库后把当前值改成了 false）
	var def string
	if err := pool.QueryRow(ctx, `SELECT default_value::text FROM system_settings WHERE key = $1`, approval.Key).Scan(&def); err != nil || def != "true" {
		t.Fatalf("default %q %v", def, err)
	}
	if approval.SingleAdmin(ctx, pool) {
		t.Fatal("dbtest should turn it off")
	}
	deny := errors.New("deny")
	if err := approval.Self(ctx, pool, deny, "x.review", "thing", "thg_1"); err != deny {
		t.Fatalf("off: %v", err)
	}
	dbtest.SingleAdmin(t, pool, true)
	if !approval.SingleAdmin(ctx, pool) {
		t.Fatal("on")
	}
	if err := approval.Self(ctx, pool, deny, "x.review", "thing", "thg_1"); err != nil {
		t.Fatalf("on: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND object_type = 'thing' AND object_id = 'thg_1'
		AND (after->>'single_admin')::bool AND after->>'rule' = 'x.review'`, approval.AuditAction).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit %d %v", n, err)
	}
	// 一个人只点一次：与单管理员模式同一个开关；记一条 approval.one_step 审计
	if !approval.OneStep(ctx, pool) {
		t.Fatal("one step on")
	}
	if err := approval.RecordOneStep(ctx, pool, "x.approve", "thing", "thg_2"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1 AND object_type = 'thing' AND object_id = 'thg_2'
		AND (after->>'one_step')::bool AND after->>'rule' = 'x.approve'`, approval.OneStepAuditAction).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one step audit %d %v", n, err)
	}
	// 行缺失按默认 true；值不是布尔按 false（更严）
	if _, err := pool.Exec(ctx, `UPDATE system_settings SET value = '"yes"' WHERE key = $1`, approval.Key); err != nil {
		t.Fatal(err)
	}
	if approval.SingleAdmin(ctx, pool) || approval.OneStep(ctx, pool) {
		t.Fatal("non-bool should be false")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM system_settings WHERE key = $1`, approval.Key); err != nil {
		t.Fatal(err)
	}
	if !approval.SingleAdmin(ctx, pool) {
		t.Fatal("missing row should default true")
	}
}

// 迁移去掉了「复核人 <> 发起人」形式的库约束（改由应用层按开关判断），其他 CHECK 不动。
func TestFourEyesChecksDropped(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	var left int
	// 先限定当前测试的 schema，再读取约束定义。并行包可能正在删除自己的临时表。
	if err := pool.QueryRow(ctx, `WITH local_checks AS MATERIALIZED (
		SELECT c.oid FROM pg_constraint c JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE n.nspname = current_schema() AND c.contype = 'c'
	) SELECT count(*) FROM local_checks WHERE pg_get_constraintdef(oid) ~ '\((reviewer_id|reviewed_by|approved_by|approver_id|confirm_reviewed_by|second_reviewer_id|reviewer|proposer_id) <> '`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d four-eyes CHECK constraints left", left)
	}
	var kept int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint c JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE n.nspname = current_schema() AND c.conname = 'disputes_check'`).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("disputes buyer<>seller check must stay: %d %v", kept, err)
	}
}
