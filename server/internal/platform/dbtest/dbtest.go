// Package dbtest 给需要数据库的测试提供一个隔离的 schema：建一个随机名的 schema、执行全部迁移（全新 schema 走迁移基线）、测试结束后删除。
//
//	pool := dbtest.New(t)   // 连不上数据库时 t.Skip
//
// 连接串取 ST_TEST_DB_URL，未设置时取 server/.env 里的 ST_DB_URL（本机 15432 业务库）。
// 测试只在自己的 schema 里建表写数据，不碰 public 里的开发数据。
package dbtest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/migrate"
	"speedtoken/server/migrations"
)

// URL 返回测试库连接串；没有则返回空串。
func URL() string {
	if u := os.Getenv("ST_TEST_DB_URL"); u != "" {
		return u
	}
	cfg, err := config.Load()
	if err != nil {
		return ""
	}
	return cfg.DBURL
}

// New 创建隔离 schema 并执行全部迁移，返回 search_path 指向它的连接池。
// 全新的 schema 走迁移基线（migrations/baseline），不逐个执行 archive/ 里的历史迁移。
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool := Empty(t)
	// 迁移单独给 5 分钟：go test ./... 默认按 CPU 数并行跑包，每个包都在自己的 schema 里从零建库，
	// 机器忙时并发 DDL 互相拖慢，60 秒不够。
	mctx, mcancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer mcancel()
	if _, err := migrate.Up(mctx, pool, migrations.FS, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// 生产默认开着单管理员模式（同一人可以自己复核）。测试默认关掉，原有测试照旧验证四眼规则；
	// 要测单管理员模式的调用 SingleAdmin(t, pool, true)。
	SingleAdmin(t, pool, false)
	return pool
}

// NewWithUsageMonths 为固定时钟的测试补建指定的 UTC 用量月份。
// 迁移只在数据库当前月份附近预建分区，不能保证覆盖历史账期。
func NewWithUsageMonths(t testing.TB, months ...string) *pgxpool.Pool {
	t.Helper()
	pool := New(t)
	for _, month := range months {
		start, err := time.Parse("2006-01", month)
		if err != nil {
			t.Fatalf("invalid usage month %q: %v", month, err)
		}
		// 使用与迁移相同的分区名和边界，已预建的月份无需重建。
		sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS usage_records_%s PARTITION OF usage_records
			FOR VALUES FROM ('%s') TO ('%s')`, start.Format("200601"), start.Format(time.RFC3339), start.AddDate(0, 1, 0).Format(time.RFC3339))
		if _, err := pool.Exec(context.Background(), sql); err != nil {
			t.Fatalf("create usage partition for %s: %v", month, err)
		}
	}
	return pool
}

// Empty 创建隔离 schema（不执行迁移），返回 search_path 指向它（再带上 public，btree_gist 装在那里）的连接池；
// 测试结束后删除 schema。迁移相关测试用它分别走归档链与基线建库。
func Empty(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := URL()
	if url == "" {
		t.Skip("no test database (ST_TEST_DB_URL / ST_DB_URL)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Skipf("test database unavailable: %v", err)
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Skipf("test database unavailable: %v", err)
	}
	schema := "st_test_" + strings.ToLower(ids.RandomToken(6))
	if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE SCHEMA %s`, schema)); err != nil {
		admin.Close()
		t.Fatalf("create schema: %v", err)
	}
	// btree_gist 可能已装在 public；search_path 带上 public 才能找到它的算子类
	if _, err := admin.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS btree_gist`); err != nil {
		t.Logf("btree_gist: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	db.UTCTimes(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		if _, err := admin.Exec(cctx, fmt.Sprintf(`DROP SCHEMA %s CASCADE`, schema)); err != nil {
			t.Logf("drop schema %s: %v", schema, err)
		}
		admin.Close()
	})
	return pool
}

// SingleAdmin 设置单管理员模式开关 approval_single_admin。直接写表，不经设置缓存。
func SingleAdmin(t testing.TB, pool *pgxpool.Pool, on bool) {
	t.Helper()
	v := "false"
	if on {
		v = "true"
	}
	if _, err := pool.Exec(context.Background(), `UPDATE system_settings SET value = $1::jsonb WHERE key = 'approval_single_admin'`, v); err != nil {
		t.Fatalf("set approval_single_admin: %v", err)
	}
}

// NonOwner 返回一个以「非属主」角色连同一 schema 的连接池，模拟生产里业务层的 st_app：
// 对 schema 只有 USAGE，对表只有增删改查、对序列只有取号，不是任何表的属主；再给 st_drop_partition 的 EXECUTE。
// 用来验证需要属主权限的操作（删分区等）在生产账号下也能跑。角色测试结束后删除。
func NonOwner(t testing.TB, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var schema string
	if err := pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	role := "st_test_app_" + strings.ToLower(ids.RandomToken(6))
	for _, q := range []string{
		fmt.Sprintf(`CREATE ROLE %s NOLOGIN`, role),
		fmt.Sprintf(`GRANT %s TO current_user`, role),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, schema, role),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s`, schema, role),
		fmt.Sprintf(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %s TO %s`, schema, role),
		fmt.Sprintf(`GRANT EXECUTE ON FUNCTION %s.st_drop_partition(text, text) TO %s`, schema, role),
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			if strings.HasPrefix(q, "CREATE ROLE") {
				t.Skipf("cannot create test role: %v", err)
			}
			t.Fatalf("%s: %v", q, err)
		}
	}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["role"] = role
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Close()
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		// schema 还在（dbtest.New 的清理后注册先执行）：先撤掉角色在 schema 里的全部授权再删角色
		_, _ = pool.Exec(cctx, fmt.Sprintf(`DROP OWNED BY %s`, role))
		if _, err := pool.Exec(cctx, fmt.Sprintf(`DROP ROLE %s`, role)); err != nil {
			t.Logf("drop role %s: %v", role, err)
		}
	})
	return p
}
