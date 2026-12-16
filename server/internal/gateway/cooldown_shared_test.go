package gateway

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 分属两台网关的失败累计，第三台新进程启动后也能直接使用已有结果。
func TestSupplyCooldownAcrossGateways(t *testing.T) {
	a := newWorld(t)
	b := secondProjectGateway(t, a)
	const model = "m-shared-cool"
	bad := a.simpleModel(model, "e500")
	good := a.listing(listingSpec{Model: model, Seller: a.user(), Tier: enum.TierFallback})
	a.fe.add(model, good, "ok")
	uid, key, kid := a.buyerKey(rich, keySpec{})
	cookies, _ := a.session(uid)
	now := time.Now().UTC().Truncate(time.Second)
	for _, g := range []*Gateway{a.g, b.g} {
		g.setNow(func() time.Time { return now })
	}
	call := func(f *fx) resp { return f.do("POST", "/v1/chat/completions", chatBody(model, nil), bearer(key)) }
	preview := func(f *fx, want, due, probation int) {
		t.Helper()
		n := len(a.fe.requests())
		r := f.console("GET", "/api/console/buy/keys/"+ids.Format(ids.APIKey, kid)+"/route-preview?model="+model+"&call_type=chat", nil, cookies, "")
		var summary routeSummary
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &summary) != nil || summary.Cooling != want || summary.CoolingDue != due || summary.CoolingProbation != probation ||
			summary.CoolingShared != (want+due+probation > 0) || summary.Listings != 2-want || n != len(a.fe.requests()) {
			t.Fatalf("preview %d want cooling=%d: %s", r.Status, want, r.Body)
		}
	}
	for _, f := range []*fx{a.fx, b, a.fx} {
		if r := call(f); r.Status != 502 {
			t.Fatal(r.Status, a.fe.models())
		}
	}
	preview(b, 1, 0, 0)
	bRequest := &exchange{g: b.g, ct: enum.CallChat}
	statusOf := func() routeSummary {
		var v routeSummary
		bRequest.selectLine(&plan{cands: []*Listing{{ID: bad.ID}, {ID: good.ID}}, tried: map[int64]bool{}}, &v)
		return v
	}
	status := statusOf()
	if status.CoolingCheckSeconds != 30 || status.Recovering != 0 {
		t.Fatal(status)
	}
	c := secondProjectGateway(t, a)
	c.g.setNow(func() time.Time { return now })
	preview(c, 1, 0, 0)
	if r := call(c); r.Status != 200 || a.fe.last().Model != good.Ext {
		t.Fatal(r.Status, a.fe.models())
	}
	now = now.Add(lineCooldown)
	preview(b, 0, 1, 0)
	preview(a.fx, 0, 1, 0)
	// A 的真实试回请求停在引擎，B、C 应走备选，不可重复试回。
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	wait := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-resume
		a.fe.serve(w, r)
	}))
	defer wait.Close()
	a.g.engine = wait.URL
	a.fe.mu.Lock()
	a.fe.behavior[bad.Ext] = "ok"
	a.fe.mu.Unlock()
	done := make(chan resp, 1)
	go func() { defer close(done); done <- call(a.fx) }()
	defer func() { release(); <-done }()
	select {
	case <-entered:
	case r := <-done:
		t.Fatal("trial returned before dispatch", r.Status)
	case <-time.After(8 * time.Second):
		t.Fatal("trial missing")
	}
	preview(b, 1, 0, 0)
	status = statusOf()
	if status.Recovering != 1 || status.CoolingCheckSeconds != 0 {
		t.Fatal(status)
	}
	for _, f := range []*fx{b, c} {
		if r := call(f); r.Status != 200 || a.fe.last().Model != good.Ext {
			t.Fatal(r.Status, a.fe.models())
		}
	}
	release()
	if r := <-done; r.Status != 200 || a.fe.last().Model != bad.Ext {
		t.Fatal(r.Status, a.fe.models())
	}
	preview(b, 0, 0, 1)
	if r := call(b); r.Status != 200 || a.fe.last().Model != model {
		t.Fatal(r.Status, a.fe.models())
	}
}

// 每个请求单独读取快照，随后故意让它们同时回写，覆盖多节点的 CAS 竞争、租约接管和旧流晚到。
func TestSupplyCooldownSharedRace(t *testing.T) {
	one, two := &Gateway{rdb: testRedis(t), tMax: 5 * time.Minute}, &Gateway{rdb: testRedis(t), tMax: 5 * time.Minute}
	now := time.Now().UTC().Truncate(time.Second)
	one.setNow(func() time.Time { return now })
	two.setNow(func() time.Time { return now })
	a, b := &Listing{ID: ids.New()}, &Listing{ID: ids.New()}
	planFor := func() *plan { return &plan{cands: []*Listing{a, b}, tried: map[int64]bool{}, sorted: true, sticky: a} }
	x := func(g *Gateway) *exchange { return &exchange{g: g, ct: enum.CallChat, stream: true} }
	pick := func(g *Gateway) target { return x(g).selectLine(planFor(), nil) }
	mark := func(g *Gateway, tg target, code string) {
		g.observeLine(tg, &Meter{ListingID: tg.listing.ID, CallType: enum.CallChat, IsStream: true, StatusCode: 200, ErrorCode: code, EndedAt: now})
	}
	first, second, last, stale, late := pick(one), pick(two), pick(one), pick(two), pick(two)
	var wg sync.WaitGroup
	wg.Go(func() { mark(one, first, "upstream_error") })
	wg.Go(func() { mark(two, second, "upstream_error") })
	wg.Go(func() { mark(one, last, "upstream_error") })
	wg.Wait()
	mark(two, stale, "")
	if x := pick(one); x.listing != b {
		t.Fatal("overlapping instances lost failures")
	}
	now = now.Add(lineCooldown)
	const n = 24
	views := make([]*lineSnapshot, n)
	for i := range views {
		views[i] = one.readLines(planFor(), lineKey{callType: enum.CallChat, stream: true})
		if views[i] == nil {
			t.Fatal("shared state unavailable")
		}
	}
	results := make(chan target, n)
	for i, view := range views {
		g := []*Gateway{one, two}[i%2]
		go func() { results <- view.selectLine(g, planFor(), lineKey{callType: enum.CallChat, stream: true}, nil) }()
	}
	var winner target
	for range n {
		got := <-results
		if got.trial {
			if winner.trial || got.listing != a {
				t.Fatal("only one gateway may own the lease")
			}
			winner = got
		} else if got.listing != b {
			t.Fatal("other gateway sent to recovering line")
		}
	}
	if !winner.trial {
		t.Fatal("no recovery probe")
	}
	mark(one, winner, "client_disconnected")
	orphan := pick(two)
	if !orphan.trial {
		t.Fatal("cancelled trial still holds lease")
	}
	now = now.Add(two.tMax)
	owner := pick(one)
	if !owner.trial {
		t.Fatal("orphan lease not reclaimed")
	}
	mark(two, orphan, "upstream_error")
	if q := pick(two); q.listing != b {
		t.Fatal("stale failure broke trial")
	}
	mark(one, owner, "")
	now = now.Add(lineProbation + time.Second)
	mark(two, late, "rate_limit_exceeded")
	if q := pick(two); q.listing != a || q.trial {
		t.Fatal("late stream invalidated shared recovery")
	}
	mark(two, pick(two), "rate_limit_exceeded")
	now = now.Add(lineCooldown)
	if !pick(one).trial {
		t.Fatal("normal backoff did not restart")
	}
}

func TestSupplyCooldownSharedUnavailable(t *testing.T) {
	// 模拟 Redis 接受连接却没有响应。仅该附加检查使用短等待，后续调用在本地继续判断。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	options, err := redis.ParseURL("redis://" + listener.Addr().String() + "/0")
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{rdb: redis.NewClient(options)}
	defer g.rdb.Close()
	x := exchange{g: g, ct: enum.CallChat}
	a, b := &Listing{ID: ids.New()}, &Listing{ID: ids.New()}
	pick := func() target {
		return x.selectLine(&plan{cands: []*Listing{a, b}, tried: map[int64]bool{}, sorted: true}, nil)
	}
	start := time.Now()
	tg := pick()
	if tg.listing != a || tg.shared != nil {
		t.Fatal("unavailable shared store must use local selection")
	}
	g.observeLine(tg, &Meter{ListingID: a.ID, CallType: enum.CallChat, StatusCode: 429, ErrorCode: "rate_limit_exceeded", EndedAt: time.Now()})
	for range 6 {
		if pick().listing != b {
			t.Fatal("lost local cooldown")
		}
	}
	if time.Since(start) > 350*time.Millisecond {
		t.Fatal("Redis delayed local routing")
	}
}

func TestSupplyCooldownSharedFallbackAndExpiry(t *testing.T) {
	a, b := &Gateway{rdb: testRedis(t), tMax: time.Minute}, &Gateway{rdb: testRedis(t), tMax: time.Minute}
	now := time.Now().UTC().Truncate(time.Second)
	a.setNow(func() time.Time { return now })
	b.setNow(func() time.Time { return now })
	bad, good := &Listing{ID: ids.New()}, &Listing{ID: ids.New()}
	x := func(g *Gateway) *exchange { return &exchange{g: g, ct: enum.CallChat} }
	candidates := func() *plan { return &plan{cands: []*Listing{bad, good}, tried: map[int64]bool{}, sorted: true} }
	selectOn := func(g *Gateway) target { return x(g).selectLine(candidates(), nil) }
	limit := func() {
		tg := selectOn(a)
		if tg.listing != bad {
			t.Fatal("no longer eligible")
		}
		a.observeLine(tg, &Meter{ListingID: bad.ID, CallType: enum.CallChat, StatusCode: 429, ErrorCode: "rate_limit_exceeded", EndedAt: now})
	}
	limit()
	if got := selectOn(b); got.listing != good || got.shared == nil {
		t.Fatal("shared cooldown not applied")
	}
	if err := b.rdb.Close(); err != nil {
		t.Fatal(err)
	}
	if got := selectOn(b); got.listing != good || got.shared != nil {
		t.Fatal("outage lost known cooldown")
	}
	var v routeSummary
	x(b).selectLine(candidates(), &v)
	if v.CoolingShared || v.Cooling != 1 || v.CoolingCheckSeconds != 30 {
		t.Fatalf("local status %+v", v)
	}
	// 丢失的共享缓存或过期键不能妨碍下一轮从首次故障重新累计。
	now = now.Add(lineIdleExpiry + time.Minute)
	limit()
	if got := selectOn(a); got.listing != good {
		t.Fatal("expired observation swallowed new rate limit")
	}
}
