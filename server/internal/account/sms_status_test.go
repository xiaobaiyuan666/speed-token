package account

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
)

// 精简上线：生产没接短信时 GET /api/auth/sms-status 返回 available=false 与提示，
// 发码 503 sms_unavailable（不占冷却与 IP 次数）；开发环境照旧可用。
func TestSMSStatusWhenUnconfigured(t *testing.T) {
	e := newEnv(t)
	j := newJar()
	var st map[string]any
	if r := e.do(j, "GET", "/api/auth/sms-status", nil, &st); r.code != 200 || st["available"] != true || st["message"] != nil {
		t.Fatalf("开发环境 %d %v", r.code, st)
	}
	e.d.Codes = auth.NewCodes(e.d.Redis, false, "", nil, e.d.Log) // 生产、没有短信发送器
	st = nil
	if r := e.do(j, "GET", "/api/auth/sms-status", nil, &st); r.code != 200 || st["available"] != false ||
		st["message"] != "短信服务暂不可用，无法注册或使用验证码登录" {
		t.Fatalf("没接短信 %d %v", r.code, st)
	}
	phone := randPhone()
	for _, p := range []string{"register", "login", "reset"} {
		r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": p}, nil)
		if r.code != 503 || r.ec != "sms_unavailable" || !strings.Contains(string(r.body), "短信服务暂不可用") {
			t.Fatalf("%s: %d %s %s", p, r.code, r.ec, r.body)
		}
	}
	// 没有占冷却：换回开发 Codes 后同一号码立刻能发
	e.d.Codes = auth.NewCodes(e.d.Redis, true, "000000", nil, e.d.Log)
	if r := e.do(j, "POST", "/api/auth/code", map[string]any{"phone": phone, "purpose": "register"}, nil); r.code != 200 {
		t.Fatalf("不应占冷却 %d %s", r.code, r.body)
	}
}
