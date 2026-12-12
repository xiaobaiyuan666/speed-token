package account

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 注册接口等 worker 把 user.create 做完（有上限）；超时照旧异步、注册不受影响。
func TestRegisterAwaitsEngineAccount(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// 模拟 worker：注册后 300 毫秒把这位用户的 user.create 置为成功
	e.d.Config.RegisterEngineWait = 3 * time.Second
	phone := randPhone()
	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var uid int64
			if err := e.d.DB.QueryRow(ctx, `SELECT id FROM users WHERE phone = $1`, phone).Scan(&uid); err == nil {
				time.Sleep(300 * time.Millisecond)
				_, _ = e.d.DB.Exec(ctx, `UPDATE engine_sync_tasks SET status = $1 WHERE kind = 'user.create' AND object_id = $2`,
					enum.SyncSucceeded, ids.Format(ids.User, uid))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	start := time.Now()
	e.register(phone, "Passw0rd!x")
	el := time.Since(start)
	<-done
	if el < 250*time.Millisecond || el > 2500*time.Millisecond {
		t.Fatalf("register should return right after the engine account is ready, took %v", el)
	}

	// 没有 worker：等满上限后照常 201，任务留在队列里异步执行
	e.d.Config.RegisterEngineWait = 400 * time.Millisecond
	start = time.Now()
	_, uid := e.register(randPhone(), "Passw0rd!x")
	if el := time.Since(start); el < 400*time.Millisecond {
		t.Fatalf("should wait up to the limit, took %v", el)
	}
	var st int16
	if err := e.d.DB.QueryRow(ctx, `SELECT status FROM engine_sync_tasks WHERE kind = 'user.create' AND object_id = $1`, ids.Format(ids.User, uid)).Scan(&st); err != nil || st != enum.SyncPending {
		t.Fatalf("task status %d %v", st, err)
	}

	// 任务已失败：不再等
	e.d.Config.RegisterEngineWait = 3 * time.Second
	var task int64
	if err := e.d.DB.QueryRow(ctx, `SELECT id FROM engine_sync_tasks WHERE kind = 'user.create' AND object_id = $1`, ids.Format(ids.User, uid)).Scan(&task); err != nil {
		t.Fatal(err)
	}
	_, _ = e.d.DB.Exec(ctx, `UPDATE engine_sync_tasks SET status = $1 WHERE id = $2`, enum.SyncFailed, task)
	start = time.Now()
	if awaitEngineAccount(ctx, e.d, task) || time.Since(start) > time.Second {
		t.Fatal("failed task should return false immediately")
	}
	// 关掉等待：直接返回
	e.d.Config.RegisterEngineWait = 0
	if awaitEngineAccount(ctx, e.d, task) {
		t.Fatal("disabled")
	}
}
