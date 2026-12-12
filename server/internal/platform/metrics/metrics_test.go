package metrics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRouteLabel(t *testing.T) {
	cases := map[string]string{
		"GET /api/console/keys/{id}":   "/api/console/keys/{id}",
		"POST /v1/chat/completions":    "/v1/chat/completions",
		"/v1/":                         "/v1/",
		"/":                            "other",
		"":                             "other",
		"GET example.com/internal/x":   "/internal/x",
		"GET /internal/metrics":        "/internal/metrics",
		"DELETE /api/admin/files/{id}": "/api/admin/files/{id}",
	}
	for in, want := range cases {
		if got := RouteLabel(in); got != want {
			t.Errorf("RouteLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// 指标按路由模板计数：带 ID 的路径不产生新的 route 值；未匹配的进 other；方法未知的进 other。
func TestObserveHTTPUsesPattern(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/things/{id}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	h := observeFor(mux)
	before := testutil.ToFloat64(httpRequests.WithLabelValues("/api/things/{id}", "GET", "204"))
	for _, id := range []string{"usr_a1", "usr_b2", "usr_c3"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/things/"+id, nil))
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/nope/secret-path-123", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("BREW", "/nope", nil))
	if got := testutil.ToFloat64(httpRequests.WithLabelValues("/api/things/{id}", "GET", "204")) - before; got != 3 {
		t.Fatalf("templated route count = %v, want 3", got)
	}
	out := gather(t, httpRequests)
	for _, raw := range []string{"usr_a1", "secret-path-123", "BREW"} {
		if strings.Contains(out, raw) {
			t.Fatalf("raw value %q leaked into labels:\n%s", raw, out)
		}
	}
	if !strings.Contains(out, `route="other"`) || !strings.Contains(out, `method="other"`) {
		t.Fatalf("unmatched route / unknown method not folded into other:\n%s", out)
	}
}

// 任意方法（net/http 接受任何 token）不能让 httpCache 无限增长——键用归一后的方法，200 个不同的自造方法只占一条缓存。
func TestObserveHTTPCacheBoundedByMethod(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	h := observeFor(mux)
	size := func() int {
		n := 0
		httpCache.Range(func(_, _ any) bool { n++; return true })
		return n
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("AAAAWARM", "/x", nil))
	before := size()
	for i := 0; i < 200; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(fmt.Sprintf("AAAA%d", i), "/x", nil))
	}
	if d := size() - before; d != 0 {
		t.Fatalf("httpCache grew by %d entries for 200 distinct unknown methods, want 0", d)
	}
}

func observeFor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRec{ResponseWriter: w, code: 200}
		start := time.Now()
		next.ServeHTTP(rec, r)
		ObserveHTTP(r, rec.code, time.Since(start))
	})
}

type statusRec struct {
	http.ResponseWriter
	code int
}

func (s *statusRec) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

func gather(t *testing.T, cs ...prometheus.Collector) string {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(cs...)
	rec := httptest.NewRecorder()
	Handler(reg).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

func TestLabelCache(t *testing.T) {
	vec := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "t_label_cache_total", Help: "t"}, []string{"r"})
	c := NewLabelCache(vec)
	c.Inc("a")
	c.Inc("a")
	c.Inc("b")
	if testutil.ToFloat64(vec.WithLabelValues("a")) != 2 || testutil.ToFloat64(vec.WithLabelValues("b")) != 1 {
		t.Fatal("label cache counts wrong")
	}
}

func TestStartHealth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "t_health_gauge", Help: "t"})
	g.Set(7)
	healthy := true
	addrs, err := StartHealth(ctx, HealthOptions{Process: "worker", HealthAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0",
		Gatherer: NewRegistry(g), Check: func(context.Context) error {
			if healthy {
				return nil
			}
			return errors.New("db")
		}})
	if err != nil || len(addrs) != 2 {
		t.Fatalf("start: %v %v", addrs, err)
	}
	get := func(addr, path string) (int, string) {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get(addrs[0].String(), "/healthz"); code != 200 || !strings.Contains(body, `"process":"worker"`) {
		t.Fatalf("healthz %d %s", code, body)
	}
	healthy = false
	if code, body := get(addrs[0].String(), "/healthz"); code != 503 || !strings.Contains(body, `"failed":"db"`) {
		t.Fatalf("unhealthy %d %s", code, body)
	}
	for _, a := range addrs {
		if code, body := get(a.String(), "/metrics"); code != 200 || !strings.Contains(body, "t_health_gauge 7") || !strings.Contains(body, "go_goroutines") {
			t.Fatalf("metrics on %s: %d", a, code)
		}
	}
	// 只出指标的端口没有 /healthz
	if code, _ := get(addrs[1].String(), "/healthz"); code != 404 {
		t.Fatalf("metrics-only port served healthz: %d", code)
	}
	// 端口被占用时返回错误，不 panic
	if _, err := StartHealth(ctx, HealthOptions{HealthAddr: addrs[0].String(), Gatherer: prometheus.NewRegistry()}); err == nil {
		t.Fatal("expected listen error on busy port")
	}
}

func BenchmarkObserveHTTP(b *testing.B) {
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Pattern = "POST /v1/chat/completions"
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ObserveHTTP(r, 200, 3*time.Millisecond)
		}
	})
}
