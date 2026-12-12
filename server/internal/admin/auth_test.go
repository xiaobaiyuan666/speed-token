package admin

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/enum"
)

func TestLoginFirstTimeBindsTOTP(t *testing.T) {
	e := newEnv(t)
	s := e.mkStaff(enum.RoleSuper, false)
	c := e.client()

	// 密码错：统一提示；st_admin_login_failed_total 加一
	failed0 := testutil.ToFloat64(loginFailedTotal)
	if r := c.do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": "wrong-pass-1"}); r.Status != 401 || r.code() != "unauthorized" {
		t.Fatalf("bad password %d %s", r.Status, r.Body)
	}
	if d := testutil.ToFloat64(loginFailedTotal) - failed0; d != 1 {
		t.Fatalf("login failed counter delta %v", d)
	}
	// 首次登录：返回绑定信息，不建会话
	var lr loginResp
	c.expect("POST", "/api/admin/auth/login", map[string]string{"username": " " + s.Username + " ", "password": s.Password}, 200).decode(t, &lr)
	if lr.Status != "totp_setup_required" || lr.TOTPSetup == nil || lr.Staff != nil || lr.TOTPSetup.Secret == "" {
		t.Fatalf("setup resp %+v", lr)
	}
	c.expect("GET", "/api/admin/auth/me", nil, 401)
	setup := *lr.TOTPSetup

	// 错误验证码不绑定
	bad := e.otp(setup.Secret, 10*time.Minute)
	if r := c.do("POST", "/api/admin/auth/totp/bind", map[string]string{"setup_token": setup.SetupToken, "otp": bad}); r.Status != 401 {
		t.Fatalf("bad bind %d %s", r.Status, r.Body)
	}
	// 正确验证码：绑定并登录
	c.expect("POST", "/api/admin/auth/totp/bind", map[string]string{"setup_token": setup.SetupToken, "otp": e.otp(setup.Secret, 0)}, 200).decode(t, &lr)
	if lr.Status != "ok" || lr.Staff == nil || !lr.Staff.TOTPBound || lr.Staff.Role != enum.StaffRole(enum.RoleSuper) {
		t.Fatalf("bind resp %+v", lr)
	}
	var me staffDTO
	c.expect("GET", "/api/admin/auth/me", nil, 200).decode(t, &me)
	if me.ID != s.Ref || !me.TOTPBound || me.LastLoginAt == nil || me.Env != "dev" {
		t.Fatalf("me %+v", me)
	}
	// 同一 setup_token 不能再用
	if r := c.do("POST", "/api/admin/auth/totp/bind", map[string]string{"setup_token": setup.SetupToken, "otp": "000000"}); r.Status != 400 && r.Status != 401 {
		t.Fatalf("reuse token %d", r.Status)
	}
	// 绑定后再登录必须带验证码；同一时间步的验证码已在绑定时用掉（防重放）
	c2 := e.client()
	if r := c2.do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password}); r.Status != 401 {
		t.Fatalf("missing otp %d %s", r.Status, r.Body)
	}
	if r := c2.do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(setup.Secret, 0)}); r.Status != 401 {
		t.Fatalf("replayed otp %d %s", r.Status, r.Body)
	}
	c2.expect("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(setup.Secret, 30*time.Second)}, 200)

	// 退出
	c.expect("POST", "/api/admin/auth/logout", nil, 200)
	c.expect("GET", "/api/admin/auth/me", nil, 401)
	c2.expect("GET", "/api/admin/auth/me", nil, 200) // 只注销本会话

	for _, a := range []string{"staff.totp_setup_start", "staff.totp_bind", "staff.login", "staff.logout", "staff.login_failed", "staff.totp_bind_failed"} {
		if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND actor_type = 2`, a, s.Ref); n == 0 {
			t.Errorf("missing audit %s", a)
		}
	}
	// 密文里不是明文
	if n := e.count(`SELECT count(*) FROM staff WHERE id = $1 AND position(convert_to($2, 'UTF8') in totp_secret_enc) > 0`, s.ID, setup.Secret); n != 0 {
		t.Fatal("totp secret stored in plaintext")
	}
}

func TestLoginReplayAndLockout(t *testing.T) {
	e := newEnv(t)
	s := e.mkStaff(enum.RoleOperator, true)
	c := e.login(s)
	c.expect("GET", "/api/admin/auth/me", nil, 200)

	// 同一验证码第二次登录：拒绝（防重放）
	r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, 0)})
	if r.Status != 401 {
		t.Fatalf("replay %d %s", r.Status, r.Body)
	}
	// 连续失败：第 5 次锁定（含上面那次重放）
	x := e.client()
	for i := 0; i < 3; i++ {
		if r := x.do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": "nope-nope-1", "otp": "123456"}); r.Status != 401 {
			t.Fatalf("fail %d: %d", i, r.Status)
		}
	}
	r = x.do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": "nope-nope-1"})
	if r.Status != 429 || r.code() != "too_many_requests" {
		t.Fatalf("lock %d %s", r.Status, r.Body)
	}
	// 锁定期间正确密码 + 正确验证码也不行
	r = x.do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, 30*time.Second)})
	if r.Status != 429 {
		t.Fatalf("locked login %d", r.Status)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.login_locked' AND object_id = $1`, s.Ref); n != 1 {
		t.Fatalf("lock audit %d", n)
	}
	// 解锁后可以登录
	e.rdb.Del(t.Context(), lockKey(s.Username))
	x.expect("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, 30*time.Second)}, 200)

	// 不存在的账号：同样的提示
	if r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": "ghost" + e.tag, "password": "whatever-1"}); r.Status != 401 || r.code() != "unauthorized" {
		t.Fatalf("ghost %d", r.Status)
	}
	// 请求体校验
	e.client().expect("POST", "/api/admin/auth/login", map[string]string{"username": ""}, 400)
}

func TestLoginDisabledStaff(t *testing.T) {
	e := newEnv(t)
	s := e.mkStaff(enum.RoleFinance, true)
	e.exec(`UPDATE staff SET status = 2 WHERE id = $1`, s.ID)
	r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, 0)})
	if r.Status != 403 || r.code() != "forbidden" {
		t.Fatalf("disabled %d %s", r.Status, r.Body)
	}
}

func TestMeInvalidatesStaleSession(t *testing.T) {
	e := newEnv(t)
	s, c := e.as(enum.RoleOperator)
	// 库里改了角色（如被超管改动）而会话里还是旧角色：会话作废
	e.exec(`UPDATE staff SET role = 2 WHERE id = $1`, s.ID)
	c.expect("GET", "/api/admin/auth/me", nil, 401)
	c.expect("GET", "/api/admin/engine/status", nil, 401) // 会话已被注销
}

func TestDevSkipTOTP(t *testing.T) {
	t.Setenv("ST_DEV_SKIP_TOTP", "1")
	if devSkipTOTP(&app.Deps{Config: &config.Config{Env: "prod"}}) {
		t.Fatal("prod must ignore ST_DEV_SKIP_TOTP")
	}
	if !devSkipTOTP(&app.Deps{Config: &config.Config{Env: "dev"}}) {
		t.Fatal("dev should honor ST_DEV_SKIP_TOTP")
	}
	t.Setenv("ST_DEV_SKIP_TOTP", "")
	if devSkipTOTP(&app.Deps{Config: &config.Config{Env: "dev"}}) {
		t.Fatal("unset")
	}

	e := newEnv(t)
	e.h.skipTOTP = true
	s := e.mkStaff(enum.RoleSuper, false) // 未绑定也能直接登录
	c := e.client()
	var lr loginResp
	c.expect("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password}, 200).decode(t, &lr)
	if lr.Status != "ok" || lr.Staff == nil || lr.Staff.TOTPBound {
		t.Fatalf("skip resp %+v", lr)
	}
	c.expect("GET", "/api/admin/settings", nil, 200)
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.login' AND after->>'totp' = 'skipped_dev'`); n != 1 {
		t.Fatalf("audit %d", n)
	}
	// 开发跳过两步验证时建号照旧直接返回初始密码（e2e 只有一位超管）
	var created staffWithPassword
	c.expect("POST", "/api/admin/staff", map[string]any{"username": "dev." + e.tag, "role": "ops"}, 201).decode(t, &created)
	if created.InitialPassword == "" || created.CredentialPending {
		t.Fatalf("dev create %+v", created)
	}
}

func TestChangePassword(t *testing.T) {
	e := newEnv(t)
	s, c := e.as(enum.RoleFinance)
	e.exec(`UPDATE staff SET must_change_password = true WHERE id = $1`, s.ID)
	other := e.client()
	other.expect("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, 30*time.Second)}, 200)

	// 初始密码会话只能看 /auth/me、改密码，其余接口 403 password_change_required
	other.expect("GET", "/api/admin/auth/me", nil, 200)
	if r := other.do("GET", "/api/admin/users", nil); r.Status != 403 || r.code() != "password_change_required" {
		t.Fatalf("restricted session %d %s", r.Status, r.Body)
	}
	c.expect("GET", "/api/admin/users", nil, 200) // 标记前建的会话不受影响（改密后旧会话照样全部注销）
	c.expect("POST", "/api/admin/auth/password", map[string]string{"current_password": "bad", "new_password": "NewPassw0rd"}, 400)
	c.expect("POST", "/api/admin/auth/password", map[string]string{"current_password": s.Password, "new_password": "short1"}, 400)
	c.expect("POST", "/api/admin/auth/password", map[string]string{"current_password": s.Password, "new_password": "onlyletterspassword"}, 400)
	c.expect("POST", "/api/admin/auth/password", map[string]string{"current_password": s.Password, "new_password": s.Password}, 400)
	var me staffDTO
	c.expect("POST", "/api/admin/auth/password", map[string]string{"current_password": s.Password, "new_password": "NewPassw0rd-x"}, 200).decode(t, &me)
	if me.MustChangePassword {
		t.Fatal("must_change_password not cleared")
	}
	c.expect("GET", "/api/admin/auth/me", nil, 200)     // 当前会话换新后仍有效
	other.expect("GET", "/api/admin/auth/me", nil, 401) // 其他会话被注销
	// 旧密码不能再登录
	if r := e.client().do("POST", "/api/admin/auth/login", map[string]string{"username": s.Username, "password": s.Password, "otp": e.otp(s.Secret, -30*time.Second)}); r.Status != 401 {
		t.Fatalf("old password %d", r.Status)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'staff.password_change' AND object_id = $1`, s.Ref); n != 1 {
		t.Fatalf("audit %d", n)
	}
}

func TestRoleGatesAndCSRF(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	_, fin := e.as(enum.RoleFinance)
	_, sup := e.as(enum.RoleSuper)
	anon := e.client()

	cases := []struct {
		c      *client
		method string
		path   string
		want   int
	}{
		{anon, "GET", "/api/admin/auth/me", 401},
		{anon, "GET", "/api/admin/settings", 401},
		{ops, "GET", "/api/admin/settings", 403},
		{fin, "GET", "/api/admin/settings", 403},
		{ops, "GET", "/api/admin/staff", 403},
		{ops, "GET", "/api/admin/audit", 403},
		{fin, "GET", "/api/admin/engine/status", 200},     // 财务只读
		{fin, "GET", "/api/admin/engine/sync-tasks", 200}, // 财务只读
		{fin, "POST", "/api/admin/engine/sync-tasks/syn_0000000000001/retry", 403},
		{ops, "GET", "/api/admin/engine/sync-tasks", 200},
		{fin, "GET", "/api/admin/users", 200},
		{ops, "GET", "/api/admin/users", 200},
		{sup, "GET", "/api/admin/users", 200},
		{sup, "GET", "/api/admin/audit", 200},
		{sup, "GET", "/api/admin/staff", 200},
		{fin, "GET", "/api/admin/seller-profile-changes", 403},
		{ops, "GET", "/api/admin/seller-profile-changes", 200},
	}
	for _, tc := range cases {
		if r := tc.c.do(tc.method, tc.path, nil); r.Status != tc.want {
			t.Errorf("%s %s: want %d got %d %s", tc.method, tc.path, tc.want, r.Status, r.Body)
		}
	}
	// 写接口缺 CSRF 头
	r := sup.do("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "x", "confirm": true}, "X-CSRF-Token", "bogus")
	if r.Status != 403 || r.code() != "csrf_failed" {
		t.Fatalf("csrf %d %s", r.Status, r.Body)
	}
	// 财务不能禁用用户、运营不能复核卖家档案
	if r := fin.do("POST", "/api/admin/users/usr_0000000000000/disable", map[string]string{"reason": "x"}); r.Status != 403 {
		t.Fatalf("finance disable %d", r.Status)
	}
	if r := ops.do("POST", "/api/admin/users/usr_0000000000000/seller-profile/review", map[string]any{"approve": true}); r.Status != 403 {
		t.Fatalf("ops review %d", r.Status)
	}
}
