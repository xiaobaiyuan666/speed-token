package moderation

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/crypto"
)

func TestGuardSampled(t *testing.T) {
	h, err := crypto.NewHasher("moderation-test-pepper-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	if GuardSampled(h, "req_a", 0) || !GuardSampled(h, "req_a", 100) || GuardSampled(nil, "req_a", 50) {
		t.Fatal("边界")
	}
	n := 0
	for i := range 10000 {
		id := "req_" + string(rune('a'+i%26)) + time.Duration(i).String()
		a := GuardSampled(h, id, 10)
		if a != GuardSampled(h, id, 10) {
			t.Fatal("同一请求 ID 结论应固定")
		}
		if a {
			n++
			if !GuardSampled(h, id, 20) {
				t.Fatal("比例调大时原来抽中的仍抽中")
			}
		}
	}
	if n < 800 || n > 1200 {
		t.Fatalf("10%% 抽检抽中 %d / 10000", n)
	}
}

func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		t.Skipf("redis url: %v", err)
	}
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// 护栏每次成功调用按北京时间日计数一次（只有次数），出错不计；统计今天与本月。
func TestGuardCallCounter(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	// 用很早的日期，避免与其他测试或开发数据冲突
	day1 := time.Date(2001, 3, 1, 16, 30, 0, 0, time.UTC) // 北京时间 3 月 2 日 00:30
	day2 := time.Date(2001, 3, 5, 3, 0, 0, 0, time.UTC)
	if GuardCallsKey(day1) != "st:cs:guardcalls:20010302" {
		t.Fatal(GuardCallsKey(day1))
	}
	t.Cleanup(func() { rdb.Del(ctx, GuardCallsKey(day1), GuardCallsKey(day2)) })
	rdb.Del(ctx, GuardCallsKey(day1), GuardCallsKey(day2))
	f := NewFake()
	c := WithCallCounter(f, rdb).(*Counted)
	c.now = func() time.Time { return day1 }
	if c.Name() != "fake" {
		t.Fatal(c.Name())
	}
	for _, text := range []string{"a", "b " + MarkerGuardHit, MarkerUnavailable} {
		_, _ = c.Check(ctx, Req{Direction: DirInput, Text: text})
	}
	c.now = func() time.Time { return day2 }
	_, _ = c.Check(ctx, Req{Direction: DirOutput, Text: "c"})
	if f.Calls() != 4 {
		t.Fatal(f.Calls())
	}
	today, month, err := GuardCallStats(ctx, rdb, day2)
	if err != nil || today != 1 || month != 3 {
		t.Fatalf("today %d month %d %v", today, month, err)
	}
	if ttl := rdb.TTL(ctx, GuardCallsKey(day1)).Val(); ttl <= 39*24*time.Hour {
		t.Fatalf("ttl %v", ttl)
	}
	if GuardCostYuan(20000, 15) != 30 {
		t.Fatal("费用估算")
	}
	if WithCallCounter(f, nil) != Checker(f) {
		t.Fatal("没有 Redis 时原样返回")
	}
}
