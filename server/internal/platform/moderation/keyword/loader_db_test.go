package keyword

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
)

// 从 content_safety_words 加载启用的词；过期后在后台换新；加载失败沿用上一版。
func TestLoaderDB(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	ins := func(word, cat string, enabled bool) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO content_safety_words (id, word, category, enabled) VALUES ($1, $2, $3, $4)`,
			ids.New(), Normalize(word), cat, enabled); err != nil {
			t.Fatal(err)
		}
	}
	ins(moderation.MarkerHit, CatContraband, true)
	ins("停用词", CatOther, false)
	// 规范化后唯一
	if _, err := pool.Exec(ctx, `INSERT INTO content_safety_words (id, word, category) VALUES ($1, $2, 'other')`, ids.New(), Normalize("st moderation hit")); err == nil {
		t.Fatal("规范化后重复应被唯一索引拒绝")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO content_safety_words (id, word, category) VALUES ($1, 'x', 'bogus')`, ids.New()); err == nil {
		t.Fatal("分类不在列表里应被拒绝")
	}
	now := time.Now()
	c := NewLoader(pool, nil)
	c.now = func() time.Time { return now }
	if v, _ := c.Check(ctx, moderation.Req{Text: "x " + moderation.MarkerHit}); !v.Hit || v.Labels[0] != CatContraband {
		t.Fatalf("%+v", v)
	}
	if v, _ := c.Check(ctx, moderation.Req{Text: "停用词"}); v.Hit {
		t.Fatal("停用的词不加载")
	}
	ins("新词", CatFraud, true)
	if c.Matcher(ctx).Len() != 1 {
		t.Fatal("未过期不重新加载")
	}
	now = now.Add(ReloadEvery)
	c.Matcher(ctx) // 触发后台加载
	deadline := time.Now().Add(3 * time.Second)
	for c.Matcher(ctx).Len() != 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.Matcher(ctx).Len() != 2 {
		t.Fatal("过期后应重新加载")
	}
	// 管理端改动后立即生效
	if _, err := pool.Exec(ctx, `UPDATE content_safety_words SET enabled = false WHERE word = $1`, Normalize("新词")); err != nil {
		t.Fatal(err)
	}
	if err := c.Reload(ctx); err != nil || c.Matcher(ctx).Len() != 1 {
		t.Fatal(err)
	}
	// 加载失败沿用上一版
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.Reload(cctx); err == nil || c.Matcher(ctx).Len() != 1 {
		t.Fatal("失败应沿用上一版")
	}
}
