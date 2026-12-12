package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) errorDetail {
	t.Helper()
	var b errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("bad error body %q: %v", rec.Body.String(), err)
	}
	return b.Error
}

func TestErrorBodyAndRequestID(t *testing.T) {
	h := Chain(http.HandlerFunc(NotImplemented), RequestMeta, Recover)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/x", nil)
	req.Header.Set("X-ST-Request-Id", "client-forged")
	h.ServeHTTP(rec, req)
	if rec.Code != 501 {
		t.Fatalf("status %d", rec.Code)
	}
	e := decodeErr(t, rec)
	rid := rec.Header().Get("X-ST-Request-Id")
	if e.Code != CodeNotImplemented || e.RequestID == "" || e.RequestID != rid || rid == "client-forged" {
		t.Fatalf("bad body %+v rid=%s", e, rid)
	}
	if !strings.HasPrefix(rid, "req_") {
		t.Fatalf("rid %s", rid)
	}
}

func TestRecover(t *testing.T) {
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }), RequestMeta, Recover)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 500 || decodeErr(t, rec).Code != CodeInternal {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestHandleMapsErrors(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   Code
	}{
		{E(CodeInsufficientBalance, "余额不足"), 402, CodeInsufficientBalance},
		{E(CodeKYCRequired, "需要实名").WithNext("kyc"), 403, CodeKYCRequired},
		{errors.New("db down"), 500, CodeInternal},
		{&Error{Status: 409, Code: CodeConflict}, 409, CodeConflict},
	}
	for _, c := range cases {
		h := Chain(Handle(func(http.ResponseWriter, *http.Request) error { return c.err }), RequestMeta)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/", nil))
		e := decodeErr(t, rec)
		if rec.Code != c.status || e.Code != c.code {
			t.Errorf("%v → %d %s", c.err, rec.Code, e.Code)
		}
		if c.code == CodeInternal && strings.Contains(rec.Body.String(), "db down") {
			t.Error("internal cause leaked")
		}
		if c.code == CodeKYCRequired && e.Next != "kyc" {
			t.Error("next missing")
		}
	}
}

func TestReadJSON(t *testing.T) {
	type in struct {
		Name string `json:"name"`
	}
	try := func(body, ct string, max int64) error {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		var v in
		return ReadJSON(httptest.NewRecorder(), r, &v, max)
	}
	if err := try(`{"name":"a"}`, "application/json", 0); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		body, ct string
		code     Code
	}{
		{`{"name":"a","x":1}`, "application/json", CodeInvalidRequest},
		{``, "application/json", CodeInvalidRequest},
		{`{"name":"a"}{"name":"b"}`, "application/json", CodeInvalidRequest},
		{`{"name":"a"}`, "text/plain", CodeInvalidRequest},
		{`{"name":"` + strings.Repeat("a", 100) + `"}`, "application/json", CodeRequestTooLarge},
	} {
		err := try(c.body, c.ct, 50)
		if AsError(err).Code != c.code {
			t.Errorf("%q → %v", c.body, err)
		}
	}
}

func TestPageAndIdem(t *testing.T) {
	p, err := ParsePage(httptest.NewRequest("GET", "/?page=3&page_size=50", nil))
	if err != nil || p.Offset() != 100 {
		t.Fatal(p, err)
	}
	if _, err := ParsePage(httptest.NewRequest("GET", "/?page_size=1000", nil)); err == nil {
		t.Fatal("page_size > 100 accepted")
	}
	r := httptest.NewRequest("POST", "/", nil)
	if _, err := IdempotencyKey(r, true); err == nil {
		t.Fatal("missing idem accepted")
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Real-IP", "203.0.113.9")
	if got := clientIP(r); got != "203.0.113.9" {
		t.Fatal(got)
	}
	r.RemoteAddr = "198.51.100.1:1234" // 公网直连：不信任头
	if got := clientIP(r); got != "198.51.100.1" {
		t.Fatal(got)
	}
}

// X-Forwarded-For 一律不读；可信代理可配置；IPv4 映射的 IPv6 折回 IPv4。
func TestClientIPTrustedProxies(t *testing.T) {
	t.Cleanup(func() { SetTrustedProxies(nil) })
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.2:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.1")
	if got := clientIP(r); got != "10.0.0.2" {
		t.Fatalf("XFF must be ignored: %s", got)
	}
	r.Header.Set("X-Real-IP", "::ffff:203.0.113.2")
	if got := clientIP(r); got != "203.0.113.2" {
		t.Fatalf("mapped real ip: %s", got)
	}
	r.Header.Set("X-Real-IP", "garbage")
	if got := clientIP(r); got != "10.0.0.2" {
		t.Fatalf("bad real ip: %s", got)
	}
	r.RemoteAddr = "[::ffff:198.51.100.3]:443"
	r.Header.Set("X-Real-IP", "203.0.113.2")
	if got := clientIP(r); got != "198.51.100.3" {
		t.Fatalf("mapped public peer: %s", got)
	}
	r.RemoteAddr = "[fd00::5]:443" // 内网 IPv6（ULA）默认可信
	if got := clientIP(r); got != "203.0.113.2" {
		t.Fatalf("v6 private peer: %s", got)
	}
	SetTrustedProxies([]netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")})
	if got := clientIP(r); got != "fd00::5" {
		t.Fatalf("not in trusted list: %s", got)
	}
	r.RemoteAddr = "100.64.1.1:80"
	if got := clientIP(r); got != "203.0.113.2" {
		t.Fatalf("trusted SLB range: %s", got)
	}
	for in, want := range map[string]string{"1.2.3.4": "1.2.3.4/32", "1.2.3.4/24": "1.2.3.0/24", "::ffff:1.2.3.4/120": "1.2.3.0/24",
		"2001:db8::7/64": "2001:db8::/64", "2001:db8::7": "2001:db8::7/128"} {
		if p, err := ParseIPPrefix(in); err != nil || p.String() != want {
			t.Fatalf("ParseIPPrefix(%q) = %v %v", in, p, err)
		}
	}
	for _, bad := range []string{"", "x", "1.2.3.4/33", "fe80::1%en0"} {
		if _, err := ParseIPPrefix(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestAccessLogNoBody(t *testing.T) {
	var buf strings.Builder
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	h := Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(204)
	}), RequestMeta, AccessLog(log))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/a?token=secret", strings.NewReader("BODY-SECRET")))
	out := buf.String()
	if strings.Contains(out, "BODY-SECRET") || strings.Contains(out, "token=secret") || !strings.Contains(out, `"status":204`) {
		t.Fatalf("log %s", out)
	}
}

func TestNewListEmpty(t *testing.T) {
	b, _ := json.Marshal(NewList[int](nil, 0, Page{Page: 1, PageSize: 20}))
	if string(b) != `{"items":[],"total":0,"page":1,"page_size":20}` {
		t.Fatal(string(b))
	}
}

// Observe 放在 Recover 外、mux 内：拿到路由模板（r.Pattern）与 panic 转成的 500；流式需要的 Flusher 仍可用。
func TestObserveSeesPatternAndRecoveredStatus(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush through observe: %v", err)
		}
		w.WriteHeader(201)
	})
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) { panic("x") })
	type seen struct {
		pattern string
		status  int
	}
	var got []seen
	obs := Observe(func(r *http.Request, status int, _ time.Duration) { got = append(got, seen{r.Pattern, status}) })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, h := range []http.Handler{
		Chain(mux, RequestMeta, AccessLog(log), obs, Recover, SecurityHeaders), // 复用 AccessLog 的 statusWriter
		Chain(mux, RequestMeta, obs, Recover),                                  // 自己包一层
	} {
		got = nil
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/items/usr_123", nil))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/boom", nil))
		if len(got) != 2 || got[0] != (seen{"GET /api/items/{id}", 201}) || got[1] != (seen{"GET /boom", 500}) {
			t.Fatalf("observed %+v", got)
		}
	}
}
