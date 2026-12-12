package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/metrics"
)

// st_job_last_success_timestamp_seconds 只在任务成功完成时更新（worker、probe 的存活信号）。
func TestJobLastSuccessOnlyOnSuccess(t *testing.T) {
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, _ := redis.ParseURL(url)
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	d := &Deps{Redis: rdb, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	name := "test.metrics_job_" + time.Now().Format("150405.000000")
	g := metrics.JobLastSuccess.WithLabelValues(name)

	runOnce(context.Background(), d, Job{Name: name, Every: time.Second, Run: func(context.Context) error { return errors.New("boom") }})
	if v := testutil.ToFloat64(g); v != 0 {
		t.Fatalf("failed job set freshness: %v", v)
	}
	before := float64(time.Now().Unix())
	runOnce(context.Background(), d, Job{Name: name, Every: time.Second, Run: func(context.Context) error { return nil }})
	if v := testutil.ToFloat64(g); v < before {
		t.Fatalf("freshness %v < %v", v, before)
	}
}
