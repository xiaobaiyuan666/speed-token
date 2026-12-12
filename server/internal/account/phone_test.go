package account

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
)

// 更换手机号——无密码先设密码、密码错、号码相同或被占用、验证码错都拒；成功后新号可登录、旧号不行、其他会话注销、记审计和风控信号。
func TestChangePhone(t *testing.T) {
	e := newEnv(t)
	oldPhone := randPhone()
	j, uid := e.register(oldPhone, "")
	newPhone := randPhone()

	if r := e.do(j, "POST", "/api/console/account/phone/code", map[string]any{"new_phone": oldPhone}, nil); r.code != 400 {
		t.Fatalf("same phone %d %s", r.code, r.body)
	}
	_, _ = e.register(randPhone(), "abc12345")
	var taken string
	_ = e.d.DB.QueryRow(e.ctx, `SELECT phone FROM users WHERE id <> $1 ORDER BY created_at DESC LIMIT 1`, uid).Scan(&taken)
	if r := e.do(j, "POST", "/api/console/account/phone/code", map[string]any{"new_phone": taken}, nil); r.code != 409 {
		t.Fatalf("taken phone %d %s", r.code, r.body)
	}
	if r := e.do(j, "POST", "/api/console/account/phone/code", map[string]any{"new_phone": newPhone}, nil); r.code != 200 {
		t.Fatalf("send code %d %s", r.code, r.body)
	}
	// 没设密码：先设密码
	if r := e.do(j, "POST", "/api/console/account/phone", map[string]any{"new_phone": newPhone, "code": "000000", "password": ""}, nil); r.code != 400 {
		t.Fatalf("no password %d %s", r.code, r.body)
	}
	if r := e.do(j, "PATCH", "/api/console/account", map[string]any{"new_password": "first123"}, nil); r.code != 200 {
		t.Fatalf("set password %d", r.code)
	}
	if r := e.do(j, "POST", "/api/console/account/phone", map[string]any{"new_phone": newPhone, "code": "000000", "password": "wrong123"}, nil); r.code != 400 {
		t.Fatalf("wrong password %d %s", r.code, r.body)
	}
	if r := e.do(j, "POST", "/api/console/account/phone", map[string]any{"new_phone": newPhone, "code": "123456", "password": "first123"}, nil); r.code < 400 {
		t.Fatalf("wrong code %d %s", r.code, r.body)
	}
	// 另一台设备的会话：换号后应失效
	other := newJar()
	var lr loginResp
	if r := e.do(other, "POST", "/api/auth/login", map[string]any{"phone": oldPhone, "password": "first123"}, &lr); r.code != 200 {
		t.Fatalf("other login %d %s", r.code, r.body)
	}
	// 验证码试错过一次，重新发一条再换
	if r := e.do(j, "POST", "/api/console/account/phone/code", map[string]any{"new_phone": newPhone}, nil); r.code != 200 && r.code != 429 {
		t.Fatalf("resend %d %s", r.code, r.body)
	}
	var a accountDTO
	if r := e.do(j, "POST", "/api/console/account/phone", map[string]any{"new_phone": newPhone, "code": "000000", "password": "first123"}, &a); r.code != 200 {
		t.Fatalf("change %d %s", r.code, r.body)
	}
	if a.Phone != newPhone[:3]+"****"+newPhone[7:] {
		t.Fatalf("masked phone %q", a.Phone)
	}
	if r := e.do(j, "GET", "/api/console/account", nil, nil); r.code != 200 {
		t.Fatalf("current session kept %d", r.code)
	}
	if r := e.do(other, "GET", "/api/console/account", nil, nil); r.code != 401 {
		t.Fatalf("other session revoked %d", r.code)
	}
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": oldPhone, "password": "first123"}, nil); r.code != 401 {
		t.Fatalf("old phone login %d", r.code)
	}
	if r := e.do(newJar(), "POST", "/api/auth/login", map[string]any{"phone": newPhone, "password": "first123"}, nil); r.code != 200 {
		t.Fatalf("new phone login %d %s", r.code, r.body)
	}
	var audits, sig int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'user.phone_change' AND actor_id = $1`, uid).Scan(&audits)
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM identity_signals WHERE user_id = $1 AND kind = $2`, uid, enum.SignalPhone).Scan(&sig)
	if audits != 1 || sig < 2 {
		t.Fatalf("audit %d signals %d", audits, sig)
	}
}
