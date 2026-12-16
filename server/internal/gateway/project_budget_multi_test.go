package gateway

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
)

// 同一测试 schema、同一 Redis 库，连接池、网关和引擎 Key 缓存各自独立。
func secondProjectGateway(t *testing.T, w *world) *fx {
	t.Helper()
	pool, err := pgxpool.NewWithConfig(w.ctx, w.pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	d := *w.d
	d.DB, d.Redis = pool, testRedis(t)
	d.Settings = settings.New(pool)
	d.EngineKeys = engine.NewUserKeys(pool, d.Opener, time.Minute)
	g := New(&d)
	mux := http.NewServeMux()
	register(mux, &d, g)
	return &fx{t: t, ctx: w.ctx, d: &d, pool: pool, rdb: d.Redis, g: g,
		h: httpx.Chain(mux, httpx.RequestMeta, httpx.Recover)}
}

// 先让 A 的请求抵达引擎，再让 B 使用同项目的另一把 Key。
// 验证已建立的在途预留跨实例可见，入账后另一实例能读到新用量。
func TestProjectBudgetAcrossGateways(t *testing.T) {
	a := newWorld(t)
	b := secondProjectGateway(t, a)
	const model = "m-project-shared"
	const cost = 123 // 假引擎输入 12（含缓存读 2）× 1.5 微元 + 输出 20 × 5.25 微元。
	a.model(modelSpec{Code: model, MaxOutput: 4096})
	listing := a.listing(listingSpec{Model: model, Seller: a.seller, PriceIn: 1_500_000, PriceOut: 5_250_000})
	a.fe.add(model, listing, "ok")
	uid, keyA, kidA := a.buyerKey(rich, keySpec{})
	keyB, kidB := a.key(uid, keySpec{})
	pid := a.newProject(uid, kidA, "共享研发")
	a.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, kidB, pid)
	a.exec(`UPDATE projects SET budget_period = $2, budget_limit_micros = $3 WHERE id = $1`, pid, keyquota.PeriodDay, cost)
	a.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status)
		VALUES ($1,1,0,80000,30000,now() - interval '1 day',2)`, ids.New())
	now := time.Now().UTC().Truncate(time.Second)
	a.g.setNow(func() time.Time { return now })
	b.g.setNow(func() time.Time { return now })
	t.Cleanup(func() { a.clearProjectCache(pid) })

	entered, resume := make(chan struct{}), make(chan struct{})
	arrive := sync.OnceFunc(func() { close(entered) })
	release := sync.OnceFunc(func() { close(resume) })
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrive()
		select {
		case <-resume:
			a.fe.serve(w, r)
		case <-r.Context().Done():
		}
	}))
	defer gate.Close()
	a.g.engine = gate.URL
	call := func(f *fx, key string) resp {
		return f.do("POST", "/v1/chat/completions", chatBody(model, nil), bearer(key))
	}
	checkRejected := func(r resp) {
		t.Helper()
		if r.Status != 403 || r.code() != "key_quota_exceeded" || !strings.Contains(r.Body, "项目「共享研发」") {
			t.Fatalf("shared project: %d %s", r.Status, r.Body)
		}
	}
	done := make(chan resp, 1)
	go func() {
		defer close(done)
		done <- call(a.fx, keyA)
	}()
	defer func() {
		release()
		<-done
	}()
	select {
	case <-entered:
	case r := <-done:
		t.Fatalf("A exited before the engine: %d %s", r.Status, r.Body)
	case <-time.After(10 * time.Second):
		t.Fatal("waiting for A to reach the engine")
	}
	held := b.g.peek(b.ctx, projResKey(pid))
	if held < cost {
		t.Fatalf("B sees only %d reserved", held)
	}
	checkRejected(call(b, keyB))
	if got := b.g.peek(b.ctx, projResKey(pid)); got != held {
		t.Fatalf("B changed A's reservation: %d -> %d", held, got)
	}
	release()
	if r := <-done; r.Status != 200 {
		t.Fatalf("A failed: %d %s", r.Status, r.Body)
	}
	if got := b.g.peek(b.ctx, projResKey(pid)); got != 0 {
		t.Fatalf("reservation leaked after A finished: %d", got)
	}

	// 两个 worker 同时轮询同一批计量。拒绝也有记录，只有 A 应产生扣款与项目预警序号。
	if _, err := FlushMeters(b.ctx, b.pool, b.rdb, "budget-test"); err != nil {
		t.Fatal(err)
	}
	start, results := make(chan struct{}), make(chan error, 2)
	for _, f := range []*fx{a.fx, b} {
		go func() {
			s := &billing.Service{DB: f.pool, Redis: f.rdb, Settings: f.d.Settings, Clock: clock.NewFake(now)}
			<-start
			_, err := s.PollMeters(f.ctx, 100)
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	var charged, rejected, seq, balance, entries int64
	err := b.pool.QueryRow(b.ctx, `SELECT
		count(*) FILTER (WHERE api_key_id = $2 AND billing_state = $4 AND buyer_cost = $5),
		count(*) FILTER (WHERE api_key_id = $3 AND billing_state <> $4 AND buyer_cost = 0),
		COALESCE((SELECT billed_seq FROM project_billed_seq WHERE project_id = $1), 0),
		(SELECT cash_refundable FROM wallets WHERE user_id = $6),
		(SELECT count(*) FROM settlement_entries)
		FROM usage_records WHERE project_id = $1`, pid, kidA, kidB, enum.BillingCharged, cost, uid).
		Scan(&charged, &rejected, &seq, &balance, &entries)
	if err != nil {
		t.Fatal(err)
	}
	if charged != 1 || rejected != 1 || seq != 1 || balance != rich-cost || entries != 1 {
		t.Fatalf("charged=%d rejected=%d billed_seq=%d wallet=%d settlements=%d", charged, rejected, seq, balance, entries)
	}

	// 不等已用金额缓存到期，先由 B 读入账后新版本，再由 A 复用。
	checkRejected(call(b, keyB))
	checkRejected(call(a.fx, keyA))
	if got := len(a.fe.requests()); got != 1 {
		t.Fatalf("engine calls = %d, want 1", got)
	}
}

// 两个实例都在预算尚余 1 微元时通过预检。转发前只有一个请求能抢到最后的额度，
// 其估算值可以超过剩余额度。未转发的请求要退回 Key、账号和项目相关的预留。
func TestProjectBudgetLastMicroRace(t *testing.T) {
	a := newWorld(t)
	b := secondProjectGateway(t, a)
	const model = "m-project-last"
	a.simpleModel(model, "ok")
	a.csSet("content_safety_enabled", "true")
	quota := int64(rich)
	uid, keyA, kidA := a.buyerKey(rich, keySpec{QuotaLimit: &quota})
	keyB, kidB := a.key(uid, keySpec{QuotaLimit: &quota})
	pid := a.newProject(uid, kidA, "并发研发")
	a.exec(`UPDATE api_keys SET project_id = $2 WHERE id = $1`, kidB, pid)
	a.exec(`UPDATE projects SET budget_period = $2, budget_limit_micros = 10000 WHERE id = $1`, pid, keyquota.PeriodDay)
	now := time.Now().UTC().Truncate(time.Second)
	a.g.setNow(func() time.Time { return now })
	b.g.setNow(func() time.Time { return now })
	t.Cleanup(func() { a.clearProjectCache(pid) })
	a.usage(usageRow{Call: "req_prev", User: uid, Key: kidA, Model: model, State: enum.BillingCharged, Cost: 9998, At: now})
	a.exec(`UPDATE usage_records SET project_id = $1 WHERE litellm_call_id = 'req_prev'`, pid)
	_, releasePrior := a.g.acquire(a.ctx, projResKey(pid), 1, 0)
	defer releasePrior()

	// 借用预检后的输入检查回调同步两个请求，避免依赖 sleep 或机器负载。
	checked, start := make(chan struct{}, 2), make(chan struct{})
	proceed := sync.OnceFunc(func() { close(start) })
	a.g.guardFn = func() bool {
		checked <- struct{}{}
		<-start
		return false
	}
	b.g.guardFn = a.g.guardFn
	forwarded, resume := make(chan struct{}, 2), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded <- struct{}{}
		<-resume
		a.fe.serve(w, r)
	}))
	defer gate.Close()
	a.g.engine, b.g.engine = gate.URL, gate.URL
	results := make(chan resp, 2)
	var requests sync.WaitGroup
	defer func() { proceed(); release(); requests.Wait() }()
	for f, key := range map[*fx]string{a.fx: keyA, b: keyB} {
		requests.Go(func() {
			results <- f.do("POST", "/v1/chat/completions", chatBody(model, nil), bearer(key))
		})
	}
	deadline := time.After(10 * time.Second)
	for range 2 {
		select {
		case <-checked:
		case r := <-results:
			t.Fatalf("exited before the shared precheck: %d %s", r.Status, r.Body)
		case <-deadline:
			t.Fatal("waiting for both project budget checks")
		}
	}
	proceed()
	var sent int
	for range 2 {
		select {
		case <-forwarded:
			sent++
		case r := <-results:
			if r.Status != 403 || r.code() != "key_quota_exceeded" || !strings.Contains(r.Body, "项目「并发研发」") {
				t.Fatalf("concurrent rejection: %d %s", r.Status, r.Body)
			}
		case <-deadline:
			t.Fatal("waiting for the two reservation outcomes")
		}
	}
	if sent != 1 {
		t.Fatalf("forwarded %d requests on the last micro, want 1", sent)
	}
	checkHolds := func(active int64) {
		t.Helper()
		keyHolds := b.g.peek(b.ctx, "keyres:"+ids.Encode(kidA)) + b.g.peek(b.ctx, "keyres:"+ids.Encode(kidB))
		project := b.g.peek(b.ctx, projResKey(pid))
		slots := b.g.peekSlots(b.ctx, "inflight:"+ids.Encode(uid))
		if slots != active || (active == 0 && keyHolds != 0) || (active == 1 && keyHolds <= 1) || project != keyHolds+1 {
			t.Fatalf("active=%d key holds=%d project=%d slots=%d", active, keyHolds, project, slots)
		}
	}
	checkHolds(1)
	release()
	if r := <-results; r.Status != 200 {
		t.Fatalf("admitted request: %d %s", r.Status, r.Body)
	}
	checkHolds(0)
}

// 直接检验 Redis 整数边界：2^53 与 2^53+1 在 Lua 浮点数中会被舍入成相同的数。
// 这里放大计数只用于检查脚本精度，不依赖管理端允许设置该数额。
func TestProjectBudgetReservationBoundary(t *testing.T) {
	g := &Gateway{rdb: testRedis(t), log: slog.Default()}
	limit := int64(1<<53 + 1)
	p := &projectPolicy{ID: ids.New(), Limit: &limit, Period: keyquota.PeriodDay}
	x := &exchange{ctx: t.Context(), g: g, c: &caller{Project: p, Cash: rich}, model: &Model{}, reqMax: 3}
	key := projResKey(p.ID)
	rk := redisx.Key("gw", key)
	defer g.rdb.Del(x.ctx, rk)
	_, releasePrior := g.acquire(x.ctx, key, limit-1, 0)
	ok, release := x.reserveProject(1, limit)
	if !ok || g.peek(x.ctx, key) != limit {
		t.Fatal("last micro should still be available")
	}
	x.reserved = 1
	if err := g.rdb.PExpire(x.ctx, rk, 30*time.Second).Err(); err != nil {
		t.Fatal(err)
	}
	ok, releaseRejected := x.reserveProject(1, limit)
	releaseRejected()
	if ok || g.peek(x.ctx, key) != limit || g.rdb.PTTL(x.ctx, rk).Val() > 30*time.Second {
		t.Fatal("a rejected request must not change or extend the reservation")
	}
	// 同一请求回退到更贵的挂牌。已有在途达到上限，仍可从 1 微元补到 9 微元。
	if !x.rebudget(&plan{prices: []*Listing{{PriceOut: 3_000_000}}}) || g.peek(x.ctx, key) != limit+8 {
		t.Fatal("a retry should top up only the difference")
	}
	for _, undo := range x.releases {
		undo()
	}
	release()
	if got := g.peek(x.ctx, key); got != limit-1 {
		t.Fatalf("release changed someone else's reservation: %d", got)
	}
	releasePrior()
	if n, err := g.rdb.Exists(x.ctx, rk).Result(); err != nil || n != 0 {
		t.Fatalf("counter leaked after all releases: %d, %v", n, err)
	}
}
