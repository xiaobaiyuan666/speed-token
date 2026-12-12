package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"speedtoken/server/internal/platform/httpx"
)

func TestListCountTarget(t *testing.T) {
	ok := map[string]string{
		"/api/admin/recharge-orders?tab=abnormal":            "/api/admin/recharge-orders?page=1&page_size=1&tab=abnormal",
		"/api/admin/risk-events?status=pending&page_size=50": "/api/admin/risk-events?page=1&page_size=1&status=pending",
	}
	for in, want := range ok {
		got, good := listCountTarget(in)
		if !good || got.RequestURI() != want {
			t.Fatalf("%s → %v %v", in, got, good)
		}
	}
	for _, bad := range []string{
		"https://evil.example/api/admin/x", "//evil/api/admin/x", "/api/console/orders", "/api/admin/../console/x",
		"/api/admin/list-counts?u=/api/admin/x", "/api/admin/x#f", "api/admin/x",
	} {
		if _, good := listCountTarget(bad); good {
			t.Fatalf("应拒绝 %s", bad)
		}
	}
}

func TestListCountsHandler(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/admin/a", func(w http.ResponseWriter, r *http.Request) {
		// 子请求带着原请求的 Cookie，且 page_size 被改成 1
		if c, err := r.Cookie("sid"); err != nil || c.Value != "s1" || r.URL.Query().Get("page_size") != "1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		httpx.OK(w, map[string]any{"items": []int{1}, "total": 7, "status": r.URL.Query().Get("status")})
	})
	mux.HandleFunc("GET /api/admin/forbidden", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	h := handle(listCountsHandler(mux))

	q := url.Values{"u": {"/api/admin/a?status=x", "/api/admin/forbidden", "/api/admin/missing"}}
	req := httptest.NewRequest("GET", "/api/admin/list-counts?"+q.Encode(), nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: "s1"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out struct{ Counts []*int64 }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Counts) != 3 || out.Counts[0] == nil || *out.Counts[0] != 7 || out.Counts[1] != nil || out.Counts[2] != nil {
		t.Fatalf("%s", rec.Body)
	}

	for _, bad := range []string{"/api/admin/list-counts", "/api/admin/list-counts?u=/api/console/x"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", bad, nil))
		if rec.Code != 400 {
			t.Fatalf("%s → %d", bad, rec.Code)
		}
	}
}
