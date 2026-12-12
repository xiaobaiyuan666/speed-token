package auth

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("correct horse", h) || VerifyPassword("wrong horse", h) || VerifyPassword("x", "garbage") {
		t.Fatal("verify")
	}
	h2, _ := HashPassword("correct horse")
	if h == h2 {
		t.Fatal("salt not random")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short accepted")
	}
}

// RFC 6238 附录 B 的 SHA1 测试向量（取后 6 位）。
func TestTOTPVectors(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	for ts, want := range map[int64]string{59: "287082", 1111111109: "081804", 1234567890: "005924", 2000000000: "279037"} {
		got, err := TOTPCode(secret, time.Unix(ts, 0))
		if err != nil || got != want {
			t.Errorf("t=%d got %s want %s", ts, got, want)
		}
	}
	now := time.Unix(1111111109, 0)
	if _, ok := VerifyTOTP(secret, "081804", now.Add(29*time.Second)); !ok {
		t.Fatal("skew window")
	}
	if _, ok := VerifyTOTP(secret, "081804", now.Add(5*time.Minute)); ok {
		t.Fatal("stale code accepted")
	}
	if s := NewTOTPSecret(); len(s) != 32 {
		t.Fatal(s)
	}
}

func TestPhone(t *testing.T) {
	for in, want := range map[string]string{"13800001111": "13800001111", "+86 138 0000 1111": "13800001111", "8613800001111": "13800001111"} {
		got, err := NormalizePhone(in)
		if err != nil || got != want {
			t.Errorf("%q → %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"12800001111", "1380000111", "abc"} {
		if _, err := NormalizePhone(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if MaskPhone("13800001111") != "138****1111" {
		t.Fatal("mask")
	}
}

// 下面的测试需要 Redis（默认本机 16379 的第 15 号库）；连不上时跳过。
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	c := redis.NewClient(opt)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func serve(h http.Handler, method string, cookies []*http.Cookie, csrf string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/console/x", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	if csrf != "" {
		r.Header.Set(CSRFHeader, csrf)
	}
	rec := httptest.NewRecorder()
	httpx.Chain(h, httpx.RequestMeta).ServeHTTP(rec, r)
	return rec
}

func TestSessionsAndCSRF(t *testing.T) {
	rdb := testRedis(t)
	ur, sr := DefaultRealms(time.Hour, time.Hour, time.Hour, 30*time.Minute)
	m := NewManager(rdb, ur, sr, false)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, _ := UserID(r.Context()); id != 4242 {
			t.Errorf("uid %d", id)
		}
		w.WriteHeader(204)
	})
	h := m.RequireUser(ok)

	// 未登录
	if rec := serve(h, "GET", nil, ""); rec.Code != 401 {
		t.Fatalf("anon %d", rec.Code)
	}
	// 登录
	rec := httptest.NewRecorder()
	ctx := httpx.WithMeta(context.Background(), &httpx.Meta{ClientIP: "127.0.0.1"})
	s, err := m.Create(ctx, rec, ur, 4242, 0)
	if err != nil {
		t.Fatal(err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("cookies %v", cookies)
	}
	if rec := serve(h, "GET", cookies, ""); rec.Code != 204 {
		t.Fatalf("get %d", rec.Code)
	}
	// 写请求缺 CSRF / 错 CSRF / 对 CSRF
	if rec := serve(h, "POST", cookies, ""); rec.Code != 403 {
		t.Fatalf("post no csrf %d", rec.Code)
	}
	if rec := serve(h, "POST", cookies, "wrong"); rec.Code != 403 {
		t.Fatalf("post wrong csrf %d", rec.Code)
	}
	if rec := serve(h, "POST", cookies, s.CSRF); rec.Code != 204 {
		t.Fatalf("post csrf %d", rec.Code)
	}
	// 用户会话不能访问管理端
	if rec := serve(m.RequireStaff()(ok), "GET", cookies, ""); rec.Code != 401 {
		t.Fatalf("user on admin %d", rec.Code)
	}
	// 全部注销
	if err := m.DestroyAll(context.Background(), ur, 4242); err != nil {
		t.Fatal(err)
	}
	if rec := serve(h, "GET", cookies, ""); rec.Code != 401 {
		t.Fatalf("after destroy %d", rec.Code)
	}
}

func TestStaffRoles(t *testing.T) {
	rdb := testRedis(t)
	ur, sr := DefaultRealms(time.Hour, time.Hour, time.Hour, 30*time.Minute)
	m := NewManager(rdb, ur, sr, false)
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	login := func(role int16) []*http.Cookie {
		rec := httptest.NewRecorder()
		if _, err := m.Create(context.Background(), rec, sr, int64(role)*1000, role); err != nil {
			t.Fatal(err)
		}
		return rec.Result().Cookies()
	}
	financeOnly := m.RequireStaff(enum.RoleFinance)(ok)
	if rec := serve(financeOnly, "GET", login(enum.RoleOperator), ""); rec.Code != 403 {
		t.Fatalf("operator on finance %d", rec.Code)
	}
	if rec := serve(financeOnly, "GET", login(enum.RoleFinance), ""); rec.Code != 204 {
		t.Fatalf("finance %d", rec.Code)
	}
	if rec := serve(financeOnly, "GET", login(enum.RoleSuper), ""); rec.Code != 204 {
		t.Fatalf("super %d", rec.Code)
	}
}

func TestCodes(t *testing.T) {
	rdb := testRedis(t)
	phone := "13900000042"
	day := time.Now().In(time.FixedZone("CST", 8*3600)).Format("20060102")
	rdb.Del(context.Background(), "st:auth:code:login:"+phone, "st:auth:code_cd:login:"+phone, "st:auth:code_day:"+day+":"+phone) // 每日计数也清掉，否则同一天跑满 10 次后失败
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := NewCodes(rdb, true, "", nil, log)
	ctx := context.Background()
	if err := c.Send(ctx, phone, PurposeLogin); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, phone, PurposeLogin); err == nil {
		t.Fatal("cooldown not enforced")
	}
	if err := c.Verify(ctx, phone, PurposeRegister, "000000"); err == nil {
		t.Fatal("purpose not separated")
	}
	if err := c.Verify(ctx, phone, PurposeLogin, "111111"); err == nil {
		t.Fatal("wrong code accepted")
	}
	if err := c.Verify(ctx, phone, PurposeLogin, "000000"); err != nil {
		t.Fatalf("dev code: %v", err)
	}
	if err := c.Verify(ctx, phone, PurposeLogin, "000000"); err == nil {
		t.Fatal("code reused")
	}
	rdb.Del(ctx, "st:auth:code_cd:login:"+phone)
}

func TestSecretHeader(t *testing.T) {
	h := RequireSecretHeader("X-ST-Callback-Secret", "s3cret")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for hdr, want := range map[string]int{"s3cret": 204, "nope": 401, "": 401} {
		r := httptest.NewRequest("POST", "/internal/x", nil)
		if hdr != "" {
			r.Header.Set("x-st-callback-secret", hdr)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%q → %d", hdr, rec.Code)
		}
	}
}
