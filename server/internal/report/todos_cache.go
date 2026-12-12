package report

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"speedtoken/server/internal/app"
)

// 员工待办短缓存：adminTodos 约 30 条统计 SQL 串行执行，工作台一次进页、顶栏 60 秒轮询、切换路由都会算一遍。
// 同一员工、同一视角在 ttl 内复用上次结果；任何写请求（用户端、管理端的非 GET 接口）结束后整体作废（app.WriteGeneration），
// 所以自己刚审核 / 驳回完再刷新，看到的就是新数字；后台任务（worker 进程）新产生的待办最多晚 ttl 出现。
// 带 ?fresh=1 时不读缓存（工作台操作后的刷新）。员工通知任务（staffnotify）不走缓存。
//
// ttl 取环境变量 ST_ADMIN_TODOS_CACHE_SEC（秒，默认 10；0 关闭，端到端测试用 0，因为它会直接改库再读待办）。
//
// 多实例（生产 api-a、api-b 两个实例，边界层轮询分发）：缓存在各实例进程内，写请求可能落在另一台。
// 所以除了本进程计数，还比对 Redis 里全部实例共用的写计数（app.SharedWriteGeneration）：任何一台处理完写请求，两台的缓存都作废。
// Redis 读不到时退回只看本进程计数，此时另一台的写最多晚 ttl（10 秒）反映出来。

const defaultTodosCacheTTL = 10 * time.Second

type todosCacheEntry struct {
	at    time.Time
	gen   uint64
	sgen  uint64 // 共用写计数（Redis）；sok=false 表示当时读不到
	sok   bool
	items []AdminTodo
}

type todosCache struct {
	ttl time.Duration
	mu  sync.Mutex
	m   map[string]todosCacheEntry
}

func newTodosCache(ttl time.Duration) *todosCache {
	if ttl <= 0 {
		return nil
	}
	return &todosCache{ttl: ttl, m: map[string]todosCacheEntry{}}
}

// todosCacheTTLFromEnv 读 ST_ADMIN_TODOS_CACHE_SEC；不合法时用默认值。
func todosCacheTTLFromEnv() time.Duration {
	v := os.Getenv("ST_ADMIN_TODOS_CACHE_SEC")
	if v == "" {
		return defaultTodosCacheTTL
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return defaultTodosCacheTTL
	}
	return time.Duration(n) * time.Second
}

func todosCacheKey(view roleView, me int64) string {
	return fmt.Sprintf("%t%t%t|%d", view.money, view.ops, view.super, me)
}

// cachedAdminTodos 是带短缓存的 adminTodos。返回的是副本，并按 now 重算「已超期 / 快到期」。
func (h *handlers) cachedAdminTodos(ctx context.Context, now time.Time, view roleView, me int64, fresh bool) ([]AdminTodo, error) {
	c := h.todos
	if c == nil {
		return h.adminTodos(ctx, now, view, me)
	}
	key := todosCacheKey(view, me)
	gen := app.WriteGeneration()
	sgen, sok := app.SharedWriteGeneration(ctx, h.d)
	if !fresh {
		c.mu.Lock()
		e, ok := c.m[key]
		c.mu.Unlock()
		if ok && e.gen == gen && e.sok == sok && e.sgen == sgen && now.Sub(e.at) >= 0 && now.Sub(e.at) < c.ttl {
			return remarkTodos(e.items, now), nil
		}
	}
	items, err := h.adminTodos(ctx, now, view, me)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	// 计算期间有写请求结束：gen 已经变了，这份结果下次读时会被当成过期
	c.m[key] = todosCacheEntry{at: now, gen: gen, sgen: sgen, sok: sok, items: remarkTodos(items, now)}
	if len(c.m) > 512 { // 员工数有限，防御性清理
		for k, v := range c.m {
			if now.Sub(v.at) >= c.ttl {
				delete(c.m, k)
			}
		}
	}
	c.mu.Unlock()
	return items, nil
}

// remarkTodos 复制一份并按 now 重算到期标记（DueAt 不变，只重算 Overdue / DueSoon）。
func remarkTodos(items []AdminTodo, now time.Time) []AdminTodo {
	out := make([]AdminTodo, len(items))
	copy(out, items)
	for i := range out {
		out[i].Overdue, out[i].DueSoon = false, false
	}
	markDue(out, now)
	return out
}
