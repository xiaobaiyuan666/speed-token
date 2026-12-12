package egress

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"speedtoken/server/internal/platform/ids"
)

// 上一次拉取后不到 MinRefetch 新建的路由，未命中补拉要等间隔满再拉，不能直接判「找不到」；
// 并发未命中只多拉一次。
func TestRouteRefetchWaitsInsteadOfSkipping(t *testing.T) {
	asset := int64(4242)
	var mu sync.Mutex
	var routes []routeJSON
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		mu.Lock()
		b := routesBody{Version: time.Now().Format(time.RFC3339Nano), Routes: append([]routeJSON(nil), routes...)}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(b)
	}))
	defer srv.Close()
	rt := NewRouteTable(srv.URL, nil)
	rt.MinRefetch = 300 * time.Millisecond
	ctx := context.Background()
	if err := rt.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	// 刚拉过一次之后，业务层新建了路由
	mu.Lock()
	routes = []routeJSON{{Asset: ids.Format(ids.Asset, asset), Slot: "f", Origin: "https://up.example:443", Rev: 1}}
	mu.Unlock()
	before := fetches.Load()
	tc := time.Now()
	var wg sync.WaitGroup
	var found atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, _ := rt.Route(ctx, asset, "f", 1); ok {
				found.Add(1)
			}
		}()
	}
	wg.Wait()
	if found.Load() != 8 {
		t.Fatalf("route created right after a fetch must be found after waiting, found %d/8", found.Load())
	}
	if n, max := fetches.Load()-before, int32(time.Since(tc)/rt.MinRefetch)+1; n < 1 || n > max {
		t.Fatalf("concurrent misses should be rate-limited to one refetch per MinRefetch: %d (max %d)", n, max)
	}
	// ctx 取消时不等
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, _ := rt.Route(cctx, asset+1, "f", 1); ok {
		t.Fatal("unknown route found")
	}
}
