package outbox_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/outbox"
)

func status(t *testing.T, r *outbox.Runner, id int64) (int16, int) {
	t.Helper()
	var s int16
	var a int
	if err := r.Pool.QueryRow(context.Background(), `SELECT status, attempts FROM engine_sync_tasks WHERE id = $1`, id).Scan(&s, &a); err != nil {
		t.Fatal(err)
	}
	return s, a
}

func TestOutboxLifecycle(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	var calls []string
	failNext := map[string]error{}
	r := &outbox.Runner{
		Pool: pool, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, MaxAttempts: 3,
		Handlers: map[string]outbox.Handler{},
	}
	h := func(ctx context.Context, tk outbox.Task) error {
		calls = append(calls, tk.Kind+"/"+tk.ObjectID)
		if err, ok := failNext[tk.ObjectID]; ok {
			delete(failNext, tk.ObjectID)
			return err
		}
		return nil
	}
	for _, k := range []string{outbox.KindUserCreate, outbox.KindKeyCreate, outbox.KindDeploymentUpsert, outbox.KindDeploymentBlock} {
		r.Handlers[k] = h
	}

	// 入队幂等
	u1, err := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindUserCreate, ObjectID: "usr_1", ObjectVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	again, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindUserCreate, ObjectID: "usr_1", ObjectVersion: 1})
	if again != u1 {
		t.Fatalf("duplicate enqueue created new task %d != %d", again, u1)
	}
	// 依赖：key.create 依赖 user.create；user.create 第一次失败
	k1, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindKeyCreate, ObjectID: "key_1", ObjectVersion: 1, DependsOn: u1})
	failNext["usr_1"] = errors.New("engine down")

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if s, a := status(t, r, u1); s != enum.SyncPending || a != 1 {
		t.Fatalf("user.create after failure: status=%d attempts=%d", s, a)
	}
	if s, _ := status(t, r, k1); s != enum.SyncPending {
		t.Fatal("key.create must wait for user.create")
	}
	time.Sleep(20 * time.Millisecond)
	_, _ = r.RunOnce(ctx) // user.create 成功
	_, _ = r.RunOnce(ctx) // key.create 现在可领取
	if s, _ := status(t, r, u1); s != enum.SyncSucceeded {
		t.Fatalf("user.create status %d", s)
	}
	if s, _ := status(t, r, k1); s != enum.SyncSucceeded {
		t.Fatalf("key.create status %d", s)
	}

	// 同一对象串行：deployment/lst_1 的 v1 未完成时 v2 与 block 都不领取
	calls = nil
	d1, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindDeploymentUpsert, ObjectID: "lst_1", ObjectVersion: 1})
	d2, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindDeploymentUpsert, ObjectID: "lst_1", ObjectVersion: 2})
	failNext["lst_1"] = outbox.Permanent(errors.New("readback mismatch"))
	_, _ = r.RunOnce(ctx)
	if len(calls) != 1 || calls[0] != "deployment.upsert/lst_1" {
		t.Fatalf("serial violated: %v", calls)
	}
	if s, _ := status(t, r, d1); s != enum.SyncFailed {
		t.Fatalf("permanent error should fail, got %d", s)
	}
	// 失败的旧任务挡住同对象后续任务，直到人工重试
	_, _ = r.RunOnce(ctx)
	if s, _ := status(t, r, d2); s != enum.SyncPending {
		t.Fatalf("v2 should wait behind failed v1, got %d", s)
	}
	if err := outbox.Retry(ctx, pool, d1); err != nil {
		t.Fatal(err)
	}
	_, _ = r.RunOnce(ctx) // v1 成功
	_, _ = r.RunOnce(ctx) // v2 成功
	if s, _ := status(t, r, d2); s != enum.SyncSucceeded {
		t.Fatalf("v2 status %d", s)
	}

	// 旧版本遇到更新版本已成功：放弃
	d0, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindDeploymentBlock, ObjectID: "lst_1", ObjectVersion: 1})
	calls = nil
	_, _ = r.RunOnce(ctx)
	if s, _ := status(t, r, d0); s != enum.SyncAbandoned || len(calls) != 0 {
		t.Fatalf("stale task: status=%d calls=%v", s, calls)
	}

	// 重试次数用完进入 failed
	f1, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindDeploymentUpsert, ObjectID: "lst_9", ObjectVersion: 1})
	for i := 0; i < 3; i++ {
		failNext["lst_9"] = errors.New("timeout")
		time.Sleep(10 * time.Millisecond)
		_, _ = r.RunOnce(ctx)
	}
	if s, a := status(t, r, f1); s != enum.SyncFailed || a != 3 {
		t.Fatalf("max attempts: status=%d attempts=%d", s, a)
	}

	// 没有处理函数的 kind 放回去，不计失败
	n1, _ := outbox.Enqueue(ctx, pool, outbox.Task{Kind: outbox.KindUserBudget, ObjectID: "usr_2", ObjectVersion: 1})
	_, _ = r.RunOnce(ctx)
	if s, _ := status(t, r, n1); s != enum.SyncPending {
		t.Fatalf("unhandled kind status %d", s)
	}
	stats, err := outbox.Stats(ctx, pool)
	if err != nil || stats[enum.SyncSucceeded] < 4 {
		t.Fatalf("stats %v %v", stats, err)
	}
}

func TestBackoff(t *testing.T) {
	for attempt, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 4: 8 * time.Second, 30: 5 * time.Minute} {
		got := outbox.Backoff(attempt, time.Second, 5*time.Minute)
		if got < want*8/10 || got > want*12/10 {
			t.Errorf("attempt %d: %v not within 20%% of %v", attempt, got, want)
		}
	}
}
