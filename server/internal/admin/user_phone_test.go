package admin

import (
	"context"
	"net/http/httptest"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 超管协助更换手机号——运营无权、原因必填、格式 / 相同 / 被占用拒绝；成功后号码变更、会话注销、审计带原因。
func TestChangeUserPhone(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	_, sup := e.as(enum.RoleSuper)
	uid := e.mkUser("13800000701", -1)
	e.mkUser("13800000702", -1) // 占用号码
	path := "/api/admin/users/" + ids.Format(ids.User, uid) + "/phone"

	ck := httptest.NewRecorder()
	if _, err := e.d.Sessions.Create(context.Background(), ck, e.d.Sessions.User, uid, 0); err != nil {
		t.Fatal(err)
	}
	if r := ops.do("POST", path, map[string]string{"phone": "13800000703", "reason": "旧号停用"}); r.Status != 403 {
		t.Fatalf("operator %d", r.Status)
	}
	sup.expect("POST", path, map[string]string{"phone": "13800000703"}, 400)                // 原因必填
	sup.expect("POST", path, map[string]string{"phone": "123", "reason": "x"}, 400)         // 格式
	sup.expect("POST", path, map[string]string{"phone": "13800000701", "reason": "x"}, 400) // 相同
	sup.expect("POST", path, map[string]string{"phone": "13800000702", "reason": "x"}, 409) // 被占用
	var res userActionResp
	sup.expect("POST", path, map[string]string{"phone": "13800000703", "reason": "旧号停用，已核对实名"}, 200).decode(t, &res)
	if !res.Effects.SessionsRevoked {
		t.Fatalf("sessions %+v", res.Effects)
	}
	if n := e.count(`SELECT count(*) FROM users WHERE id = $1 AND phone = '13800000703'`, uid); n != 1 {
		t.Fatal("phone not changed")
	}
	if s, _ := e.d.Sessions.Load(context.Background(), cookieReq(ck), e.d.Sessions.User); s != nil {
		t.Fatal("user session survived phone change")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'user.phone_change_by_staff' AND after->>'reason' = '旧号停用，已核对实名' AND actor_type = 2`); n != 1 {
		t.Fatalf("audit %d", n)
	}
	e.exec(`UPDATE users SET status = 3 WHERE id = $1`, uid)
	sup.expect("POST", path, map[string]string{"phone": "13800000704", "reason": "x"}, 409) // 已注销
}
