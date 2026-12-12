package db_test

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/dbtest"
)

// timestamptz 一律扫描成 UTC（JSON 输出带 Z），不随进程本地时区变化。
func TestTimestamptzScansAsUTC(t *testing.T) {
	pool := dbtest.New(t)
	var ts time.Time
	if err := pool.QueryRow(context.Background(), `SELECT '2026-11-12 10:00:00+08'::timestamptz`).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	if ts.Location() != time.UTC || ts.Hour() != 2 {
		t.Fatalf("got %v (%v)", ts, ts.Location())
	}
	var tsp *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT now()`).Scan(&tsp); err != nil || tsp == nil || tsp.Location() != time.UTC {
		t.Fatalf("pointer scan %v %v", tsp, err)
	}
	_ = db.UTCTimes
}
