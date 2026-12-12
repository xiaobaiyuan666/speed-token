package gateway

import (
	"strconv"
	"testing"
	"time"

	"speedtoken/server/internal/platform/ids"
)

// 落表幂等——同一份 Redis 累计数落多少次都是同一个值（模拟「落表提交后删键失败 / 任务被取消」再重跑）；
// 计数增长后再落按新的累计数覆盖；Redis 丢键后表里已落的数不被改小。
func TestFlushRouteStatsIdempotent(t *testing.T) {
	w := newWorld(t)
	now := time.Now()
	key := routeDayKey(now.In(cst).Format("20060102"))
	lid := ids.New()
	fc, fs := "c:"+strconv.FormatInt(lid, 10), "s:"+strconv.FormatInt(lid, 10)
	t.Cleanup(func() { w.rdb.HDel(w.ctx, key, fc, fs) })
	read := func() (c, s int64) {
		t.Helper()
		if err := w.pool.QueryRow(w.ctx, `SELECT candidate_n, selected_n FROM listing_route_daily WHERE listing_id = $1`, lid).Scan(&c, &s); err != nil {
			t.Fatal(err)
		}
		return
	}
	flush := func() {
		t.Helper()
		if _, err := FlushRouteStats(w.ctx, w.pool, w.rdb, now); err != nil {
			t.Fatal(err)
		}
	}
	w.rdb.HIncrBy(w.ctx, key, fc, 7)
	w.rdb.HIncrBy(w.ctx, key, fs, 3)
	flush()
	flush()
	flush()
	if c, s := read(); c != 7 || s != 3 {
		t.Fatalf("after repeated flush: %d / %d, want 7 / 3", c, s)
	}
	w.rdb.HIncrBy(w.ctx, key, fc, 2)
	flush()
	if c, s := read(); c != 9 || s != 3 {
		t.Fatalf("after growth: %d / %d, want 9 / 3", c, s)
	}
	// Redis 丢了这几个字段又从 1 开始记：不改小
	w.rdb.HDel(w.ctx, key, fc, fs)
	w.rdb.HIncrBy(w.ctx, key, fc, 1)
	flush()
	if c, s := read(); c != 9 || s != 3 {
		t.Fatalf("after key loss: %d / %d, want 9 / 3", c, s)
	}
}
