package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// reconFakeEngine 模拟 LiteLLM 的只读接口：GET /model/info（全部或按 id）、GET /user/info。
type reconFakeEngine struct {
	mu     sync.Mutex
	models []map[string]any
	users  map[string]map[string]any // user_id → {max_budget, keys}
	writes int                       // 核对作业不应写引擎
}

func (f *reconFakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet {
		f.writes++
		http.Error(w, "read only", 500)
		return
	}
	switch r.URL.Path {
	case "/model/info":
		id := r.URL.Query().Get("litellm_model_id")
		var out []map[string]any
		for _, m := range f.models {
			if id == "" || m["model_info"].(map[string]any)["id"] == id {
				out = append(out, m)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
	case "/user/info":
		uid := r.URL.Query().Get("user_id")
		u, ok := f.users[uid]
		if !ok {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"message":"User not found","type":"not_found_error"}}`))
			return
		}
		info := map[string]any{"user_id": uid, "max_budget": u["max_budget"], "spend": 0}
		_ = json.NewEncoder(w).Encode(map[string]any{"user_id": uid, "user_info": info, "keys": u["keys"]})
	default:
		http.NotFound(w, r)
	}
}

func deploymentJSON(t *testing.T, d engine.Deployment, blocked *bool) map[string]any {
	t.Helper()
	d.LiteLLMParams.APIKey = ""
	b, _ := json.Marshal(d)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if blocked != nil {
		m["model_info"].(map[string]any)["blocked"] = *blocked
	}
	return m
}

func TestEngineReconcile(t *testing.T) {
	fe := &reconFakeEngine{users: map[string]map[string]any{}}
	srv := httptest.NewServer(fe)
	t.Cleanup(srv.Close)
	e := newEnv(t, func(d *app.Deps) { d.Process = app.ProcWorker; d.Engine = engine.New(srv.URL, "mk") })
	ctx := context.Background()
	oldMax, oldBatch := ReconcileMaxFix, ReconcileBuyerBatch
	t.Cleanup(func() { ReconcileMaxFix, ReconcileBuyerBatch = oldMax, oldBatch })
	ReconcileMaxFix, ReconcileBuyerBatch = 100, 100

	seller := e.mkUser("13700000000", enum.SellerApproved)
	priced := func(status int16) int64 {
		lid := e.mkListing(seller, status, 1)
		pid := ids.New()
		e.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
			VALUES ($1, $2, 1000000, 2000000, 0, 0, now() - interval '1 day')`, pid, lid)
		e.exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, lid, pid)
		return lid
	}
	expected := func(lid int64) engine.Deployment {
		l, err := asset.GetListing(ctx, e.pool, lid, false)
		if err != nil {
			t.Fatal(err)
		}
		dep, err := asset.ExpectedDeployment(ctx, e.d, l)
		if err != nil {
			t.Fatal(err)
		}
		return dep
	}
	f, tr := false, true
	lOK := priced(enum.ListingListed)
	fe.models = append(fe.models, deploymentJSON(t, expected(lOK), &f))
	lDrift := priced(enum.ListingListed)
	drift := expected(lDrift)
	drift.LiteLLMParams.InputCostPerToken *= 2
	fe.models = append(fe.models, deploymentJSON(t, drift, nil))
	lMissing := priced(enum.ListingListed)
	lPausedOK := priced(enum.ListingPaused)
	fe.models = append(fe.models, deploymentJSON(t, expected(lPausedOK), &tr))
	lPausedOpen := priced(enum.ListingPaused)
	fe.models = append(fe.models, deploymentJSON(t, expected(lPausedOpen), &f))
	lDelisted := priced(enum.ListingListed)
	fe.models = append(fe.models, deploymentJSON(t, expected(lDelisted), nil))
	e.exec(`UPDATE listings SET status = $2, delisted_at = now() - interval '1 day' WHERE id = $1`, lDelisted, enum.ListingDelisted)
	lJustDelisted := priced(enum.ListingListed)
	fe.models = append(fe.models, deploymentJSON(t, expected(lJustDelisted), nil))
	e.exec(`UPDATE listings SET status = $2, delisted_at = now() WHERE id = $1`, lJustDelisted, enum.ListingDelisted)
	lActivating := priced(enum.ListingListed)
	fe.models = append(fe.models, deploymentJSON(t, expected(lActivating), nil))
	e.exec(`UPDATE listings SET status = $2, activation_requested_at = now() WHERE id = $1`, lActivating, enum.ListingPendingReview)
	lInflight := priced(enum.ListingListed)
	e.enqueue(outbox.KindDeploymentUpsert, ids.Format(ids.Listing, lInflight), 1, enum.SyncPending)
	ghost := ids.New() // 业务库里没有
	ghostDep := expected(lOK)
	ghostDep.ModelInfo.ID = ids.Format(ids.Listing, ghost)
	fe.models = append(fe.models, deploymentJSON(t, ghostDep, nil))
	verifyDep := expected(lOK)
	verifyDep.ModelInfo.ID = engine.VerifyDeploymentID(ids.Format(ids.Listing, lMissing)) // 验真 deployment 不比
	fe.models = append(fe.models, deploymentJSON(t, verifyDep, nil))
	fe.models = append(fe.models, map[string]any{"model_name": "x", "litellm_params": map[string]any{}, "model_info": map[string]any{"id": "cfg-model"}})

	// 买家
	regKey := func(uid int64, hash string) {
		e.exec(`INSERT INTO engine_user_keys (user_id, key_cipher, dek_wrapped, kek_version, key_tail, engine_key_hash, state, registered_at)
			VALUES ($1, '\x00', '\x00', 'v1', 'abcd', $2, $3, now())`, uid, hash, enum.EngineKeyRegistered)
		e.exec(`UPDATE wallets SET engine_budget = 1520000000, budget_synced_at = now() WHERE user_id = $1`, uid)
	}
	engUser := func(uid int64, budget float64, hashes ...string) {
		var keys []map[string]any
		for _, h := range hashes {
			keys = append(keys, map[string]any{"token": h})
		}
		fe.users[ids.Format(ids.User, uid)] = map[string]any{"max_budget": budget, "keys": keys}
	}
	uOK := e.mkUser("13700000001", -1)
	regKey(uOK, "h1")
	engUser(uOK, 1520, "h1")
	uNoKey := e.mkUser("13700000002", -1) // user.create 失败：没有引擎 Key
	e.enqueue(outbox.KindUserCreate, ids.Format(ids.User, uNoKey), 1, enum.SyncFailed)
	uMissing := e.mkUser("13700000003", -1)
	regKey(uMissing, "h3")
	uKeyGone := e.mkUser("13700000004", -1)
	regKey(uKeyGone, "h4")
	engUser(uKeyGone, 1520, "other")
	uBudget := e.mkUser("13700000005", -1)
	regKey(uBudget, "h5")
	engUser(uBudget, 0, "h5")
	uClosed := e.mkUser("13700000006", -1)
	e.exec(`UPDATE users SET status = 3 WHERE id = $1`, uClosed)
	uPending := e.mkUser("13700000007", -1) // 刚注册，user.create 还在队列里
	e.enqueue(outbox.KindUserCreate, ids.Format(ids.User, uPending), 1, enum.SyncPending)
	// 卖家本身也是未开户的买家
	seller2 := ids.Format(ids.User, seller)

	r := &engineReconciler{d: e.d}
	rep, err := r.run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, it := range rep.Items {
		got[it.Ext] = it.Object + ":" + it.Reason
	}
	want := map[string]string{
		ids.Format(ids.Listing, lDrift):      "deployment:drift",
		ids.Format(ids.Listing, lMissing):    "deployment:missing",
		ids.Format(ids.Listing, lPausedOpen): "deployment:block",
		ids.Format(ids.Listing, lDelisted):   "deployment:orphan",
		ids.Format(ids.Listing, ghost):       "deployment:orphan",
		ids.Format(ids.User, uNoKey):         "buyer:not_provisioned",
		seller2:                              "buyer:not_provisioned",
		ids.Format(ids.User, uMissing):       "buyer:missing",
		ids.Format(ids.User, uKeyGone):       "buyer:key_missing",
		ids.Format(ids.User, uBudget):        "budget:max_budget",
	}
	if len(got) != len(want) {
		t.Fatalf("items %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: got %q want %q (all %v)", k, got[k], v, got)
		}
	}
	if fe.writes != 0 {
		t.Fatalf("reconcile wrote to engine %d times", fe.writes)
	}
	if rep.Capped != 0 || len(rep.Fixed) != len(want) {
		t.Fatalf("fixed %d capped %d", len(rep.Fixed), rep.Capped)
	}
	// 入队：挂牌各一条 deployment.upsert（幽灵挂牌版本 1）；买家 rebuild.buyer + user.budget；预算只有 user.budget
	pendingKinds := func(obj string) []string {
		rows, err := e.pool.Query(ctx, `SELECT kind FROM engine_sync_tasks WHERE object_id = $1 AND status = 0 ORDER BY kind`, obj)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var k string
			_ = rows.Scan(&k)
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	for _, l := range []int64{lDrift, lMissing, lPausedOpen, lDelisted, ghost} {
		if k := pendingKinds(ids.Format(ids.Listing, l)); len(k) != 1 || k[0] != outbox.KindDeploymentUpsert {
			t.Fatalf("listing %d tasks %v", l, k)
		}
	}
	for _, l := range []int64{lOK, lPausedOK, lJustDelisted, lActivating} {
		if k := pendingKinds(ids.Format(ids.Listing, l)); len(k) != 0 {
			t.Fatalf("consistent listing %d got tasks %v", l, k)
		}
	}
	for _, u := range []int64{uNoKey, uMissing, uKeyGone} {
		if k := pendingKinds(ids.Format(ids.User, u)); len(k) != 2 || k[0] != KindRebuildBuyer || k[1] != outbox.KindUserBudget {
			t.Fatalf("buyer %d tasks %v", u, k)
		}
	}
	if k := pendingKinds(ids.Format(ids.User, uBudget)); len(k) != 1 || k[0] != outbox.KindUserBudget {
		t.Fatalf("budget tasks %v", k)
	}
	if k := pendingKinds(ids.Format(ids.User, uOK)); len(k) != 0 {
		t.Fatalf("ok buyer tasks %v", k)
	}
	// 挡住队列的失败 user.create 被标为放弃
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE object_id = $1 AND kind = 'user.create' AND status = 4`, ids.Format(ids.User, uNoKey)); n != 1 {
		t.Fatalf("failed user.create not superseded: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'engine.auto_reconcile' AND object_id = $1 AND (after->>'fixed')::int = $2`,
		rep.RebuildID, len(want)); n != 1 {
		t.Fatalf("audit %d", n)
	}
	if v := testutil.ToFloat64(reconcileMismatch.WithLabelValues("deployment")); v != 5 {
		t.Fatalf("metric deployment %v", v)
	}
	if v := testutil.ToFloat64(reconcileMismatch.WithLabelValues("budget")); v != 1 {
		t.Fatalf("metric budget %v", v)
	}

	// 第二轮：刚入队的都在同步中 → 不再重复入队、指标归零
	rep, err = r.run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Items) != 0 || rep.RebuildID != "" {
		t.Fatalf("second run items %v", rep.Items)
	}
	if v := testutil.ToFloat64(reconcileMismatch.WithLabelValues("deployment")); v != 0 {
		t.Fatalf("metric after %v", v)
	}
}

func TestEngineReconcileCapAndRotation(t *testing.T) {
	fe := &reconFakeEngine{users: map[string]map[string]any{}}
	srv := httptest.NewServer(fe)
	t.Cleanup(srv.Close)
	e := newEnv(t, func(d *app.Deps) { d.Process = app.ProcWorker; d.Engine = engine.New(srv.URL, "mk") })
	ctx := context.Background()
	oldMax, oldBatch := ReconcileMaxFix, ReconcileBuyerBatch
	t.Cleanup(func() { ReconcileMaxFix, ReconcileBuyerBatch = oldMax, oldBatch })
	ReconcileMaxFix, ReconcileBuyerBatch = 2, 2

	// 5 个已注册、但引擎里都没有的买家；抽查每轮 2 个
	var users []int64
	for i := 0; i < 5; i++ {
		uid := e.mkUser("1380000000"+string(rune('0'+i)), -1)
		e.exec(`INSERT INTO engine_user_keys (user_id, key_cipher, dek_wrapped, kek_version, key_tail, engine_key_hash, state, registered_at)
			VALUES ($1, '\x00', '\x00', 'v1', 'abcd', $3, $2, now())`, uid, enum.EngineKeyRegistered, ids.Encode(uid))
		users = append(users, uid)
	}
	r := &engineReconciler{d: e.d}
	rep, err := r.run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BuyersChecked != 2 || len(rep.Items) != 2 {
		t.Fatalf("first batch checked %d items %d", rep.BuyersChecked, len(rep.Items))
	}
	// 3 个挂牌缺失 + 本轮 2 个买家：上限 2，挂牌优先
	seller := users[0]
	for i := 0; i < 3; i++ {
		lid := e.mkListing(seller, enum.ListingListed, 1)
		pid := ids.New()
		e.exec(`INSERT INTO listing_prices (id, listing_id, price_in, price_out, price_cache_read, price_cache_write, effective_from)
			VALUES ($1, $2, 1000000, 1000000, 0, 0, now() - interval '1 day')`, pid, lid)
		e.exec(`UPDATE listings SET current_price_id = $2 WHERE id = $1`, lid, pid)
	}
	rep, err = r.run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Fixed) != 2 || rep.Capped != 3 || rep.Fixed[0].Object != "deployment" || rep.Fixed[1].Object != "deployment" {
		t.Fatalf("cap fixed %v capped %d", rep.Fixed, rep.Capped)
	}
	if v := testutil.ToFloat64(reconcileCapped); v != 3 {
		t.Fatalf("capped metric %v", v)
	}
	if n := e.count(`SELECT count(*) FROM engine_sync_tasks WHERE kind = 'deployment.upsert' AND status = 0`); n != 2 {
		t.Fatalf("upserts %d", n)
	}
	// 第二轮抽的是第 3、4 个买家（轮转），第三轮第 5 个后回到开头
	if rep.BuyersChecked != 2 {
		t.Fatalf("second batch %d", rep.BuyersChecked)
	}
	rep, err = r.run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.cursor != 0 {
		t.Fatalf("cursor should wrap, got %d", r.cursor)
	}
	// 上一页恰好满一批、游标停在最后一个买家：本轮不空跑，直接从头抽第 1、2 个
	r.cursor = users[len(users)-1]
	if _, err := r.run(ctx); err != nil {
		t.Fatal(err)
	}
	if r.cursor != users[1] {
		t.Fatalf("exact-batch wrap: cursor %d, want %d", r.cursor, users[1])
	}

	// 引擎不可用：整轮返回错误
	srv.Close()
	if _, err := r.run(ctx); err == nil {
		t.Fatal("want error when engine is down")
	}
}

func TestEngineReconcileNeedsMasterKey(t *testing.T) {
	e := newEnv(t)
	if _, err := (&engineReconciler{d: e.d}).run(context.Background()); err == nil {
		t.Fatal("api process must not run reconcile")
	}
	jobs := Jobs(e.d)
	found := false
	for _, j := range jobs {
		if j.Name == "admin.engine_reconcile" {
			found = j.Proc == app.ProcWorker && j.Every == time.Hour
		}
	}
	if !found {
		t.Fatal("reconcile job not registered")
	}
}
