package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
)

func (e *testEnv) enqueue(kind, obj string, ver int64, status int16) int64 {
	e.t.Helper()
	id, err := outbox.Enqueue(context.Background(), e.pool, outbox.Task{Kind: kind, ObjectID: obj, ObjectVersion: ver})
	if err != nil {
		e.t.Fatal(err)
	}
	if status != enum.SyncPending {
		e.exec(`UPDATE engine_sync_tasks SET status = $2::smallint, attempts = 8, last_error = CASE WHEN $2::smallint = 3 THEN 'engine: boom' END WHERE id = $1`, id, status)
	}
	return id
}

func TestSyncTasksListAndRetry(t *testing.T) {
	e := newEnv(t)
	_, ops := e.as(enum.RoleOperator)
	failed := e.enqueue(outbox.KindDeploymentUpsert, "lst_a", 1, enum.SyncFailed)
	done := e.enqueue(outbox.KindDeploymentUpsert, "lst_b", 1, enum.SyncSucceeded)
	e.enqueue(outbox.KindUserCreate, "usr_a", 1, enum.SyncPending)

	var list struct {
		Items []syncTaskDTO `json:"items"`
		Total int64         `json:"total"`
	}
	ops.expect("GET", "/api/admin/engine/sync-tasks?status=failed", nil, 200).decode(t, &list)
	if list.Total != 1 || list.Items[0].ID != ids.Format(ids.SyncTask, failed) || list.Items[0].LastError == nil || list.Items[0].Status != enum.SyncStatus(enum.SyncFailed) {
		t.Fatalf("failed list %+v", list)
	}
	ops.expect("GET", "/api/admin/engine/sync-tasks?kind=user.create", nil, 200).decode(t, &list)
	if list.Total != 1 {
		t.Fatalf("kind filter %d", list.Total)
	}
	ops.expect("GET", "/api/admin/engine/sync-tasks?object_id=lst_b", nil, 200).decode(t, &list)
	if list.Total != 1 {
		t.Fatalf("object filter %d", list.Total)
	}
	ops.expect("GET", "/api/admin/engine/sync-tasks?status=done", nil, 400)

	var task syncTaskDTO
	ops.expect("POST", "/api/admin/engine/sync-tasks/"+ids.Format(ids.SyncTask, failed)+"/retry", nil, 200).decode(t, &task)
	if task.Status != enum.SyncStatus(enum.SyncPending) || task.Attempts != 0 {
		t.Fatalf("retried %+v", task)
	}
	if r := ops.do("POST", "/api/admin/engine/sync-tasks/"+ids.Format(ids.SyncTask, failed)+"/retry", nil); r.Status != 409 {
		t.Fatalf("retry pending %d", r.Status)
	}
	if r := ops.do("POST", "/api/admin/engine/sync-tasks/"+ids.Format(ids.SyncTask, done)+"/retry", nil); r.Status != 409 {
		t.Fatalf("retry succeeded %d", r.Status)
	}
	ops.expect("POST", "/api/admin/engine/sync-tasks/syn_0000000000001/retry", nil, 404)
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'engine.sync_retry' AND object_id = $1`, ids.Format(ids.SyncTask, failed)); n != 1 {
		t.Fatalf("audit %d", n)
	}
}

func TestEngineStatus(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health/liveliness" {
			_, _ = w.Write([]byte(`"I'm alive!"`))
			return
		}
		http.NotFound(w, r)
	}))
	defer live.Close()
	e := newEnv(t, func(d *app.Deps) { d.Engine = engine.New(live.URL, "") })
	_, ops := e.as(enum.RoleOperator)
	uid := e.mkUser("13700000001", enum.SellerApproved)
	e.mkUser("13700000002", -1)
	l1 := e.mkListing(uid, enum.ListingListed, 2)
	e.mkListing(uid, enum.ListingPaused, 1)
	e.exec(`UPDATE listings SET engine_synced_version = 2 WHERE id = $1`, l1)
	e.enqueue(outbox.KindDeploymentUpsert, "lst_a", 1, enum.SyncFailed)
	e.enqueue(outbox.KindDeploymentUpsert, "lst_b", 1, enum.SyncPending)
	e.enqueue(outbox.KindUserCreate, "usr_b", 1, enum.SyncSucceeded)
	e.exec(`INSERT INTO usage_events_raw (id, source, payload) VALUES ($1, 1, '{}')`, ids.New())
	e.exec(`INSERT INTO reconcile_runs (id, kind, window_start, window_end, mismatched, finished_at) VALUES ($1, 1, now() - interval '2 minutes', now() - interval '1 minute', 4, now())`, ids.New())
	e.exec(`INSERT INTO egress_denied_logs (id, host, reason) VALUES ($1, '10.0.0.1', 'private')`, ids.New())

	var st engineStatusDTO
	ops.expect("GET", "/api/admin/engine/status", nil, 200).decode(t, &st)
	if !st.Healthy || len(st.Instances) != 1 || !st.Instances[0].Healthy {
		t.Fatalf("health %+v", st.Instances)
	}
	if st.Sync.Failed != 1 || st.Sync.Pending != 1 || st.Sync.Succeeded != 1 || st.Sync.Backlog != 2 || st.SyncBacklog != 2 ||
		len(st.Sync.FailedByKind) != 1 || st.Sync.FailedByKind[0].Kind != outbox.KindDeploymentUpsert || st.Sync.OldestPendingAt == nil {
		t.Fatalf("sync %+v", st.Sync)
	}
	if st.Deployments.Expected != 2 || st.Deployments.Synced != 1 || st.Buyers.Total != 2 || st.Buyers.EngineReady != 0 {
		t.Fatalf("deployments %+v buyers %+v", st.Deployments, st.Buyers)
	}
	if st.UsageCallback.Last5m != 1 || st.Reconcile.Watermark == nil || st.ReconcileWatermark == nil || st.Reconcile.LastMismatched == nil ||
		*st.Reconcile.LastMismatched != 4 || st.Egress.Denied1h != 1 || st.LastRebuild != nil {
		t.Fatalf("misc %+v", st)
	}

	if st.Egress.ProxyConfigured || st.Egress.Instances != 0 || st.EgressProxyHealthy {
		t.Fatalf("egress unconfigured %+v", st.Egress)
	}

	// 出站代理实例数来自健康检查；探不通的不算健康
	eg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"ok":true,"allowed":1,"denied":0,"active":0}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer eg.Close()
	if n, ok := probeEgress(context.Background(), eg.URL); n != 1 || ok != 1 {
		t.Fatalf("probe healthy %d/%d", ok, n)
	}
	if n, ok := probeEgress(context.Background(), "http://127.0.0.1:1"); n != 1 || ok != 0 {
		t.Fatalf("probe down %d/%d", ok, n)
	}
	if n, _ := probeEgress(context.Background(), "::bad"); n != 0 {
		t.Fatalf("probe bad url %d", n)
	}
	e3 := newEnv(t, func(d *app.Deps) { d.Config.EgressUpstreamProxy = eg.URL })
	_, fin3 := e3.as(enum.RoleFinance)
	fin3.expect("GET", "/api/admin/engine/status", nil, 200).decode(t, &st)
	if !st.Egress.ProxyConfigured || st.Egress.Instances != 1 || st.Egress.InstancesHealthy != 1 || !st.EgressProxyHealthy {
		t.Fatalf("egress probed %+v", st.Egress)
	}

	// 引擎不可达：不报 5xx，标为不健康，错误文案不含内部地址
	e2 := newEnv(t)
	_, ops2 := e2.as(enum.RoleSuper)
	ops2.expect("GET", "/api/admin/engine/status", nil, 200).decode(t, &st)
	if st.Healthy || st.Instances[0].Error == nil || *st.Instances[0].Error != "模型引擎连接检查失败" {
		t.Fatalf("unhealthy %+v", st.Instances)
	}
}

func TestRebuildPlanAndReplay(t *testing.T) {
	e := newEnv(t)
	_, sup := e.as(enum.RoleSuper)
	_, ops := e.as(enum.RoleOperator)
	ctx := context.Background()
	u1 := e.mkUser("13600000001", enum.SellerApproved)
	u2 := e.mkUser("13600000002", -1)
	u3 := e.mkUser("13600000003", -1)
	e.exec(`UPDATE users SET status = 3 WHERE id = $1`, u3) // 注销：不重建
	e.exec(`UPDATE wallets SET version = 7 WHERE user_id = $1`, u1)
	listed := e.mkListing(u1, enum.ListingListed, 3)
	paused := e.mkListing(u1, enum.ListingPaused, 5)
	e.mkListing(u1, enum.ListingDelisted, 2)
	lref, pref := ids.Format(ids.Listing, listed), ids.Format(ids.Listing, paused)
	u1ref, u2ref := ids.Format(ids.User, u1), ids.Format(ids.User, u2)

	// 历史：listed 的 v3 upsert 已成功、v2 失败（会挡住队列）；paused 的 v5 block 失败（同版本另一个 kind，也会挡住）；
	// u1 的 user.create v1 与 user.budget v6 已成功（user.create 因此无法再重放）；u2 有一个执行中的 user.create
	okUpsert := e.enqueue(outbox.KindDeploymentUpsert, lref, 3, enum.SyncSucceeded)
	oldFail := e.enqueue(outbox.KindDeploymentUpsert, lref, 2, enum.SyncFailed)
	blockFail := e.enqueue(outbox.KindDeploymentBlock, pref, 5, enum.SyncFailed)
	okCreate := e.enqueue(outbox.KindUserCreate, u1ref, 1, enum.SyncSucceeded)
	e.enqueue(outbox.KindUserBudget, u1ref, 6, enum.SyncSucceeded)
	running := e.enqueue(outbox.KindUserCreate, u2ref, 1, enum.SyncRunning)

	if r := ops.do("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "x", "confirm": true}); r.Status != 403 {
		t.Fatalf("ops rebuild %d", r.Status)
	}
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "x"}, 400)   // 未二次确认
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"confirm": true}, 400) // 缺原因
	var res rebuildResult
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "引擎库恢复", "confirm": true}, 200).decode(t, &res)
	if res.Total != 6 || res.SupersededFailed != 2 || len(res.Sources) != 2 {
		t.Fatalf("result %+v", res)
	}
	b, dpl := res.Sources[0], res.Sources[1]
	// buyers：u1、u2 各一条 rebuild.buyer + user.budget，全是新任务
	if b.Planned != 4 || b.Enqueued != 4 || b.Replayed != 0 || b.InFlight != 0 {
		t.Fatalf("buyers %+v", b)
	}
	// deployments：listed 重放 v3 upsert；paused 新入队 v5 upsert（不再单独 block）
	if dpl.Planned != 2 || dpl.Replayed != 1 || dpl.Enqueued != 1 {
		t.Fatalf("deployments %+v", dpl)
	}
	status := func(id int64) int16 {
		var s int16
		if err := e.pool.QueryRow(ctx, `SELECT status FROM engine_sync_tasks WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if status(okUpsert) != enum.SyncPending || status(okCreate) != enum.SyncSucceeded || status(running) != enum.SyncRunning ||
		status(oldFail) != enum.SyncAbandoned || status(blockFail) != enum.SyncAbandoned {
		t.Fatalf("statuses upsert=%d create=%d running=%d oldFail=%d blockFail=%d",
			status(okUpsert), status(okCreate), status(running), status(oldFail), status(blockFail))
	}
	// user.budget：版本 = max(wallets.version, 已有最高版本) = 7，依赖本次 rebuild.buyer
	var dep int64
	var depKind string
	if err := e.pool.QueryRow(ctx, `SELECT d.id, d.kind FROM engine_sync_tasks t JOIN engine_sync_tasks d ON d.id = t.depends_on
		WHERE t.kind = 'user.budget' AND t.object_id = $1 AND t.object_version = 7`, u1ref).Scan(&dep, &depKind); err != nil || depKind != KindRebuildBuyer {
		t.Fatalf("budget dep %s %v", depKind, err)
	}
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1 AND object_version = 5 AND kind = 'deployment.upsert' AND status = 0`, pref); n != 1 {
		t.Fatalf("paused upsert %d", n)
	}
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1`, ids.Format(ids.User, u3)); n != 0 {
		t.Fatal("closed user rebuilt")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'engine.rebuild' AND object_id = $1 AND after->>'reason' = '引擎库恢复'`, res.RebuildID); n != 1 {
		t.Fatalf("audit %d", n)
	}
	var st engineStatusDTO
	sup.expect("GET", "/api/admin/engine/status", nil, 200).decode(t, &st)
	if st.LastRebuild == nil || st.LastRebuild.Reason == nil || *st.LastRebuild.Reason != "引擎库恢复" {
		t.Fatalf("last rebuild %+v", st.LastRebuild)
	}

	// 重放出来的任务能被 outbox 按依赖与串行顺序执行，且不会被历史任务判为过期
	e.exec(`UPDATE engine_sync_tasks SET status = 2 WHERE id = $1`, running)
	var mu sync.Mutex
	var order []string
	rec := func(ctx context.Context, tk outbox.Task) error {
		mu.Lock()
		order = append(order, tk.Kind+" "+tk.ObjectID)
		mu.Unlock()
		return nil
	}
	runner := &outbox.Runner{Pool: e.pool, Handlers: map[string]outbox.Handler{
		KindRebuildBuyer: rec, outbox.KindUserBudget: rec, outbox.KindDeploymentUpsert: rec}}
	for i := 0; i < 10; i++ {
		if _, err := runner.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	idx := func(s string) int {
		for i, o := range order {
			if o == s {
				return i
			}
		}
		t.Fatalf("%s not executed; order %v", s, order)
		return -1
	}
	if idx(KindRebuildBuyer+" "+u1ref) > idx("user.budget "+u1ref) || idx(KindRebuildBuyer+" "+u2ref) > idx("user.budget "+u2ref) {
		t.Fatalf("order %v", order)
	}
	idx("deployment.upsert " + lref)
	idx("deployment.upsert " + pref)
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE status IN (0, 1, 3)`); n != 0 {
		t.Fatalf("unfinished %d", n)
	}
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE status = 4 AND last_error = 'superseded by newer version'`); n != 0 {
		t.Fatalf("replayed tasks were abandoned by outbox: %d", n)
	}

	// 第二次重建：rebuild.buyer 换新序号入队，其余全部重放
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "again", "confirm": true}, 200).decode(t, &res)
	if res.Sources[0].Enqueued != 2 || res.Sources[0].Replayed != 2 || res.Sources[1].Replayed != 2 || res.Sources[1].Enqueued != 0 {
		t.Fatalf("second %+v", res.Sources)
	}
}

func TestSyncRebuildBuyerGuards(t *testing.T) {
	e := newEnv(t)
	h := syncRebuildBuyer(e.d)
	ctx := context.Background()
	uid := e.mkUser("13400000001", -1)
	// api 进程（没有 master key）：永久失败，不重试
	if err := h(ctx, outbox.Task{Kind: KindRebuildBuyer, ObjectID: ids.Format(ids.User, uid)}); err == nil {
		t.Fatal("want error without master key")
	}
	e.exec(`UPDATE users SET status = 3 WHERE id = $1`, uid)
	if err := h(ctx, outbox.Task{Kind: KindRebuildBuyer, ObjectID: ids.Format(ids.User, uid)}); err != nil {
		t.Fatalf("closed user: %v", err)
	}
	if err := h(ctx, outbox.Task{Kind: KindRebuildBuyer, ObjectID: "lst_x"}); err == nil {
		t.Fatal("bad object id")
	}
	if err := h(ctx, outbox.Task{Kind: KindRebuildBuyer, ObjectID: ids.Format(ids.User, 12345)}); err == nil {
		t.Fatal("missing user")
	}
	if hs := SyncHandlers(e.d); hs[KindRebuildBuyer] == nil || len(hs) != 1 {
		t.Fatalf("SyncHandlers %v", hs)
	}
}

func TestRebuildIdempotencyAndLock(t *testing.T) {
	e := newEnv(t)
	_, sup := e.as(enum.RoleSuper)
	e.mkUser("13500000001", -1)
	key := "idem-" + e.tag
	var r1, r2 rebuildResult
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "a", "confirm": true}, 200, "Idempotency-Key", key).decode(t, &r1)
	r := sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "a", "confirm": true}, 200, "Idempotency-Key", key)
	r.decode(t, &r2)
	if r1.RebuildID != r2.RebuildID || r.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("not replayed %s %s", r1.RebuildID, r2.RebuildID)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'engine.rebuild'`); n != 1 {
		t.Fatalf("audits %d", n)
	}
	if r := sup.do("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "b", "confirm": true}, "Idempotency-Key", key); r.Status != 409 || r.code() != "idempotency_conflict" {
		t.Fatalf("different body %d %s", r.Status, r.Body)
	}
	// 另一次重建进行中
	lock, err := redisx.TryLock(context.Background(), e.rdb, "admin:engine_rebuild", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if r := sup.do("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "c", "confirm": true}); r.Status != 409 {
		t.Fatalf("locked %d", r.Status)
	}
	_ = lock.Unlock(context.Background())
	// 失败的请求不占用幂等键：锁冲突后同一个键可以重试
	key2 := "idem2-" + e.tag
	lock, _ = redisx.TryLock(context.Background(), e.rdb, "admin:engine_rebuild", time.Minute)
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "d", "confirm": true}, 409, "Idempotency-Key", key2)
	_ = lock.Unlock(context.Background())
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "d", "confirm": true}, 200, "Idempotency-Key", key2)
}
