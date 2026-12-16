package account

import (
	"net/http"
	"testing"
	"time"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/playground"
	"speedtoken/server/internal/stepup"
)

func TestNewDeviceVerification(t *testing.T) {
	e := newEnv(t)
	fake := clock.NewFake(time.Now().UTC().Truncate(time.Second))
	e.d.Clock = fake
	e.d.Settings = settings.New(e.d.DB)
	e.d.Codes.Cooldown = time.Millisecond
	mux := http.NewServeMux()
	Register(mux, e.d)
	apikey.Register(mux, e.d)
	playground.Register(mux, e.d)
	var code, idem string
	e.h = httpx.Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code != "" {
			r.Header.Set(stepup.CodeHeader, code)
		}
		if idem != "" {
			r.Header.Set("Idempotency-Key", idem)
		}
		mux.ServeHTTP(w, r)
	}), httpx.RequestMeta)
	const profile = "/api/console/account"
	const manual = "/api/console/buy/keys"
	const quick = "/api/console/hall/quick-buy/key"
	const pg = "/api/console/playground/key"
	const send = "/api/console/account/verification-code"
	phone := randPhone()
	first, _ := e.register(phone, "abc12345")
	j := first
	check := func(path string, data map[string]any, status int, next string) {
		t.Helper()
		method := "POST"
		if path == profile {
			method = "PATCH"
		}
		r := e.do(j, method, path, data, nil)
		if r.code != status || r.next != next {
			t.Fatalf("%s want %d/%s got %d/%s %s", path, status, next, r.code, r.next, r.body)
		}
	}
	login := func(device string) *jar {
		t.Helper()
		j = newJar()
		j.device = device
		check("/api/auth/login", map[string]any{"phone": phone, "password": "abc12345"}, 200, "")
		return j
	}
	// 默认不影响原流程。开启后，只有邮箱实际改变才验证。
	email := map[string]any{"email": "demo@example.com"}
	check(profile, email, 200, "")
	e.setSetting("new_device_verification", "true")
	check(profile, map[string]any{"nickname": "新昵称", "email": "DEMO@example.com"}, 200, "")
	check(profile, map[string]any{"nickname": "普通名称"}, 200, "")
	check(profile, map[string]any{"email": ""}, 403, "verify_email")
	change := map[string]any{"email": "new@example.com"}
	check(profile, change, 403, "verify_email")
	check(send, map[string]any{"purpose": "login"}, 400, "")
	check(send, map[string]any{"purpose": "verify_email"}, 200, "")
	code = "123456"
	check(profile, change, 400, "verify_email")
	// 同一设备再次登录仍在首次出现时间起算的窗口内，短信不能跨会话使用。
	fake.Advance(12 * time.Hour)
	second := login(first.device)
	code = "000000"
	check(profile, change, 400, "verify_email")
	j = first
	check(profile, change, 200, "")
	check(profile, map[string]any{"email": ""}, 400, "verify_email")
	code = ""
	// 首次披露在验证之前，验证失败不能提前落下同意记录。
	check(manual, map[string]any{"name": "手动"}, 400, "disclosure_ack")
	create := map[string]any{"name": "手动", "disclosure_ack": true}
	ack := map[string]any{"disclosure_ack": true}
	check(manual, create, 403, "verify_key")
	check(quick, ack, 403, "verify_key")
	check(pg, ack, 403, "verify_key")
	check(manual, map[string]any{"name": "手动"}, 400, "disclosure_ack")
	check(send, map[string]any{"purpose": "verify_key"}, 200, "")
	code = "000000"
	check(profile, map[string]any{"email": ""}, 400, "verify_email")
	idem = "device-check-request-1"
	check(manual, create, 201, "")
	code = ""
	check(manual, create, 200, "")
	idem = ""
	check(send, map[string]any{"purpose": "verify_key"}, 200, "")
	code = "000000"
	check(pg, ack, 200, "")
	code = ""
	check(pg, ack, 200, "")
	check(quick, ack, 403, "verify_key")
	saved := e.d.Codes
	e.d.Codes = auth.NewCodes(e.d.Redis, false, "", nil, e.d.Log)
	check(send, map[string]any{"purpose": "verify_key"}, 503, "")
	check(quick, ack, 503, "")
	e.d.Codes = saved
	j = second
	fake.Advance(12*time.Hour - time.Second)
	check(quick, ack, 403, "verify_key")
	fake.Advance(time.Second)
	check(quick, ack, 201, "")
	login(first.device)
	check(profile, email, 200, "")
	login("dev-new-device-2")
	check(manual, create, 403, "verify_key")
	login("")
	check(quick, ack, 403, "verify_key")
	e.setSetting("new_device_verification", "false")
	check(quick, ack, 201, "")
}
