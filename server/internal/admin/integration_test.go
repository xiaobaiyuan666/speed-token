//go:build integration

package admin

import (
	"context"
	"fmt"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// 连本机 LiteLLM（14000）：引擎状态探活；全量重建 → worker 执行 rebuild.buyer → 引擎里重新有该买家的 user 与引擎 Key。
func TestIntegrationEngineStatusAndRebuildBuyer(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineMasterKey == "" {
		t.Skip("ST_ENGINE_MASTER_KEY not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	master := engine.New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	if err := master.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	kms, _ := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	worker := crypto.NewEnvelope(kms)

	// api 进程视角：没有 master key 也能探活
	e := newEnv(t, func(d *app.Deps) { d.Engine = engine.New(cfg.EngineBaseURL, "") })
	_, sup := e.as(enum.RoleSuper)
	var st engineStatusDTO
	sup.expect("GET", "/api/admin/engine/status", nil, 200).decode(t, &st)
	if !st.Healthy || !st.Instances[0].Healthy || st.Instances[0].LatencyMs < 0 {
		t.Fatalf("status %+v", st.Instances)
	}

	uid := e.mkUser(fmt.Sprintf("139%08d", ids.New()%100_000_000), -1)
	ext := ids.Format(ids.User, uid)
	keys := engine.NewUserKeys(e.pool, worker, time.Minute)
	t.Cleanup(func() {
		cctx := context.Background()
		if k, err := keys.Get(cctx, uid); err == nil {
			_ = master.KeyDelete(cctx, k)
		}
		_ = master.UserDelete(cctx, ext)
	})

	var res rebuildResult
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "集成测试", "confirm": true}, 200).decode(t, &res)
	if res.Sources[0].Enqueued != 2 {
		t.Fatalf("plan %+v", res.Sources)
	}

	// worker 进程视角：master key + 完整解密
	wd := *e.d
	wd.Engine, wd.Decrypter, wd.Opener = master, worker, worker
	handlers := SyncHandlers(&wd)
	var budgetRan bool
	handlers[outbox.KindUserBudget] = func(ctx context.Context, tk outbox.Task) error { budgetRan = true; return nil } // wallet 的处理函数的替身
	runner := &outbox.Runner{Pool: e.pool, Handlers: handlers}
	for i := 0; i < 5; i++ {
		if _, err := runner.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var failed int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM engine_sync_tasks WHERE status <> 2`).Scan(&failed); err != nil || failed != 0 {
		var le *string
		_ = e.pool.QueryRow(ctx, `SELECT last_error FROM engine_sync_tasks WHERE status <> 2 LIMIT 1`).Scan(&le)
		t.Fatalf("unfinished %d %v %v", failed, err, le)
	}
	if !budgetRan {
		t.Fatal("user.budget not run after rebuild.buyer")
	}
	if _, err := master.UserInfo(ctx, ext); err != nil {
		t.Fatalf("engine user missing: %v", err)
	}
	k, err := keys.Get(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := master.KeyExists(ctx, k); err != nil || !ok {
		t.Fatalf("engine key missing: %v", err)
	}

	// 模拟引擎丢了这把 Key，再重建一次：重新注册同一把
	if err := master.KeyDelete(ctx, k); err != nil {
		t.Fatal(err)
	}
	sup.expect("POST", "/api/admin/engine/rebuild", map[string]any{"reason": "集成测试二", "confirm": true}, 200)
	for i := 0; i < 5; i++ {
		if _, err := runner.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := master.KeyExists(ctx, k); err != nil || !ok {
		t.Fatalf("engine key not re-registered: %v", err)
	}
	sup.expect("GET", "/api/admin/engine/status", nil, 200).decode(t, &st)
	if st.Buyers.EngineReady != 1 || st.Sync.Backlog != 0 {
		t.Fatalf("status after rebuild %+v %+v", st.Buyers, st.Sync)
	}
}
