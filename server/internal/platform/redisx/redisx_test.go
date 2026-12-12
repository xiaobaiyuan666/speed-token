package redisx

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestLockAndCount(t *testing.T) {
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	ctx := context.Background()
	c, err := Open(ctx, url)
	if err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	defer c.Close()
	if Key("auth", "sess", "x") != "st:auth:sess:x" {
		t.Fatal("key")
	}
	name := "test-lock-" + time.Now().Format("150405.000000")
	l, err := TryLock(ctx, c, name, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(ctx, c, name, 5*time.Second); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("second lock: %v", err)
	}
	if err := l.Extend(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := l.Unlock(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l.Extend(ctx, time.Second); !errors.Is(err, ErrLockHeld) {
		t.Fatal("extend after unlock")
	}
	l2, err := TryLock(ctx, c, name, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = l2.Unlock(ctx)

	k := Key("test", "count", name)
	for i := int64(1); i <= 3; i++ {
		n, err := CountWindow(ctx, c, k, time.Minute)
		if err != nil || n != i {
			t.Fatalf("count %d %v", n, err)
		}
	}
	if ttl := c.TTL(ctx, k).Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("ttl %v", ttl)
	}
	c.Del(ctx, k)
}
