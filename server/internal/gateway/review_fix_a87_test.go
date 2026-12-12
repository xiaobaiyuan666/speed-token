package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

// seedSlots 往并发名额（ZSET）里放 n 个「正在进行」的请求。
func seedSlots(w *world, key string, n int) {
	w.t.Helper()
	now := float64(w.g.now().UnixMilli())
	zs := make([]redis.Z, 0, n)
	for i := 0; i < n; i++ {
		zs = append(zs, redis.Z{Score: now, Member: ids.NewRequestID()})
	}
	w.rdb.Del(w.ctx, key)
	if n > 0 {
		if err := w.rdb.ZAdd(w.ctx, key, zs...).Err(); err != nil {
			w.t.Fatal(err)
		}
	}
}

// 自定义路由全部失败、回落智能路由时按新方案重做余额预检；首次预检计入了赠送余额而新方案付不起时，只在自营里回落。
func TestCustomFallbackRebudgetGift(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-rb"})
	platform := w.user()
	market := w.listing(listingSpec{Model: "m-rb", Seller: w.seller, PriceIn: 50_000_000_000, PriceOut: 50_000_000_000}) // 很贵的第三方
	s1 := w.listing(listingSpec{Model: "m-rb", Seller: platform, SelfOp: true})
	s2 := w.listing(listingSpec{Model: "m-rb", Seller: platform, SelfOp: true})
	s3 := w.listing(listingSpec{Model: "m-rb", Seller: platform, SelfOp: true}) // 不在自定义路由里
	w.fe.add("m-rb", market, "ok")
	w.fe.add("m-rb", s1, "e500")
	w.fe.add("m-rb", s2, "e500")
	w.fe.add("m-rb", s3, "ok")

	// 现金 0.01 元（= 最低余额，不进只用赠送模式）、赠送 100 元
	gu := w.user()
	w.wallet(gu, 10_000, rich)
	w.fe.allowKey(w.engineKey(gu))
	gs, gk := w.key(gu, keySpec{})
	w.setRoutes(gk, "m-rb", "smart", rt{s1, 1, 100}, rt{s2, 2, 100})
	for i := 0; i < 3; i++ {
		w.fe.reset()
		r := w.do("POST", "/v1/chat/completions", chatBody("m-rb", nil), bearer(gs))
		if r.Status != 200 || r.Header.Get("X-ST-Listing") != s3.Short {
			t.Fatalf("gift fallback must stay self-operated: %d %s listing=%s", r.Status, r.Body, r.Header.Get("X-ST-Listing"))
		}
		for _, m := range w.fe.models() {
			if m == market.Ext || m == "m-rb" {
				t.Fatalf("third-party / group reached with gift money: %v", w.fe.models())
			}
		}
	}
	// 自营的都不可用：不回落到第三方，返回原失败
	w.fe.mu.Lock()
	w.fe.behavior[s3.Ext] = "e500"
	w.fe.mu.Unlock()
	w.fe.reset()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-rb", nil), bearer(gs)); r.Status != 502 {
		t.Fatalf("no self left: %d %s calls=%v", r.Status, r.Body, w.fe.models())
	}
	for _, m := range w.fe.models() {
		if m == market.Ext {
			t.Fatalf("market reached: %v", w.fe.models())
		}
	}

	// 现金够：照常回落（可以选到第三方）
	w.fe.mu.Lock()
	w.fe.behavior[s3.Ext] = "e500"
	w.fe.mu.Unlock()
	w.exec(`UPDATE listings SET status = $2, pause_reason = 'seller' WHERE id = $1`, s3.ID, enum.ListingPaused)
	w.g.snaps.Invalidate()
	_, rs, rk := w.buyerKey(1_000_000_000_000, keySpec{})
	w.setRoutes(rk, "m-rb", "smart", rt{s1, 1, 100}, rt{s2, 2, 100})
	w.fe.reset()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-rb", nil), bearer(rs)); r.Status != 200 || r.Header.Get("X-ST-Listing") != market.Short {
		t.Fatalf("cash fallback: %d %s", r.Status, r.Body)
	}
}

// 漏释放的并发名额最多占 tMax + 余量；客户端持续重试也不会把它续命。
func TestKeySlotLeakExpires(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-leak", "ok")
	_, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE api_keys SET max_concurrency = 1 WHERE id = $1`, kid)
	k := redisx.Key("gw", "keyconc:"+ids.Encode(kid))
	t.Cleanup(func() { w.rdb.Del(context.Background(), k) })

	// 刚漏掉的：拒绝，且被拒的请求不延长键的过期时间
	seedSlots(w, k, 1)
	w.rdb.PExpire(w.ctx, k, 30*time.Second)
	for i := 0; i < 3; i++ {
		if r := w.do("POST", "/v1/chat/completions", chatBody("m-leak", nil), bearer(secret)); r.Status != 429 {
			t.Fatalf("fresh leak should block: %d", r.Status)
		}
	}
	if ttl := w.rdb.PTTL(w.ctx, k).Val(); ttl > 30*time.Second {
		t.Fatalf("rejected request extended ttl: %v", ttl)
	}
	// 超过 tMax + 余量的旧名额：下一次请求自动清掉
	old := float64(w.g.now().Add(-w.g.inflightTTL() - time.Second).UnixMilli())
	w.rdb.Del(w.ctx, k)
	w.rdb.ZAdd(w.ctx, k, redis.Z{Score: old, Member: "leaked"})
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-leak", nil), bearer(secret)); r.Status != 200 {
		t.Fatalf("stale slot must not block: %d %s", r.Status, r.Body)
	}
	if n := w.rdb.ZCard(w.ctx, k).Val(); n != 0 {
		t.Fatalf("slots after: %d", n)
	}
}

// 取名额与释放是原子的，上限 1 时任何时刻最多 1 个持有者；计数键（keyres）释放不误删别人的计数。
func TestSlotAndCounterAtomic(t *testing.T) {
	w := newWorld(t)
	key := "keyconc:race-" + ids.RandomToken(6)
	t.Cleanup(func() { w.rdb.Del(context.Background(), redisx.Key("gw", key)) })
	var holders, maxSeen, granted int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				ok, rel := w.g.acquireSlot(context.Background(), key, 1)
				if !ok {
					continue
				}
				atomic.AddInt64(&granted, 1)
				h := atomic.AddInt64(&holders, 1)
				for {
					m := atomic.LoadInt64(&maxSeen)
					if h <= m || atomic.CompareAndSwapInt64(&maxSeen, m, h) {
						break
					}
				}
				time.Sleep(200 * time.Microsecond)
				atomic.AddInt64(&holders, -1)
				rel()
			}
		}()
	}
	wg.Wait()
	if maxSeen > 1 || granted == 0 {
		t.Fatalf("limit 1 exceeded: max holders %d, granted %d", maxSeen, granted)
	}

	ck := "keyres:race-" + ids.RandomToken(6)
	t.Cleanup(func() { w.rdb.Del(context.Background(), redisx.Key("gw", ck)) })
	var wg2 sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			for j := 0; j < 50; j++ {
				_, rel := w.g.acquire(context.Background(), ck, 7, 0)
				rel()
			}
		}()
	}
	wg2.Wait()
	_, hold := w.g.acquire(context.Background(), ck, 5, 0)
	if v := w.g.peek(context.Background(), ck); v != 5 {
		t.Fatalf("counter drift: %d", v)
	}
	hold()
	if ok, _ := w.g.acquire(context.Background(), ck, 5, 4); ok {
		t.Fatal("over limit must be rejected")
	}
	if v := w.g.peek(context.Background(), ck); v != 0 {
		t.Fatalf("rejected acquire must roll back: %d", v)
	}
}
