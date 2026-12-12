package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"speedtoken/server/internal/platform/metrics"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
)

// RunJobs 按各自间隔执行定时任务，直到 ctx 结束。
//   - Run 为 nil 的任务只在启动日志里列出，不执行。
//   - 每次执行前用 Redis 锁保证多副本下同一任务只有一个实例在跑（锁名 job:<Name>）。
//   - 单次执行超时 = max(Every × 2, 1 分钟)；出错只记日志，下个周期再跑。
func RunJobs(ctx context.Context, d *Deps, jobs []Job) {
	var wg sync.WaitGroup
	for _, j := range jobs {
		if j.Run == nil {
			d.Log.Info("job registered (not implemented)", "job", j.Name, "every", j.Every.String(), "doc", j.Doc)
			continue
		}
		if j.Every <= 0 {
			d.Log.Error("job has no interval, skipped", "job", j.Name)
			continue
		}
		d.Log.Info("job scheduled", "job", j.Name, "every", j.Every.String())
		metrics.JobInterval.WithLabelValues(j.Name).Set(j.Every.Seconds())
		wg.Add(1)
		go func(j Job) {
			defer wg.Done()
			// 启动时错开，避免所有任务同时打库
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(rand.Int64N(int64(min(j.Every, 10*time.Second)) + 1))):
			}
			t := time.NewTicker(j.Every)
			defer t.Stop()
			for {
				runOnce(ctx, d, j)
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}(j)
	}
	wg.Wait()
}

func runOnce(ctx context.Context, d *Deps, j Job) {
	timeout := max(j.Every*2, time.Minute)
	lock, err := redisx.TryLock(ctx, d.Redis, "job:"+j.Name, timeout)
	if errors.Is(err, redisx.ErrLockHeld) {
		return
	}
	if err != nil {
		d.Log.Error("job lock failed", "job", j.Name, "err", err)
		return
	}
	defer lock.Unlock(context.WithoutCancel(ctx)) //nolint:errcheck
	jctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	err = safeRun(jctx, j)
	if err != nil && ctx.Err() == nil {
		d.Log.Error("job failed", "job", j.Name, "dur_ms", time.Since(start).Milliseconds(), "err", err)
		return
	}
	if err == nil {
		metrics.JobLastSuccess.WithLabelValues(j.Name).SetToCurrentTime()
	}
	d.Log.Debug("job done", "job", j.Name, "dur_ms", time.Since(start).Milliseconds())
}

func safeRun(ctx context.Context, j Job) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return j.Run(ctx)
}

// RunOutbox 循环领取并执行引擎同步任务，直到 ctx 结束。只在 worker 进程调用。
func RunOutbox(ctx context.Context, d *Deps, handlers map[string]outbox.Handler) {
	r := &outbox.Runner{Pool: d.DB, Handlers: handlers, Log: d.Log}
	idle := time.Second
	for {
		n, err := r.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			d.Log.Error("outbox: claim failed", "err", err)
		}
		wait := idle
		if n > 0 {
			wait = 50 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
