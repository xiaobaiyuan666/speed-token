//go:build integration

package account

import (
	"context"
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

// 注册 → 入队 user.create → worker 的 outbox Runner 执行 → 引擎里有 user（max_budget 0）和买家的引擎 Key，
// users.engine_synced_at 已写，api 侧 UserKeys 能取到 Key 且引擎认得它；重放幂等。连本机 LiteLLM 1.108.5 实跑。
func TestIntegrationRegisterProvisionsEngine(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EngineMasterKey == "" {
		t.Skip("ST_ENGINE_MASTER_KEY not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := engine.New(cfg.EngineBaseURL, cfg.EngineMasterKey)
	if err := c.Liveliness(ctx); err != nil {
		t.Skipf("engine not reachable: %v", err)
	}
	e := newEnv(t) // api 侧：注册接口
	_, uid := e.register(randPhone(), "abc12345")
	ext := ids.Format(ids.User, uid)

	kms, _ := crypto.NewLocalKMS("v1", crypto.GenerateKeyB64(), "")
	worker := &app.Deps{Process: app.ProcWorker, Config: cfg, Log: e.d.Log, DB: e.d.DB, Engine: c, Decrypter: crypto.NewEnvelope(kms)}
	apiKeys := engine.NewUserKeys(e.d.DB, crypto.NewScoped(kms, crypto.PurposeEngineUserKey), time.Minute)
	t.Cleanup(func() {
		cctx := context.Background()
		if k, err := apiKeys.Get(cctx, uid); err == nil {
			_ = c.KeyDelete(cctx, k)
		}
		_ = c.UserDelete(cctx, ext)
	})

	if _, err := apiKeys.Get(ctx, uid); err == nil {
		t.Fatal("key should not be ready before user.create")
	}
	runner := &outbox.Runner{Pool: e.d.DB, Handlers: SyncHandlers(worker), Log: e.d.Log, WorkerID: "it"}
	n, err := runner.RunOnce(ctx)
	if err != nil || n != 1 {
		t.Fatalf("runner %d %v", n, err)
	}
	var status int16
	var lastErr *string
	if err := e.d.DB.QueryRow(ctx, `SELECT status, last_error FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2`,
		outbox.KindUserCreate, ext).Scan(&status, &lastErr); err != nil {
		t.Fatal(err)
	}
	if status != enum.SyncSucceeded {
		t.Fatalf("task status %d err %v", status, lastErr)
	}
	var synced *time.Time
	_ = e.d.DB.QueryRow(ctx, `SELECT engine_synced_at FROM users WHERE id = $1`, uid).Scan(&synced)
	if synced == nil {
		t.Fatal("engine_synced_at not set")
	}
	info, err := c.UserInfo(ctx, ext)
	if err != nil || info == nil || info.MaxBudget == nil || *info.MaxBudget != 0 {
		t.Fatalf("engine user %+v %v", info, err)
	}
	key, err := apiKeys.Get(ctx, uid)
	if err != nil {
		t.Fatalf("api get key: %v", err)
	}
	if ok, err := c.KeyExists(ctx, key); err != nil || !ok {
		t.Fatalf("key exists %v %v", ok, err)
	}
	// 重放（引擎重建后的补发）：幂等
	if err := userCreate(worker)(ctx, outbox.Task{Kind: outbox.KindUserCreate, ObjectID: ext, ObjectVersion: 2}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	// account 页显示引擎已就绪
	j := newJar()
	var phone string
	_ = e.d.DB.QueryRow(ctx, `SELECT phone FROM users WHERE id = $1`, uid).Scan(&phone)
	e.do(j, "POST", "/api/auth/login", map[string]any{"phone": phone, "password": "abc12345"}, nil)
	var a accountDTO
	if r := e.do(j, "GET", "/api/console/account", nil, &a); r.code != 200 || !a.EngineReady {
		t.Fatalf("engine_ready %d %+v", r.code, a)
	}
}
