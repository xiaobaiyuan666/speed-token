package admin

import (
	"context"
	"errors"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// admin-create：建出的账号首次登录必须先绑定两步验证、须改密；审计操作人是系统（via=cli），不含密码；重名报错。
func TestCreateStaffCLI(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	uname := "root." + e.tag
	pw := "Sup3r-secret-" + e.tag

	for _, bad := range []struct {
		in   CLIStaff
		want string
	}{
		{CLIStaff{Username: "1x", Role: enum.StaffRole(enum.RoleSuper), Password: pw}, "账号名"},
		{CLIStaff{Username: uname, Role: 9, Password: pw}, "--role"},
		{CLIStaff{Username: uname, Role: enum.StaffRole(enum.RoleSuper), Password: "short1"}, "至少 10 位"},
		{CLIStaff{Username: uname, Role: enum.StaffRole(enum.RoleSuper), Password: "onlyletters"}, "字母和数字"},
		{CLIStaff{Username: "abc1234567" + e.tag, Role: enum.StaffRole(enum.RoleSuper), Password: "abc1234567" + e.tag}, "不能与账号名相同"},
		{CLIStaff{Username: uname, DisplayName: strings.Repeat("名", 33), Role: enum.StaffRole(enum.RoleSuper), Password: pw}, "显示名"},
	} {
		if _, err := CreateStaffCLI(ctx, e.pool, bad.in); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%+v: want %q, got %v", bad.in.Username, bad.want, err)
		}
	}

	id, err := CreateStaffCLI(ctx, e.pool, CLIStaff{Username: " " + strings.ToUpper(uname) + " ", DisplayName: "首个超管", Role: enum.StaffRole(enum.RoleSuper), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM staff WHERE id = $1 AND username = $2 AND role = 3 AND status = 1 AND must_change_password
		AND totp_secret_enc IS NULL AND created_by IS NULL`, id, uname); n != 1 {
		t.Fatal("staff row")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.create' AND object_id = $1 AND actor_type = 3 AND actor_id IS NULL
		AND after->>'via' = 'cli' AND position($2 in after::text) = 0`, ids.Format(ids.Staff, id), pw); n != 1 {
		t.Fatal("audit")
	}
	if _, err := CreateStaffCLI(ctx, e.pool, CLIStaff{Username: uname, Role: enum.StaffRole(enum.RoleOperator), Password: pw + "x"}); !errors.Is(err, ErrStaffExists) {
		t.Fatalf("dup: %v", err)
	}

	// 首次登录：密码对 → 只返回绑定两步验证流程（复用管理端现有流程），不直接登录
	var lr loginResp
	e.client().expect("POST", "/api/admin/auth/login", map[string]string{"username": uname, "password": pw}, 200).decode(t, &lr)
	if lr.Status != "totp_setup_required" || lr.TOTPSetup == nil || lr.Staff != nil {
		t.Fatalf("first login %+v", lr)
	}
	e.client().expect("POST", "/api/admin/auth/login", map[string]string{"username": uname, "password": pw + "x"}, 401)
}
