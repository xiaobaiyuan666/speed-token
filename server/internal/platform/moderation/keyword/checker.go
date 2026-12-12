package keyword

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/moderation"
)

// Name 是 content_hits.provider 里词库命中的值。
const Name = "keyword"

// ReloadEvery 是从 content_safety_words 重新加载词表的间隔。
const ReloadEvery = 60 * time.Second

// retryEvery 是加载失败后的重试间隔（失败时沿用上一版词表）。
const retryEvery = 10 * time.Second

// Checker 是词库层的 moderation.Checker：持有一个可原子替换的 Matcher。
//
//   - NewLoader：从 content_safety_words 加载启用的词；第一次用到时同步加载，之后过期（ReloadEvery）就在后台协程里换新
//     （惰性，不需要常驻协程；同一时刻最多一个加载）。加载出错时沿用上一版（第一次就出错时是空词表，retryEvery 后重试），
//     只记日志不报错：词库层不会失败。
//   - NewStatic：固定词表（测试用）。
//
// 管理端改了词库后可以调 Reload 让本进程立即生效；其他 api 实例最多 ReloadEvery 后生效。nil *Checker 等于空词表。
type Checker struct {
	q    db.Querier // nil = 固定词表
	log  *slog.Logger
	now  func() time.Time
	cur  atomic.Pointer[Matcher]
	next atomic.Int64 // 下次该重新加载的时间（UnixNano）
	busy atomic.Bool
	mu   sync.Mutex // 第一次加载
}

var _ moderation.Checker = (*Checker)(nil)

// NewLoader 构造从数据库加载词表的 Checker（app.Deps.Keyword）。log 可为 nil。
func NewLoader(q db.Querier, log *slog.Logger) *Checker {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Checker{q: q, log: log, now: time.Now}
}

// NewStatic 构造固定词表的 Checker（测试；不会重新加载）。
func NewStatic(words ...Word) *Checker {
	c := &Checker{now: time.Now}
	c.cur.Store(Build(words))
	return c
}

// LoadWords 读 content_safety_words 里启用的词。
func LoadWords(ctx context.Context, q db.Querier) ([]Word, error) {
	rows, err := q.Query(ctx, `SELECT word, category FROM content_safety_words WHERE enabled`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Word
	for rows.Next() {
		var w Word
		if err := rows.Scan(&w.Text, &w.Category); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Reload 立即从数据库重新加载（同步）。固定词表时什么都不做。
func (c *Checker) Reload(ctx context.Context) error {
	if c == nil || c.q == nil {
		return nil
	}
	words, err := LoadWords(ctx, c.q)
	if err != nil {
		c.next.Store(c.now().Add(retryEvery).UnixNano())
		if c.cur.Load() == nil {
			c.cur.Store(Build(nil))
		}
		c.log.Warn("内容安全词库加载失败，沿用上一版", "err", err)
		return err
	}
	c.cur.Store(Build(words))
	c.next.Store(c.now().Add(ReloadEvery).UnixNano())
	return nil
}

// Matcher 返回当前词表。nil *Checker 返回 nil（nil *Matcher 等于空词表，可以直接 Match / NewStream）。
func (c *Checker) Matcher(ctx context.Context) *Matcher {
	if c == nil {
		return nil
	}
	m := c.cur.Load()
	if m == nil && c.q != nil {
		c.mu.Lock()
		if m = c.cur.Load(); m == nil {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			_ = c.Reload(lctx)
			cancel()
			m = c.cur.Load()
		}
		c.mu.Unlock()
		return m
	}
	if c.q != nil && c.now().UnixNano() >= c.next.Load() && c.busy.CompareAndSwap(false, true) {
		go func() {
			defer c.busy.Store(false)
			lctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = c.Reload(lctx)
		}()
	}
	return m
}

// Name 实现 moderation.Checker。
func (*Checker) Name() string { return Name }

// Check 实现 moderation.Checker：命中任何词即 block / high，Labels 是命中词条的分类（去重排序），ProviderReqID 为空。
// 不限长度（不用切片），永不返回错误。
func (c *Checker) Check(ctx context.Context, req moderation.Req) (moderation.Verdict, error) {
	return VerdictOf(c.Matcher(ctx).Match(req.Text)), nil
}

// VerdictOf 把词库命中换成审核结论（流式命中用 StreamHit.Hit 收集后同样调用）。
func VerdictOf(hits []Hit) moderation.Verdict {
	if len(hits) == 0 {
		return moderation.Verdict{Suggestion: moderation.SuggestPass, Level: moderation.LevelNone, Labels: []string{}}
	}
	return moderation.Verdict{Hit: true, Suggestion: moderation.SuggestBlock, Level: moderation.LevelHigh, Labels: HitCategories(hits)}
}
