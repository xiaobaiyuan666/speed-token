// Package redisx 封装业务 Redis：连接、键名前缀、分布式锁、固定窗口计数。
//
// 业务 Redis 只放可丢失或可重建的东西（会话、验证码、限速、Key 预检缓存、在途计数、行情缓存、计量计数流），
// 不放账务数据。键名一律经 Key() 加 "st:" 前缀，格式 st:<模块>:<用途>:<标识>。
package redisx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/platform/ids"
)

// Client 是 go-redis 客户端。
type Client = redis.Client

// Nil 是键不存在时 go-redis 返回的错误。
var Nil = redis.Nil

// Open 按 URL（redis://[:password@]host:port/db）连接并探活。
func Open(ctx context.Context, url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redisx: 解析 URL: %w", err)
	}
	c := redis.NewClient(opt)
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.Ping(pctx).Err(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("redisx: 连接失败: %w", err)
	}
	return c, nil
}

// Key 拼接带前缀的键名：Key("auth", "sess", "abc") = "st:auth:sess:abc"。
func Key(parts ...string) string { return "st:" + strings.Join(parts, ":") }

// ErrLockHeld 表示锁已被别人持有。
var ErrLockHeld = errors.New("redisx: 锁已被持有")

// Lock 是一把带令牌的分布式锁，只有持有者能释放。
type Lock struct {
	c     *redis.Client
	key   string
	token string
}

// TryLock 尝试加锁，ttl 到期自动释放。拿不到返回 ErrLockHeld。
// 用于 worker 定时任务的单实例保护；不能用于账务互斥（账务互斥用数据库行锁）。
func TryLock(ctx context.Context, c *redis.Client, name string, ttl time.Duration) (*Lock, error) {
	l := &Lock{c: c, key: Key("lock", name), token: ids.RandomToken(16)}
	ok, err := c.SetNX(ctx, l.key, l.token, ttl).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrLockHeld
	}
	return l, nil
}

var unlockScript = redis.NewScript(`if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) else return 0 end`)
var extendScript = redis.NewScript(`if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("pexpire", KEYS[1], ARGV[2]) else return 0 end`)

// Unlock 释放锁（只释放自己持有的）。
func (l *Lock) Unlock(ctx context.Context) error {
	return unlockScript.Run(ctx, l.c, []string{l.key}, l.token).Err()
}

// Extend 续期；锁已丢失时返回 ErrLockHeld。
func (l *Lock) Extend(ctx context.Context, ttl time.Duration) error {
	n, err := extendScript.Run(ctx, l.c, []string{l.key}, l.token, ttl.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrLockHeld
	}
	return nil
}

// CountWindow 对固定窗口计数加一并返回当前值（限频用：验证码发送、登录失败次数等）。
func CountWindow(ctx context.Context, c *redis.Client, key string, window time.Duration) (int64, error) {
	pipe := c.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return incr.Val(), nil
}
