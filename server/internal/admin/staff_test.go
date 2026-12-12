package admin

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
)

func TestStaffCreateAndFirstLogin(t *testing.T) {
	e := newEnv(t)
	me, sup := e.as(enum.RoleSuper)
	_, sup2 := e.as(enum.RoleSuper)
	uname := "ops." + e.tag

	// 建号不返回密码，进入「待签发」，发起人自己不能签发、任何密码都登录不了
	var created staffWithPassword
	sup.expect("POST", "/api/admin/staff", map[string]any{"username": uname, "display_name": "运营小王", "role": "ops"}, 201).decode(t, &created)
	if created.InitialPassword != "" || !created.CredentialPending || created.CredentialRequestedBy == nil || *created.CredentialRequestedBy != me.Ref ||
		!created.MustChangePassword || created.TOTPBound || created.Role != enum.StaffRole(enum.RoleOperator) || created.DisplayName != "运营小王" {
		t.Fatalf("created %+v", created)
	}
	if r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": uname, "password": pendingPasswordHash}); r.Status != 401 {
		t.Fatalf("pending login %d", r.Status)
	}
	if r := sup.do("POST", "/api/admin/staff/"+created.ID+"/issue-password", nil); r.Status != 403 {
		t.Fatalf("self issue %d %s", r.Status, r.Body)
	}
	sup2.expect("POST", "/api/admin/staff/"+created.ID+"/issue-password", nil, 200).decode(t, &created)
	if created.InitialPassword == "" || created.CredentialPending || !created.MustChangePassword {
		t.Fatalf("issued %+v", created)
	}
	// 已签发的不能再签
	sup.expect("POST", "/api/admin/staff/"+created.ID+"/issue-password", nil, 409)
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.password_issue' AND object_id = $1 AND after->>'requested_by' = $2
		AND position($3 in after::text) = 0`, created.ID, me.Ref, created.InitialPassword); n != 1 {
		t.Fatalf("issue audit %d", n)
	}
	// 重名、非法账号名、非法角色
	if r := sup.do("POST", "/api/admin/staff", map[string]any{"username": uname, "role": "ops"}); r.Status != 409 {
		t.Fatalf("dup %d", r.Status)
	}
	sup.expect("POST", "/api/admin/staff", map[string]any{"username": "1bad", "role": "ops"}, 400)
	sup.expect("POST", "/api/admin/staff", map[string]any{"username": "good" + e.tag, "role": "boss"}, 400)
	// 密码不出现在审计里
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.create' AND object_id = $1 AND position($2 in after::text) = 0`, created.ID, created.InitialPassword); n != 1 {
		t.Fatalf("create audit %d", n)
	}
	// 新账号用初始密码登录 → 进入首次绑定
	var lr loginResp
	e.client().expect("POST", "/api/admin/auth/login", map[string]string{"username": uname, "password": created.InitialPassword}, 200).decode(t, &lr)
	if lr.Status != "totp_setup_required" {
		t.Fatalf("first login %+v", lr)
	}

	var list struct {
		Items []staffDTO `json:"items"`
		Total int64      `json:"total"`
	}
	sup.expect("GET", "/api/admin/staff?role=ops&keyword="+e.tag, nil, 200).decode(t, &list)
	if list.Total != 1 || list.Items[0].Username != uname {
		t.Fatalf("list %+v", list)
	}
	sup.expect("GET", "/api/admin/staff?role=bad", nil, 400)
}

func TestStaffPatchRules(t *testing.T) {
	e := newEnv(t)
	me, sup := e.as(enum.RoleSuper)
	target, tc := e.as(enum.RoleOperator)
	tc.expect("GET", "/api/admin/auth/me", nil, 200)
	path := "/api/admin/staff/" + target.Ref

	// 敏感修改必填原因
	sup.expect("PATCH", path, map[string]any{"role": "finance"}, 400)
	sup.expect("PATCH", path, map[string]any{}, 400)
	// 改显示名不需要原因，也不注销会话
	sup.expect("PATCH", path, map[string]any{"display_name": "小李"}, 200)
	tc.expect("GET", "/api/admin/auth/me", nil, 200)
	// 改角色：会话立即失效
	var got staffDTO
	sup.expect("PATCH", path, map[string]any{"role": "finance", "reason": "调岗"}, 200).decode(t, &got)
	if got.Role != enum.StaffRole(enum.RoleFinance) || got.DisplayName != "小李" {
		t.Fatalf("patched %+v", got)
	}
	tc.expect("GET", "/api/admin/auth/me", nil, 401)

	// 不能改自己
	if r := sup.do("PATCH", "/api/admin/staff/"+me.Ref, map[string]any{"role": "ops", "reason": "x"}); r.Status != 403 {
		t.Fatalf("self role %d", r.Status)
	}
	if r := sup.do("PATCH", "/api/admin/staff/"+me.Ref, map[string]any{"status": "disabled", "reason": "x"}); r.Status != 403 {
		t.Fatalf("self disable %d", r.Status)
	}
	sup.expect("PATCH", "/api/admin/staff/stf_0000000000001", map[string]any{"display_name": "x"}, 404)

	// 重置两步验证：下次登录重新绑定
	sup.expect("PATCH", path, map[string]any{"reset_totp": true, "reason": "换手机"}, 200).decode(t, &got)
	if got.TOTPBound {
		t.Fatal("totp not reset")
	}
	if r := sup.do("PATCH", path, map[string]any{"reset_totp": true, "reason": "again"}); r.Status != 409 {
		t.Fatalf("reset unbound %d", r.Status)
	}
	// 重置密码：发起人拿不到新密码，旧密码立即失效，由另一位超管签发
	var pw staffWithPassword
	sup.expect("PATCH", path, map[string]any{"reset_password": true, "reset_totp": false, "reason": "忘记密码"}, 200).decode(t, &pw)
	if pw.InitialPassword != "" || !pw.CredentialPending || !pw.MustChangePassword {
		t.Fatalf("reset pw %+v", pw)
	}
	if r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": target.Username, "password": target.Password}); r.Status != 401 {
		t.Fatalf("old pw %d", r.Status)
	}
	if r := sup.do("POST", "/api/admin/staff/"+target.Ref+"/issue-password", nil); r.Status != 403 {
		t.Fatalf("requester issue %d", r.Status)
	}
	if r := tc.do("POST", "/api/admin/staff/"+target.Ref+"/issue-password", nil); r.Status != 401 && r.Status != 403 {
		t.Fatalf("non-super issue %d", r.Status)
	}
	_, sup2 := e.as(enum.RoleSuper)
	sup2.expect("POST", "/api/admin/staff/"+target.Ref+"/issue-password", nil, 200).decode(t, &pw)
	if pw.InitialPassword == "" || pw.CredentialPending {
		t.Fatalf("issued %+v", pw)
	}
	e.client().expect("POST", "/api/admin/auth/login", map[string]string{"username": target.Username, "password": pw.InitialPassword}, 200)

	// 停用
	sup.expect("PATCH", path, map[string]any{"status": "disabled", "reason": "离职"}, 200)
	if r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": target.Username, "password": pw.InitialPassword}); r.Status != 403 {
		t.Fatalf("disabled login %d", r.Status)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.update' AND object_id = $1`, target.Ref); n != 5 {
		t.Fatalf("update audits %d", n)
	}
}

func TestStaffKeepsOneSuper(t *testing.T) {
	e := newEnv(t)
	caller, sup := e.as(enum.RoleSuper)
	other := e.mkStaff(enum.RoleSuper, true)
	// 模拟：调用者自己已被停用（会话尚未过期），此时 other 是最后一个正常超管
	e.exec(`UPDATE staff SET status = 2 WHERE id = $1`, caller.ID)
	r := sup.do("PATCH", "/api/admin/staff/"+other.Ref, map[string]any{"role": "ops", "reason": "x"})
	if r.Status != 409 {
		t.Fatalf("last super %d %s", r.Status, r.Body)
	}
	e.exec(`UPDATE staff SET status = 1 WHERE id = $1`, caller.ID)
	sup.expect("PATCH", "/api/admin/staff/"+other.Ref, map[string]any{"role": "ops", "reason": "x"}, 200)
}

func TestStaffConcurrentDemote(t *testing.T) {
	// 两位超管同时把对方降级：最多一个成功，系统里始终留一个正常超管
	e := newEnv(t)
	a, ca := e.as(enum.RoleSuper)
	b, cb := e.as(enum.RoleSuper)
	res := make(chan int, 2)
	go func() {
		res <- ca.do("PATCH", "/api/admin/staff/"+b.Ref, map[string]any{"role": "ops", "reason": "x"}).Status
	}()
	go func() {
		res <- cb.do("PATCH", "/api/admin/staff/"+a.Ref, map[string]any{"role": "ops", "reason": "x"}).Status
	}()
	s1, s2 := <-res, <-res
	n := e.count(`SELECT count(*) FROM staff WHERE role = 3 AND status = 1`)
	if n < 1 {
		t.Fatalf("no super left (%d, %d)", s1, s2)
	}
	if s1 == 200 && s2 == 200 {
		t.Fatalf("both succeeded")
	}
	if s1 != 200 && s2 != 200 {
		t.Fatalf("neither succeeded (%d, %d)", s1, s2)
	}
}
