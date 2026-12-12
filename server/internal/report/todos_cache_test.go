package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 员工待办短缓存——ttl 内复用；?fresh=1 不读缓存；写请求结束后作废；运营总览 ?todos=0 不附带待办。
func TestAdminTodosShortCache(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	fin := staffRow(t, f, "fin", enum.RoleFinance)
	f.h.todos = newTodosCache(10 * time.Second)
	ctx := testfx.StaffCtx(bg, fin, enum.RoleFinance)
	addUnmatched := func() {
		imp := ids.New()
		if _, err := p.Exec(bg, `INSERT INTO bank_imports (id, import_no, kind, object_key, file_sha256, row_count, total_amount, uploaded_by)
			VALUES ($1, $2, 2, 'k', $3, 1, 1000000, $4)`, imp, "BI"+ids.Encode(imp), ids.Encode(imp), fin); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(bg, `INSERT INTO bank_import_rows (id, import_id, kind, line_no, serial, amount, state) VALUES ($1, $2, 2, 2, $3, 1000000, 2)`,
			ids.New(), imp, "S"+ids.Encode(ids.New())); err != nil {
			t.Fatal(err)
		}
	}
	count := func(url string) int64 {
		r := call(t, f.h.adminTodosOnly, ctx, url)
		if r.Code != 200 {
			t.Fatalf("%d %s", r.Code, r.Raw)
		}
		if x := todoTypes(r, "items")["bank_rows_unmatched"]; x != nil {
			return num(x["count"])
		}
		return 0
	}
	addUnmatched()
	if n := count("/api/admin/todos"); n != 1 {
		t.Fatalf("first read = %d", n)
	}
	addUnmatched()
	if n := count("/api/admin/todos"); n != 1 {
		t.Fatalf("within ttl should reuse cache, got %d", n)
	}
	if n := count("/api/admin/todos?fresh=1"); n != 2 {
		t.Fatalf("fresh=1 should bypass cache, got %d", n)
	}
	addUnmatched()
	// 写请求结束后计数变化（app.bumpOnWrite，见 app/router_test.go）：缓存里记的计数对不上就作废
	f.h.todos.mu.Lock()
	for k, e := range f.h.todos.m {
		e.gen = app.WriteGeneration() + 1
		f.h.todos.m[k] = e
	}
	f.h.todos.mu.Unlock()
	if n := count("/api/admin/todos"); n != 3 {
		t.Fatalf("after a write the cache should be dropped, got %d", n)
	}
	// 运营总览：默认附带待办（与改动前一致），?todos=0 不附带
	r := call(t, f.h.adminOverview, ctx, "/api/admin/overview?range=7d&fresh=1")
	if todoTypes(r, "todos")["bank_rows_unmatched"] == nil {
		t.Fatalf("overview should still include todos by default: %s", r.Raw)
	}
	r = call(t, f.h.adminOverview, ctx, "/api/admin/overview?range=7d&todos=0")
	if r.Code != 200 || len(r.Body["todos"].([]any)) != 0 {
		t.Fatalf("todos=0: %s", r.Raw)
	}
}

// 两个 api 实例。另一台处理了写请求（只动了 Redis 里的共用写计数、本进程计数没变），本台的缓存也要作废。
func TestAdminTodosCacheSharedGeneration(t *testing.T) {
	f := setup(t)
	rdb := testfx.Redis(t)
	if rdb == nil {
		t.Skip("测试 Redis 连不上（ST_TEST_REDIS_URL，默认 127.0.0.1:16379/15）")
	}
	bg := context.Background()
	key := "test:write_gen:" + ids.Encode(ids.New())
	old := app.SharedWriteGenKey
	app.SharedWriteGenKey = key
	t.Cleanup(func() { app.SharedWriteGenKey = old; _ = rdb.Del(bg, key).Err() })
	f.d.Redis = rdb
	fin := staffRow(t, f, "fin2", enum.RoleFinance)
	f.h.todos = newTodosCache(10 * time.Second)
	ctx := testfx.StaffCtx(bg, fin, enum.RoleFinance)
	p := f.d.DB
	addUnmatched := func() {
		imp := ids.New()
		if _, err := p.Exec(bg, `INSERT INTO bank_imports (id, import_no, kind, object_key, file_sha256, row_count, total_amount, uploaded_by)
			VALUES ($1, $2, 2, 'k', $3, 1, 1000000, $4)`, imp, "BI"+ids.Encode(imp), ids.Encode(imp), fin); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(bg, `INSERT INTO bank_import_rows (id, import_id, kind, line_no, serial, amount, state) VALUES ($1, $2, 2, 2, $3, 1000000, 2)`,
			ids.New(), imp, "S"+ids.Encode(ids.New())); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int64 {
		r := call(t, f.h.adminTodosOnly, ctx, "/api/admin/todos")
		if r.Code != 200 {
			t.Fatalf("%d %s", r.Code, r.Raw)
		}
		if x := todoTypes(r, "items")["bank_rows_unmatched"]; x != nil {
			return num(x["count"])
		}
		return 0
	}
	addUnmatched()
	if n := count(); n != 1 {
		t.Fatalf("first read = %d", n)
	}
	addUnmatched()
	if n := count(); n != 1 {
		t.Fatalf("within ttl should reuse cache, got %d", n)
	}
	// 另一台实例处理完一个写请求
	if err := rdb.Incr(bg, key).Err(); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 2 {
		t.Fatalf("shared generation changed, cache should be dropped, got %d", n)
	}
}
