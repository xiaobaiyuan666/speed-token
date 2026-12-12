package admin

import (
	"context"
	"testing"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/settings"
)

// 单管理员模式：开关开着时复核类设置保存即生效、遗留的待复核单发起人可以自己复核；关掉恢复两人复核。
func TestSingleAdminSettings(t *testing.T) {
	e := newEnv(t)
	a, ca := e.as(enum.RoleSuper)
	ctx := context.Background()

	// 开关关着（dbtest 默认）：复核类设置生成待复核单，发起人不能复核
	var got settingsResp
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": "buy_requires_kyc", "value": true}}, "reason": "要求实名"}, 200).decode(t, &got)
	if len(got.PendingChanges) != 1 || len(got.Applied) != 0 {
		t.Fatalf("off: %+v", got)
	}
	path := "/api/admin/settings/changes/" + got.PendingChanges[0].ID + "/review"
	if r := ca.do("POST", path, map[string]any{"approve": true}); r.Status != 403 {
		t.Fatalf("off self review %d %s", r.Status, r.Body)
	}
	var me staffDTO
	ca.expect("GET", "/api/admin/auth/me", nil, 200).decode(t, &me)
	if me.SingleAdmin == nil || *me.SingleAdmin {
		t.Fatalf("me.single_admin off %+v", me.SingleAdmin)
	}

	// 打开开关（普通设置：立即生效，不需要复核）
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": approval.Key, "value": true}}, "reason": "只有一名主管理员"}, 200).decode(t, &got)
	if len(got.Applied) != 1 || got.Applied[0] != approval.Key {
		t.Fatalf("toggle %+v", got)
	}
	if s := findSetting(t, got.Items, approval.Key); s.Group != "approval" || s.RequiresReview {
		t.Fatalf("meta %+v", s)
	}
	ca.expect("GET", "/api/admin/auth/me", nil, 200).decode(t, &me)
	if me.SingleAdmin == nil || !*me.SingleAdmin {
		t.Fatal("me.single_admin on")
	}

	// 遗留的待复核单：发起人自己复核通过，写 approval.single_admin_self 与 single_admin=true
	var done settingChangeDTO
	ca.expect("POST", path, map[string]any{"approve": true, "opinion": "自己复核"}, 200).decode(t, &done)
	if done.Status != enum.ApprovalStatus(enum.ApprovalApproved) || done.ReviewedBy == nil || *done.ReviewedBy != a.Ref {
		t.Fatalf("self review %+v", done)
	}
	if v, _ := e.d.Settings.Bool(ctx, settings.BuyRequiresKYC); !v {
		t.Fatal("not applied")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = 'buy_requires_kyc' AND after->>'rule' = 'settings.change_review'`, approval.AuditAction); n != 1 {
		t.Fatalf("self audit %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.change_approve' AND object_id = 'buy_requires_kyc' AND (after->>'single_admin')::bool`); n != 1 {
		t.Fatalf("approve audit %d", n)
	}

	// 复核类设置保存即生效：照记一张已通过的复核单（复核人 = 发起人），审计带 single_admin
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": "buy_requires_kyc", "value": false}, {"key": "min_balance", "value": 30000}}, "reason": "取消实名要求"}, 200).decode(t, &got)
	if len(got.Applied) != 2 || len(got.PendingChanges) != 0 {
		t.Fatalf("direct %+v", got)
	}
	if v, _ := e.d.Settings.Bool(ctx, settings.BuyRequiresKYC); v {
		t.Fatal("direct not applied")
	}
	if n := e.count(`SELECT count(*) FROM setting_change_requests WHERE key = 'buy_requires_kyc' AND status = $1 AND reviewed_by = requested_by`, enum.ApprovalApproved); n != 2 {
		t.Fatalf("change rows %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.update' AND object_id = 'buy_requires_kyc' AND (after->>'single_admin')::bool`); n != 1 {
		t.Fatalf("update audit %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'settings.update' AND object_id = 'min_balance' AND after ? 'single_admin'`); n != 0 {
		t.Fatalf("plain key should not carry single_admin: %d", n)
	}

	// 关掉开关：恢复两人复核
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": approval.Key, "value": false}}, "reason": "新增了第二名超管"}, 200)
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": "buy_requires_kyc", "value": true}}, "reason": "再次要求实名"}, 200).decode(t, &got)
	if len(got.PendingChanges) != 1 {
		t.Fatalf("off again %+v", got)
	}
	if r := ca.do("POST", "/api/admin/settings/changes/"+got.PendingChanges[0].ID+"/review", map[string]any{"approve": true}); r.Status != 403 {
		t.Fatalf("off again self review %d", r.Status)
	}

	// 再打开单管理员模式，遗留的待复核单不挡修改——这次修改直接生效，遗留单记为被取代（驳回），另记 approval.one_step
	dbtest.SingleAdmin(t, e.pool, true)
	ca.expect("PUT", "/api/admin/settings", map[string]any{"changes": []map[string]any{
		{"key": "buy_requires_kyc", "value": true}}, "reason": "恢复实名要求"}, 200).decode(t, &got)
	if len(got.Applied) != 1 || len(got.PendingChanges) != 0 {
		t.Fatalf("supersede %+v", got)
	}
	if n := e.count(`SELECT count(*) FROM setting_change_requests WHERE key = 'buy_requires_kyc' AND status = $1`, enum.ApprovalPending); n != 0 {
		t.Fatalf("leftover pending %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_id = 'buy_requires_kyc'`); n != 2 { // 上面那次保存即生效也记了一条
		t.Fatalf("one-step audit %d", n)
	}
}

// 后台账号：单管理员模式下建号、重置密码直接把初始密码给发起人（没有「另一位超管」可签发）。
func TestSingleAdminStaffCredential(t *testing.T) {
	e := newEnv(t)
	_, ca := e.as(enum.RoleSuper)
	dbtest.SingleAdmin(t, e.pool, true)
	var created staffWithPassword
	ca.expect("POST", "/api/admin/staff", map[string]any{"username": "fin1" + e.tag, "role": "finance"}, 201).decode(t, &created)
	if created.InitialPassword == "" || created.CredentialPending {
		t.Fatalf("single admin create %+v", created)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.create' AND (after->>'single_admin')::bool`); n != 1 {
		t.Fatalf("create audit %d", n)
	}
	dbtest.SingleAdmin(t, e.pool, false)
	var pending staffDTO
	ca.expect("POST", "/api/admin/staff", map[string]any{"username": "fin2" + e.tag, "role": "finance"}, 201).decode(t, &pending)
	if !pending.CredentialPending {
		t.Fatalf("four-eyes create %+v", pending)
	}
	if r := ca.do("POST", "/api/admin/staff/"+pending.ID+"/issue-password", map[string]any{}); r.Status != 403 {
		t.Fatalf("self issue off %d", r.Status)
	}
	// 开关打开后，开关打开前遗留的待签发账号发起人可以自己签发
	dbtest.SingleAdmin(t, e.pool, true)
	var issued staffWithPassword
	ca.expect("POST", "/api/admin/staff/"+pending.ID+"/issue-password", map[string]any{}, 200).decode(t, &issued)
	if issued.InitialPassword == "" {
		t.Fatal("issue")
	}
}

// 初始化导入：单管理员模式下同一名超管可以发起并复核；关着时 403。复核通过照样整批写入，
// 各业务表的「复核人」记为本人（原来的库 CHECK 已去掉），另写 approval.single_admin_self。
func TestSingleAdminInitImport(t *testing.T) {
	e := newEnv(t, withStorage(t))
	sup, supc := e.as(enum.RoleSuper)
	sub, err := e.submitImport(realImport(e.tag), sup.Username)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/admin/init-imports/" + sub.Ref + "/review"
	supc.expect("POST", path, map[string]any{"approve": true, "opinion": "核对无误"}, 403)

	dbtest.SingleAdmin(t, e.pool, true)
	var done initImportDTO
	supc.expect("POST", path, map[string]any{"approve": true, "opinion": "单管理员核对无误"}, 200).decode(t, &done)
	if done.Status != enum.ApprovalStatus(enum.ApprovalApproved) || done.ReviewedBy == nil || *done.ReviewedBy != sup.Ref {
		t.Fatalf("approved %+v", done)
	}
	if n := e.count(`SELECT count(*) FROM official_endpoints WHERE host = $1 AND reviewed_by = $2 AND last_requested_by = $2`,
		"dashscope-"+e.tag+".aliyuncs.com", sup.ID); n != 1 {
		t.Fatal("endpoint not written")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND after->>'rule' = 'init_import.review'
		AND (after->>'single_admin')::bool AND actor_id = $3`, approval.AuditAction, sub.Ref, sup.ID); n != 1 {
		t.Fatalf("single admin audit %d", n)
	}
}
