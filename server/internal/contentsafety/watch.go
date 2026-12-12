package contentsafety

import (
	"context"
	"sync"
	"time"
)

// 重点用户：近 content_safety_guard_watch_days 天内有过命中记录的用户，护栏不是 off 时一律全量送检。
// 网关只在模式为 sample 且请求没被抽中时才问（每个请求最多一次），结果在进程内缓存 watchTTL，避免每个请求查库。

const (
	watchTTL = 60 * time.Second
	watchMax = 50000 // 缓存条目上限，超过整体清空
)

type watchEntry struct {
	hit   bool
	days  int
	until time.Time
}

type watchCache struct {
	mu sync.Mutex
	m  map[int64]watchEntry
}

func (c *watchCache) get(uid int64, days int, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[uid]
	if !ok || e.days != days || now.After(e.until) {
		return false, false
	}
	return e.hit, true
}

func (c *watchCache) put(uid int64, e watchEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= watchMax {
		c.m = map[int64]watchEntry{}
	}
	c.m[uid] = e
}

// markHit 在本进程写入命中后立即把用户标为重点用户（不用等缓存过期）。
func (c *watchCache) markHit(uid int64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[uid]; ok {
		e.hit, e.until = true, now.Add(watchTTL)
		c.m[uid] = e
	}
}

// Watched 报告用户近 days 天内是否有过命中记录（content_hits，不论复核结论）。days <= 0 或 userID 为 0 时返回 false。
// 带 60 秒进程内缓存；查库出错时返回错误（网关按「不是重点用户」处理，只记日志）。
func (s *Store) Watched(ctx context.Context, userID int64, days int) (bool, error) {
	if s == nil || userID == 0 || days <= 0 {
		return false, nil
	}
	now := s.now()
	if hit, ok := s.watch.get(userID, days, now); ok {
		return hit, nil
	}
	var hit bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM content_hits WHERE user_id = $1 AND created_at >= $2)`,
		userID, now.AddDate(0, 0, -days)).Scan(&hit); err != nil {
		return false, err
	}
	s.watch.put(userID, watchEntry{hit: hit, days: days, until: now.Add(watchTTL)})
	return hit, nil
}
