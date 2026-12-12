package migrate_test

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/migrate"
	"speedtoken/server/migrations"
)

const regenHint = "（archive/ 不应改动；确需改时在 server/ 下运行 DOCKER_CONTEXT=colima scripts/gen-baseline.sh 重新生成基线）"

// 基线清单与 archive/ 一致（CI 检查，不需要数据库）：有人往 archive/ 里加文件、改文件或手改基线，这里直接失败。
func TestBaselineManifestMatchesArchive(t *testing.T) {
	files, err := migrate.Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	base, err := migrate.LoadBaseline(migrations.FS, files)
	if err != nil {
		t.Fatalf("%v%s", err, regenHint)
	}
	if base == nil {
		t.Fatalf("migrations/baseline 缺少 baseline.sql / manifest.json%s", regenHint)
	}
	var archived int
	for _, f := range files {
		if f.Archived {
			archived++
		}
	}
	if archived == 0 || len(base.Manifest.Covers) != archived {
		t.Fatalf("基线覆盖 %d 个版本，archive/ 有 %d 个%s", len(base.Manifest.Covers), archived, regenHint)
	}
	if _, err := time.Parse(time.RFC3339Nano, base.Manifest.GeneratedFrom); err != nil {
		t.Fatalf("manifest generated_from: %v", err)
	}
	if _, err := time.Parse(time.RFC3339Nano, base.Manifest.GeneratedTo); err != nil {
		t.Fatalf("manifest generated_to: %v", err)
	}
}

// 不连数据库验证基线核对逻辑：改了归档文件、多了归档文件、新迁移版本号太小、手改基线都要报错。
func TestLoadBaselineDetectsDrift(t *testing.T) {
	good := synthFS()
	files, _ := migrate.Load(good)
	if b, err := migrate.LoadBaseline(good, files); err != nil || b == nil {
		t.Fatalf("good: %v %v", b, err)
	}
	cases := map[string]func(fstest.MapFS){
		"archive edited":     func(m fstest.MapFS) { m["archive/0002_b.sql"] = &fstest.MapFile{Data: []byte("SELECT 'edited'")} },
		"archive added":      func(m fstest.MapFS) { m["archive/0002_c.sql"] = &fstest.MapFile{Data: []byte("SELECT 1")} },
		"baseline edited":    func(m fstest.MapFS) { m[migrate.BaselineSQL] = &fstest.MapFile{Data: []byte("SELECT 1")} },
		"new before archive": func(m fstest.MapFS) { m["0001_z.sql"] = &fstest.MapFile{Data: []byte("SELECT 1")} },
	}
	for name, mut := range cases {
		m := synthFS()
		mut(m)
		files, err := migrate.Load(m)
		if err != nil {
			t.Fatalf("%s: load: %v", name, err)
		}
		if _, err := migrate.LoadBaseline(m, files); err == nil {
			t.Fatalf("%s: drift not detected", name)
		}
	}
	dup := synthFS()
	dup["0001_a.sql"] = &fstest.MapFile{Data: []byte("SELECT 1")}
	if _, err := migrate.Load(dup); err == nil {
		t.Fatal("same version in root and archive/ accepted")
	}
}

// synthFS：两个归档迁移 + 等价的基线 + 一个基线之后的新迁移。
func synthFS() fstest.MapFS {
	a := []byte("CREATE TABLE t_a (id int PRIMARY KEY);")
	b := []byte("CREATE TABLE t_b (id int PRIMARY KEY); INSERT INTO t_a VALUES (1);")
	base := []byte("CREATE TABLE t_a (id int PRIMARY KEY); CREATE TABLE t_b (id int PRIMARY KEY); INSERT INTO t_a VALUES (1), (100);")
	m := migrate.Manifest{BaselineSHA256: sum(base), Covers: []migrate.Covered{
		{Version: "0001_a", Checksum: sum(a)}, {Version: "0002_b", Checksum: sum(b)},
	}}
	return fstest.MapFS{
		"archive/0001_a.sql":  {Data: a},
		"archive/0002_b.sql":  {Data: b},
		migrate.BaselineSQL:   {Data: base},
		migrate.BaselineMeta:  {Data: mustJSON(m)},
		"0003_c.sql":          {Data: []byte("CREATE TABLE t_c (id int PRIMARY KEY);")},
		"baseline/README.md":  {Data: []byte("x")},
		"archive/notes.txt":   {Data: []byte("ignored")},
		"embed.go":            {Data: []byte("package migrations")},
		"archive/sub/x.sql":   {Data: []byte("SELECT 'nested dirs are ignored'")},
		"baseline/extra.json": {Data: []byte("{}")},
	}
}

// 全新的库走基线（基线里多插的 100 能看出来），已有库（只执行过 0001_a）照旧逐个补执行，半初始化的库报错。
func TestUpBaselineSelection(t *testing.T) {
	ctx := context.Background()

	fresh := dbtest.Empty(t)
	done, err := migrate.Up(ctx, fresh, synthFS(), nil)
	if err != nil || strings.Join(done, ",") != "baseline,0003_c" {
		t.Fatalf("fresh: %v %v", done, err)
	}
	if n := count(t, fresh, `SELECT count(*) FROM t_a WHERE id = 100`); n != 1 {
		t.Fatal("fresh DB did not use the baseline")
	}
	if n := count(t, fresh, `SELECT count(*) FROM schema_migrations`); n != 3 {
		t.Fatalf("schema_migrations rows %d", n)
	}
	if done, err := migrate.Up(ctx, fresh, synthFS(), nil); err != nil || len(done) != 0 {
		t.Fatalf("fresh rerun: %v %v", done, err)
	}

	existing := dbtest.Empty(t)
	only := fstest.MapFS{"archive/0001_a.sql": synthFS()["archive/0001_a.sql"]}
	if _, err := migrate.Up(ctx, existing, only, nil); err != nil {
		t.Fatal(err)
	}
	done, err = migrate.Up(ctx, existing, synthFS(), nil)
	if err != nil || strings.Join(done, ",") != "0002_b,0003_c" {
		t.Fatalf("existing: %v %v", done, err)
	}
	if n := count(t, existing, `SELECT count(*) FROM t_a WHERE id = 100`); n != 0 {
		t.Fatal("existing DB applied the baseline")
	}

	partial := dbtest.Empty(t)
	if _, err := partial.Exec(ctx, `CREATE TABLE stray (id int)`); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Up(ctx, partial, synthFS(), nil); err == nil || !strings.Contains(err.Error(), "stray") {
		t.Fatalf("partial DB not refused: %v", err)
	}
	if n := count(t, partial, `SELECT count(*) FROM pg_class WHERE relname = 't_a' AND relnamespace = current_schema()::regnamespace`); n != 0 {
		t.Fatal("partial DB got objects")
	}
	// 真实目录同样拒绝半初始化的库
	if _, err := migrate.Up(ctx, partial, migrations.FS, nil); err == nil {
		t.Fatal("partial DB not refused by real migrations")
	}
}

// 关键安全检查：归档链建的库（A）与基线建的库（B）结构与数据逐项一致；A 再用新目录执行 Up 无事可做。
//
// A、B 各用一个全新的临时数据库（与生产一样建在 public 里），而不是 dbtest 的共享库 + 隔离 schema：
// 个别历史迁移查 pg_constraint 时没按 schema 过滤（20261201000101_upstream_platforms 的两个约束），
// 在共享库里会被别的 schema 里的同名约束「骗过」而不建，只有独立的库才和生产行为一致。
// 另外再用 dbtest 的隔离 schema 走一次基线（C），确认去掉 schema 前缀后的基线在非 public 的 schema 里也建得一样。
func TestBaselineEquivalentToArchiveChain(t *testing.T) {
	ctx := context.Background()
	files, err := migrate.Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	base, err := migrate.LoadBaseline(migrations.FS, files)
	if err != nil || base == nil {
		t.Fatalf("baseline: %v", err)
	}

	// A：去掉 baseline/ 的目录 → 全新库也只能逐个执行 archive/ + 根目录
	chain := fstest.MapFS{}
	if err := fs.WalkDir(migrations.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(p, "baseline/") {
			return err
		}
		b, err := fs.ReadFile(migrations.FS, p)
		chain[p] = &fstest.MapFile{Data: b}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	a := tempDB(t)
	aFrom := now(t, a)
	doneA, err := migrate.Up(ctx, a, chain, nil)
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	aTo := now(t, a)
	if len(doneA) != len(files) {
		t.Fatalf("chain applied %d of %d", len(doneA), len(files))
	}

	b := tempDB(t)
	bStart := time.Now()
	bFrom := now(t, b)
	doneB, err := migrate.Up(ctx, b, migrations.FS, nil)
	bDur := time.Since(bStart)
	bTo := now(t, b)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if len(doneB) == 0 || doneB[0] != migrate.BaselineVersion {
		t.Fatalf("fresh DB did not use baseline: %v", doneB)
	}

	c := dbtest.Empty(t)
	if doneC, err := migrate.Up(ctx, c, migrations.FS, nil); err != nil || len(doneC) == 0 || doneC[0] != migrate.BaselineVersion {
		t.Fatalf("baseline in schema: %v %v", doneC, err)
	}

	// 日期分区按建库时刻的 UTC 日期滚动建：A、B、C 跨过 UTC 零点时分区窗口天然差一天，不算基线漂移，重跑即可
	if d0, d1 := aFrom.UTC().Format("2006-01-02"), now(t, c).UTC().Format("2006-01-02"); d0 != d1 {
		t.Skipf("建库期间跨过 UTC 零点（%s → %s），分区窗口不同，重跑", d0, d1)
	}
	sa, sb, sc := schemaSnapshot(t, a), schemaSnapshot(t, b), schemaSnapshot(t, c)
	compareSnap(t, "schema A/B", sa, sb)
	compareSnap(t, "schema B/C", sb, sc)

	gFrom, _ := time.Parse(time.RFC3339Nano, base.Manifest.GeneratedFrom)
	gTo, _ := time.Parse(time.RFC3339Nano, base.Manifest.GeneratedTo)
	// 基线库：基线部分的 now() 落在生成窗口，基线之后的根目录新迁移在测试时执行、落在本次建库窗口
	da, db := dataSnapshot(t, a, aFrom, aTo), dataSnapshot(t, b, gFrom, gTo, bFrom, bTo)
	compareSnap(t, "data A/B", da, db)
	cTo := now(t, c)
	compareSnap(t, "data B/C", db, dataSnapshot(t, c, gFrom, gTo, bFrom, cTo))
	rows := 0
	for _, v := range da {
		rows += len(v)
	}
	if len(da) < 50 || rows < 100 {
		t.Fatalf("only %d tables / %d rows compared", len(da), rows)
	}
	t.Logf("compared %d relations, %d columns, %d tables / %d rows; chain %s, baseline %s",
		len(sa["relations"]), len(sa["columns"]), len(da), rows, aTo.Sub(aFrom).Round(time.Millisecond), bDur.Round(time.Millisecond))

	// 已有库（A 是逐个执行出来的）换成新目录：无事可做、不报错
	again, err := migrate.Up(ctx, a, migrations.FS, nil)
	if err != nil || len(again) != 0 {
		t.Fatalf("existing DB rerun with new layout: %v %v", again, err)
	}
}

// tempDB 新建一个空数据库（测试结束删除），连接时区 UTC、search_path 默认（public）。
func tempDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := dbtest.URL()
	if url == "" {
		t.Skip("no test database (ST_TEST_DB_URL / ST_DB_URL)")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Skipf("test database unavailable: %v", err)
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Skipf("test database unavailable: %v", err)
	}
	name := "st_test_eq_" + strings.ToLower(ids.RandomToken(6))
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name+` TEMPLATE template0 ENCODING 'UTF8'`); err != nil {
		admin.Close()
		t.Fatalf("create database（等价测试需要 CREATEDB 权限）: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Logf("drop database %s: %v", name, err)
		}
		admin.Close()
	})
	return pool
}

func compareSnap(t *testing.T, what string, a, b map[string][]string) {
	t.Helper()
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var sorted []string
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	bad := 0
	for _, k := range sorted {
		onlyA, onlyB := lineDiff(a[k], b[k])
		if len(onlyA)+len(onlyB) > 0 {
			bad++
			if bad <= 10 {
				t.Errorf("%s %s 不一致：\n只在归档链：\n%s\n只在基线：\n%s", what, k, trunc(strings.Join(onlyA, "\n")), trunc(strings.Join(onlyB, "\n")))
			}
		}
	}
	if bad > 0 {
		t.Fatalf("%s：%d 项不一致", what, bad)
	}
}

// lineDiff 返回两组（已排序的）行各自多出来的行（按多重集合计）。
func lineDiff(a, b []string) (onlyA, onlyB []string) {
	n := map[string]int{}
	for _, x := range a {
		n[x]++
	}
	for _, y := range b {
		n[y]--
	}
	for _, x := range a {
		if n[x] > 0 {
			onlyA = append(onlyA, x)
			n[x]--
		}
	}
	for _, y := range b {
		if n[y] < 0 {
			onlyB = append(onlyB, y)
			n[y]++
		}
	}
	return onlyA, onlyB
}

func trunc(s string) string {
	if len(s) > 3000 {
		return s[:3000] + "…"
	}
	return s
}

// schemaSnapshot 从系统目录取当前 schema 的结构，schema 名换成 <S>。
func schemaSnapshot(t *testing.T, pool *pgxpool.Pool) map[string][]string {
	t.Helper()
	ctx := context.Background()
	var schema string
	if err := pool.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	// 只换带限定的写法（schema.对象、"schema".对象、search_path 里的 'schema'），不碰列名里恰好含 public 的情况
	norm := func(s string) string {
		s = strings.ReplaceAll(s, `"`+schema+`".`, "<S>.")
		s = strings.ReplaceAll(s, schema+".", "<S>.")
		return strings.ReplaceAll(s, "'"+schema+"'", "'<S>'")
	}
	queries := map[string]string{
		"relations": `
SELECT c.relname || ' kind=' || c.relkind::text || ' persist=' || c.relpersistence::text || ' part=' || c.relispartition
       || ' bound=' || coalesce(pg_get_expr(c.relpartbound, c.oid), '')
       || ' partkey=' || coalesce(CASE WHEN c.relkind = 'p' THEN pg_get_partkeydef(c.oid) END, '')
       || ' opts=' || coalesce(c.reloptions::text, '') || ' rls=' || c.relrowsecurity || '/' || c.relforcerowsecurity
       || ' acl=' || coalesce(c.relacl::text, '') || ' replident=' || c.relreplident::text
       || ' am=' || coalesce((SELECT amname FROM pg_am WHERE oid = c.relam), '')
  FROM pg_class c WHERE c.relnamespace = current_schema()::regnamespace AND c.relname <> 'schema_migrations' AND c.relname <> 'schema_migrations_pkey'
 ORDER BY 1`,
		"columns": `
SELECT c.relname || '.' || a.attname || ' #' || row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum)
       || ' ' || format_type(a.atttypid, a.atttypmod) || ' notnull=' || a.attnotnull
       || ' default=' || coalesce(pg_get_expr(d.adbin, d.adrelid), '') || ' identity=' || a.attidentity::text
       || ' generated=' || a.attgenerated::text || ' collation=' || coalesce(co.collname, '')
       || ' stat=' || a.attstattarget || ' storage=' || a.attstorage::text
  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
  LEFT JOIN pg_collation co ON co.oid = a.attcollation AND a.attcollation <> 0 AND co.collname <> 'default'
 WHERE c.relnamespace = current_schema()::regnamespace AND a.attnum > 0 AND NOT a.attisdropped AND c.relname <> 'schema_migrations'
   AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'c')
 ORDER BY 1`,
		"constraints": `
SELECT coalesce(c.relname, ty.typname, '') || ' ' || k.conname || ' ' || k.contype::text || ' ' || pg_get_constraintdef(k.oid)
       || ' deferrable=' || k.condeferrable || '/' || k.condeferred || ' valid=' || k.convalidated
  FROM pg_constraint k LEFT JOIN pg_class c ON c.oid = k.conrelid LEFT JOIN pg_type ty ON ty.oid = k.contypid
 WHERE k.connamespace = current_schema()::regnamespace AND coalesce(c.relname, '') <> 'schema_migrations'
 ORDER BY 1`,
		"indexes":   `SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND tablename <> 'schema_migrations' ORDER BY 1`,
		"functions": `SELECT CASE WHEN p.prokind = 'a' THEN 'aggregate ' || p.oid::regprocedure::text ELSE pg_get_functiondef(p.oid) END || ' acl=' || coalesce(p.proacl::text, '') FROM pg_proc p WHERE p.pronamespace = current_schema()::regnamespace AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_proc'::regclass AND e.objid = p.oid AND e.deptype = 'e') ORDER BY 1`,
		"triggers": `
SELECT pg_get_triggerdef(tg.oid) || ' enabled=' || tg.tgenabled::text FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid
 WHERE c.relnamespace = current_schema()::regnamespace AND NOT tg.tgisinternal ORDER BY 1`,
		"views":     `SELECT c.relname || ' ' || pg_get_viewdef(c.oid) FROM pg_class c WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('v', 'm') ORDER BY 1`,
		"sequences": `SELECT sequencename || ' ' || data_type || ' ' || start_value || ' ' || min_value || ' ' || max_value || ' ' || increment_by || ' ' || cycle || ' ' || cache_size || ' last=' || coalesce(last_value::text, 'null') FROM pg_sequences WHERE schemaname = current_schema() ORDER BY 1`,
		"seqowned": `
SELECT s.relname || ' owned by ' || c.relname || '.' || a.attname FROM pg_depend d
  JOIN pg_class s ON s.oid = d.objid AND s.relkind = 'S' JOIN pg_class c ON c.oid = d.refobjid
  JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.refobjsubid
 WHERE s.relnamespace = current_schema()::regnamespace AND d.deptype IN ('a', 'i') ORDER BY 1`,
		"types": `
SELECT t.typname || ' ' || t.typtype::text || ' ' || coalesce((SELECT string_agg(e.enumlabel, ',' ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid = t.oid), '')
       || ' base=' || CASE WHEN t.typtype = 'd' THEN format_type(t.typbasetype, t.typtypmod) ELSE '' END
       || ' notnull=' || t.typnotnull || ' default=' || coalesce(t.typdefault, '')
  FROM pg_type t WHERE t.typnamespace = current_schema()::regnamespace AND t.typtype IN ('e', 'd', 'r', 'm', 'c')
   AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = 'pg_type'::regclass AND e.objid = t.oid AND e.deptype = 'e')
   AND (t.typtype <> 'c' OR EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'c'))
 ORDER BY 1`,
		"comments": `
SELECT kind || ' ' || name || ' = ' || description FROM (
  SELECT 'rel' AS kind, c.relname || CASE WHEN d.objsubid > 0 THEN '.' || a.attname ELSE '' END AS name, d.description
    FROM pg_description d JOIN pg_class c ON d.classoid = 'pg_class'::regclass AND c.oid = d.objoid
    LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid
   WHERE c.relnamespace = current_schema()::regnamespace
  UNION ALL SELECT 'fn', p.oid::regprocedure::text, d.description FROM pg_description d JOIN pg_proc p ON d.classoid = 'pg_proc'::regclass AND p.oid = d.objoid WHERE p.pronamespace = current_schema()::regnamespace
  UNION ALL SELECT 'type', t.typname, d.description FROM pg_description d JOIN pg_type t ON d.classoid = 'pg_type'::regclass AND t.oid = d.objoid WHERE t.typnamespace = current_schema()::regnamespace
  UNION ALL SELECT 'con', k.conname, d.description FROM pg_description d JOIN pg_constraint k ON d.classoid = 'pg_constraint'::regclass AND k.oid = d.objoid WHERE k.connamespace = current_schema()::regnamespace
  UNION ALL SELECT 'trigger', tg.tgname, d.description FROM pg_description d JOIN pg_trigger tg ON d.classoid = 'pg_trigger'::regclass AND tg.oid = d.objoid JOIN pg_class c ON c.oid = tg.tgrelid WHERE c.relnamespace = current_schema()::regnamespace
) x ORDER BY 1`,
		"policies":   `SELECT tablename || ' ' || policyname || ' ' || permissive || ' ' || roles::text || ' ' || cmd || ' ' || coalesce(qual, '') || ' ' || coalesce(with_check, '') FROM pg_policies WHERE schemaname = current_schema() ORDER BY 1`,
		"rules":      `SELECT tablename || ' ' || rulename || ' ' || definition FROM pg_rules WHERE schemaname = current_schema() ORDER BY 1`,
		"extensions": `SELECT extname || ' ' || extversion FROM pg_extension ORDER BY 1`,
		"migrations": `SELECT version || ' ' || checksum FROM schema_migrations ORDER BY 1`,
		"inherits": `
SELECT c.relname || ' inherits ' || p.relname || ' #' || i.inhseqno FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent
 WHERE c.relnamespace = current_schema()::regnamespace ORDER BY 1`,
	}
	out := map[string][]string{}
	for k, q := range queries {
		rows, err := pool.Query(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		vals, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		for i := range vals {
			vals[i] = norm(vals[i])
		}
		sort.Strings(vals)
		out[k] = vals
	}
	if len(out["relations"]) < 100 || len(out["migrations"]) == 0 {
		t.Fatalf("snapshot too small: %d relations %d migrations", len(out["relations"]), len(out["migrations"]))
	}
	return out
}

// dataSnapshot 取当前 schema 每张普通表的全部行（JSON 文本、排序后比较）。
// 时间列（timestamptz / timestamp / date）落在建库窗口 [from, to] 或 [from2, to2] 里的值记成 <now>：
// 那是迁移执行时 now() 写入的（归档链在测试时执行，基线在生成时执行；基线之后的根目录新迁移在测试时执行，所以基线库要两个窗口），
// 其余时间值逐字比较。只有一个窗口时第二个窗口传同一个。
func dataSnapshot(t *testing.T, pool *pgxpool.Pool, from, to time.Time, more ...time.Time) map[string][]string {
	from2, to2 := from, to
	if len(more) == 2 {
		from2, to2 = more[0], more[1]
	}
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod)
  FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
 WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind = 'r' AND c.relname <> 'schema_migrations'
 ORDER BY c.relname, a.attnum`)
	if err != nil {
		t.Fatal(err)
	}
	type col struct{ table, name, typ string }
	cols, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (col, error) {
		var c col
		return c, r.Scan(&c.table, &c.name, &c.typ)
	})
	if err != nil {
		t.Fatal(err)
	}
	byTable := map[string][]col{}
	var tables []string
	for _, c := range cols {
		if _, ok := byTable[c.table]; !ok {
			tables = append(tables, c.table)
		}
		byTable[c.table] = append(byTable[c.table], c)
	}
	out := map[string][]string{}
	for _, tb := range tables {
		var sel []string
		for _, c := range byTable[tb] {
			id := pgx.Identifier{c.name}.Sanitize()
			switch {
			case strings.HasPrefix(c.typ, "timestamp with time zone"):
				sel = append(sel, fmt.Sprintf(`CASE WHEN %[1]s BETWEEN $1 AND $2 OR %[1]s BETWEEN $3 AND $4 THEN '<now>' ELSE %[1]s::text END AS %[1]s`, id))
			case strings.HasPrefix(c.typ, "timestamp without time zone"):
				sel = append(sel, fmt.Sprintf(`CASE WHEN %[1]s AT TIME ZONE 'UTC' BETWEEN $1 AND $2 OR %[1]s AT TIME ZONE 'UTC' BETWEEN $3 AND $4 THEN '<now>' ELSE %[1]s::text END AS %[1]s`, id))
			case c.typ == "date":
				sel = append(sel, fmt.Sprintf(`CASE WHEN %[1]s BETWEEN ($1 AT TIME ZONE 'UTC')::date AND ($2 AT TIME ZONE 'UTC')::date
					OR %[1]s BETWEEN ($3 AT TIME ZONE 'UTC')::date AND ($4 AT TIME ZONE 'UTC')::date THEN '<now>' ELSE %[1]s::text END AS %[1]s`, id))
			default:
				sel = append(sel, id)
			}
		}
		q := fmt.Sprintf(`SELECT to_jsonb(x)::text FROM (SELECT %s FROM %s) x`, strings.Join(sel, ", "), pgx.Identifier{tb}.Sanitize())
		var args []any
		if strings.Contains(q, "$1") {
			args = []any{from, to, from2, to2}
		}
		rows, err := pool.Query(ctx, q, args...)
		if err != nil {
			t.Fatalf("%s: %v", tb, err)
		}
		vals, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatalf("%s: %v", tb, err)
		}
		sort.Strings(vals)
		out[tb] = vals
	}
	return out
}

func now(t *testing.T, pool *pgxpool.Pool) time.Time {
	t.Helper()
	var ts time.Time
	if err := pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&ts); err != nil {
		t.Fatal(err)
	}
	return ts
}

func count(t *testing.T, pool *pgxpool.Pool, q string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}
