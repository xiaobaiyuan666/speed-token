package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 两个 api 实例共用 Redis 里的写计数；写请求在响应发出前、处理结束后各给它加一，GET 不加。
func TestBumpOnWriteShared(t *testing.T) {
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()
	bg := context.Background()
	if err := rdb.Ping(bg).Err(); err != nil {
		t.Skip("测试 Redis 连不上：", err)
	}
	key := fmt.Sprintf("test:write_gen:%d", time.Now().UnixNano())
	old := SharedWriteGenKey
	SharedWriteGenKey = key
	defer func() { SharedWriteGenKey = old; _ = rdb.Del(bg, key).Err() }()
	d := &Deps{Redis: rdb}
	if g, ok := SharedWriteGeneration(bg, d); !ok || g != 0 {
		t.Fatalf("missing key = %d, %v; want 0, true", g, ok)
	}
	h := bumpOnWriteShared(d, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusOK)
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	if g, _ := SharedWriteGeneration(bg, d); g != 0 {
		t.Fatalf("GET must not bump shared generation: %d", g)
	}
	rec := &sharedGenRecorder{ResponseRecorder: httptest.NewRecorder(), d: d}
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", nil))
	if rec.at != 1 {
		t.Fatalf("shared generation at response header = %d, want 1", rec.at)
	}
	if g, _ := SharedWriteGeneration(bg, d); g != 2 {
		t.Fatalf("shared generation after handler = %d, want 2", g)
	}
	if g, ok := SharedWriteGeneration(bg, &Deps{}); ok || g != 0 {
		t.Fatal("without Redis SharedWriteGeneration must report ok=false")
	}
}

type sharedGenRecorder struct {
	*httptest.ResponseRecorder
	d  *Deps
	at uint64
}

func (g *sharedGenRecorder) WriteHeader(code int) {
	g.at, _ = SharedWriteGeneration(context.Background(), g.d)
	g.ResponseRecorder.WriteHeader(code)
}

// 写请求（非 GET / HEAD）处理完后写计数加一，供短缓存作废。
func TestBumpOnWrite(t *testing.T) {
	h := bumpOnWrite(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	g := WriteGeneration()
	for _, m := range []string{"GET", "HEAD"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(m, "/x", nil))
	}
	if WriteGeneration() != g {
		t.Fatal("GET / HEAD must not bump")
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(m, "/x", nil))
	}
	if WriteGeneration() != g+4 {
		t.Fatalf("writes should bump: %d → %d", g, WriteGeneration())
	}
}

// 响应发出之前计数已加一（客户端收到响应后读待办不会命中旧缓存），处理结束再加一次。
func TestBumpOnWriteBeforeResponse(t *testing.T) {
	var atHeader uint64
	g := WriteGeneration()
	h := bumpOnWrite(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	rec := &genRecorder{ResponseRecorder: httptest.NewRecorder(), at: &atHeader}
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", nil))
	if atHeader != g+1 {
		t.Fatalf("generation at response header = %d, want %d", atHeader, g+1)
	}
	if WriteGeneration() != g+2 {
		t.Fatalf("generation after handler = %d, want %d", WriteGeneration(), g+2)
	}
	if rec.Body.String() != "ok" || rec.Code != http.StatusOK {
		t.Fatalf("response passthrough broken: %d %q", rec.Code, rec.Body.String())
	}
	if _, ok := any(&bumpWriter{ResponseWriter: rec}).(http.Flusher); !ok {
		t.Fatal("bumpWriter must keep http.Flusher")
	}
}

type genRecorder struct {
	*httptest.ResponseRecorder
	at *uint64
}

func (g *genRecorder) WriteHeader(code int) {
	*g.at = WriteGeneration()
	g.ResponseRecorder.WriteHeader(code)
}
