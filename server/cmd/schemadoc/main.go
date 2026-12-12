// schemadoc 生成 docs/表结构.md：在临时 schema 里执行全部迁移（全新 schema 走基线 + 之后的新迁移），按系统目录写出
// 每张表的列、类型、可空、默认值、注释、约束、索引、触发器与分区方式。
//
//	cd server && go run ./cmd/schemadoc                # 连 ST_TEST_DB_URL，未设置时用 server/.env 的 ST_DB_URL
//	cd server && go run ./cmd/schemadoc -check         # 只比对，不一致时退出码 1
//
// 只在库里建一个随机名的 schema（st_schemadoc_xxx），写完即删，不碰 public 里的数据。
// 新增迁移后重新生成一次并随迁移一起提交。
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/migrate"
	"speedtoken/server/migrations"
)

const defaultOut = "../docs/表结构.md"

func main() {
	out := flag.String("out", defaultOut, "输出文件（相对 server/）")
	check := flag.Bool("check", false, "只比对，不一致时退出码 1")
	flag.Parse()
	url := os.Getenv("ST_TEST_DB_URL")
	if url == "" {
		if cfg, err := config.Load(); err == nil {
			url = cfg.DBURL
		}
	}
	if url == "" {
		fmt.Fprintln(os.Stderr, "schemadoc: 需要 ST_TEST_DB_URL 或 server/.env 的 ST_DB_URL")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	doc, err := build(ctx, url)
	if err != nil {
		fmt.Fprintln(os.Stderr, "schemadoc:", err)
		os.Exit(2)
	}
	if *check {
		old, _ := os.ReadFile(*out)
		if !bytes.Equal(old, []byte(doc)) {
			fmt.Fprintf(os.Stderr, "schemadoc: %s 与当前迁移不一致，请运行 go run ./cmd/schemadoc 重新生成\n", *out)
			os.Exit(1)
		}
		return
	}
	if err := os.WriteFile(*out, []byte(doc), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "schemadoc:", err)
		os.Exit(2)
	}
	fmt.Println("schemadoc: 已写入", *out)
}

func build(ctx context.Context, url string) (string, error) {
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		return "", err
	}
	defer admin.Close()
	schema := "st_schemadoc_" + strings.ToLower(ids.RandomToken(6))
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		return "", err
	}
	defer admin.Exec(context.WithoutCancel(ctx), `DROP SCHEMA `+schema+` CASCADE`) //nolint:errcheck
	if _, err := admin.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS btree_gist`); err != nil {
		return "", err
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return "", err
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer pool.Close()
	if _, err := migrate.Up(ctx, pool, migrations.FS, nil); err != nil {
		return "", err
	}
	return render(ctx, pool, schema)
}

type table struct {
	name, kind, comment, partKey string
	cols                         []column
	cons                         []string
	idx                          []string
	trg                          []string
	partitions                   int
}

type column struct{ name, typ, null, def, comment string }

func queryStrings(ctx context.Context, pool *pgxpool.Pool, q string, args ...any) ([][]string, error) {
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		r := make([]string, len(vals))
		for i, v := range vals {
			if v != nil {
				r[i] = fmt.Sprint(v)
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func render(ctx context.Context, pool *pgxpool.Pool, schema string) (string, error) {
	strip := func(s string) string { return strings.ReplaceAll(s, schema+".", "") }
	tabs := map[string]*table{}
	rows, err := queryStrings(ctx, pool, `
SELECT c.relname, c.relkind::text, coalesce(obj_description(c.oid, 'pg_class'), ''),
       CASE WHEN c.relkind = 'p' THEN pg_get_partkeydef(c.oid) ELSE '' END,
       (SELECT count(*) FROM pg_inherits i WHERE i.inhparent = c.oid)::text
  FROM pg_class c
 WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm') AND NOT c.relispartition
   AND c.relname <> 'schema_migrations'`)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		t := &table{name: r[0], kind: r[1], comment: r[2], partKey: r[3]}
		fmt.Sscan(r[4], &t.partitions)
		tabs[t.name] = t
	}
	rows, err = queryStrings(ctx, pool, `
SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod), CASE WHEN a.attnotnull THEN '否' ELSE '是' END,
       coalesce(pg_get_expr(d.adbin, d.adrelid), CASE WHEN a.attidentity <> '' THEN 'identity' ELSE '' END),
       coalesce(col_description(c.oid, a.attnum), '')
  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
 WHERE c.relnamespace = current_schema()::regnamespace AND a.attnum > 0 AND NOT a.attisdropped
 ORDER BY c.relname, a.attnum`)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if t := tabs[r[0]]; t != nil {
			t.cols = append(t.cols, column{r[1], r[2], r[3], strip(r[4]), r[5]})
		}
	}
	rows, err = queryStrings(ctx, pool, `
SELECT c.relname, k.conname, CASE k.contype WHEN 'p' THEN '主键' WHEN 'u' THEN '唯一' WHEN 'f' THEN '外键' WHEN 'c' THEN '检查' WHEN 'x' THEN '排他' ELSE k.contype::text END,
       pg_get_constraintdef(k.oid)
  FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
 WHERE c.relnamespace = current_schema()::regnamespace AND k.contype <> 'n'
 ORDER BY c.relname, CASE k.contype WHEN 'p' THEN 0 WHEN 'u' THEN 1 WHEN 'f' THEN 2 WHEN 'x' THEN 3 ELSE 4 END, k.conname`)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if t := tabs[r[0]]; t != nil {
			t.cons = append(t.cons, fmt.Sprintf("%s `%s`：`%s`", r[2], r[1], strip(r[3])))
		}
	}
	rows, err = queryStrings(ctx, pool, `
SELECT c.relname, i.relname, pg_get_indexdef(i.oid)
  FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class c ON c.oid = x.indrelid
 WHERE c.relnamespace = current_schema()::regnamespace
   AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.oid AND k.contype IN ('p', 'u', 'x'))
 ORDER BY c.relname, i.relname`)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if t := tabs[r[0]]; t != nil {
			def := strip(r[2])
			if _, after, ok := strings.Cut(def, " USING "); ok {
				def = after
			}
			t.idx = append(t.idx, fmt.Sprintf("`%s`：`%s`", r[1], def))
		}
	}
	rows, err = queryStrings(ctx, pool, `
SELECT c.relname, tg.tgname, pg_get_triggerdef(tg.oid)
  FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid
 WHERE c.relnamespace = current_schema()::regnamespace AND NOT tg.tgisinternal
 ORDER BY c.relname, tg.tgname`)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if t := tabs[r[0]]; t != nil {
			def := strip(r[2])
			if i := strings.Index(def, " BEFORE "); i > 0 {
				def = def[i+1:]
			} else if i := strings.Index(def, " AFTER "); i > 0 {
				def = def[i+1:]
			}
			t.trg = append(t.trg, fmt.Sprintf("`%s`：`%s`", r[1], def))
		}
	}

	// 按表名第一段分组（复数并到单数）；只有一张表的段归入「其他」
	first := map[string]bool{}
	for name := range tabs {
		g, _, _ := strings.Cut(name, "_")
		first[g] = true
	}
	groups := map[string][]string{}
	for name := range tabs {
		g, _, _ := strings.Cut(name, "_")
		if t := strings.TrimSuffix(g, "s"); t != g && first[t] {
			g = t // listings → listing、wallets → wallet
		}
		groups[g] = append(groups[g], name)
	}
	var keys []string
	var other []string
	for g, names := range groups {
		if len(names) == 1 {
			other = append(other, names...)
			continue
		}
		keys = append(keys, g)
	}
	sort.Strings(keys)
	sort.Strings(other)
	if len(other) > 0 {
		groups["其他"] = other
		keys = append(keys, "其他")
	}

	var b strings.Builder
	b.WriteString("# 表结构\n\n")
	b.WriteString("> 由 `server/cmd/schemadoc` 生成，不要手改。新增迁移后在 `server/` 下运行 `go run ./cmd/schemadoc` 重新生成并随迁移一起提交" +
		"（连 `ST_TEST_DB_URL`，未设置时用 `server/.env` 的 `ST_DB_URL`；只在临时 schema 里执行迁移，写完即删）。\n")
	b.WriteString("> 内容取自全新的库执行全部迁移后的系统目录（基线 `server/migrations/baseline/` + 之后的新迁移）。列与表的「说明」来自 SQL 里的 `COMMENT ON`；" +
		"没写 COMMENT 的列请看对应迁移文件里的行内注释（`server/migrations/archive/`）。按日期建的分区子表不单列，只在父表注明分区键。\n\n")
	var nt, nc int
	for _, t := range tabs {
		nt++
		nc += len(t.cols)
	}
	fmt.Fprintf(&b, "共 %d 张表 / 视图，%d 列。\n\n## 目录\n\n", nt, nc)
	for _, g := range keys {
		names := groups[g]
		sort.Strings(names)
		var links []string
		for _, n := range names {
			links = append(links, "["+n+"](#"+n+")")
		}
		fmt.Fprintf(&b, "- **%s**（%d）：%s\n", g, len(names), strings.Join(links, "、"))
	}
	for _, g := range keys {
		names := groups[g]
		sort.Strings(names)
		fmt.Fprintf(&b, "\n## %s\n", g)
		for _, n := range names {
			writeTable(&b, tabs[n])
		}
	}
	return b.String(), nil
}

func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\n", "<br>")
}

func writeTable(b *strings.Builder, t *table) {
	kind := ""
	switch t.kind {
	case "v":
		kind = "（视图）"
	case "m":
		kind = "（物化视图）"
	case "p":
		kind = "（分区表）"
	}
	fmt.Fprintf(b, "\n### %s\n\n", t.name)
	if kind != "" || t.comment != "" {
		fmt.Fprintf(b, "%s%s\n\n", kind, cell(t.comment))
	}
	if t.partKey != "" {
		fmt.Fprintf(b, "分区键：`%s`（子表由 `st_ensure_partitions_all()` 按日期建）\n\n", t.partKey)
	}
	b.WriteString("| 列 | 类型 | 可空 | 默认值 | 说明 |\n|---|---|---|---|---|\n")
	for _, c := range t.cols {
		def := ""
		if c.def != "" {
			def = "`" + cell(c.def) + "`"
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s |\n", c.name, cell(c.typ), c.null, def, cell(c.comment))
	}
	for _, sec := range []struct {
		title string
		items []string
	}{{"约束", t.cons}, {"索引", t.idx}, {"触发器", t.trg}} {
		if len(sec.items) == 0 {
			continue
		}
		fmt.Fprintf(b, "\n%s：\n\n", sec.title)
		for _, it := range sec.items {
			fmt.Fprintf(b, "- %s\n", cell(it))
		}
	}
}
