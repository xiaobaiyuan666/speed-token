// genbaseline 生成迁移基线 server/migrations/baseline/{baseline.sql,manifest.json}。
//
// 一般不直接运行，用 server/scripts/gen-baseline.sh：它起一个与生产同版本的临时 Postgres 容器，再调本程序。
//
//	go run ./cmd/genbaseline -db <空库连接串> -pgdump "docker exec <容器> pg_dump -U postgres -d st" -postgres "16.15"
//
// 步骤：
//  1. 在 -db 指向的库里建 schema st_baseline_src，search_path 指向它，依次执行 migrations/archive/ 全部文件。
//  2. 删掉按日期建的分区子表（基线里不能写死生成那天的分区），改在基线末尾调 st_ensure_partitions_all() 现建；
//     先在回滚的事务里确认这样建出来的分区与归档链建的完全一样。
//  3. pg_dump --schema=st_baseline_src（结构 + 数据，INSERT 形式，--no-owner --no-privileges，不含 schema_migrations），
//     去掉 schema 前缀（基线在执行它的库的当前 schema 里建对象，生产是 public，测试是各自的 schema），
//     去掉 psql 元命令（\restrict 等）与 search_path 置空，SET 改成 SET LOCAL（只在基线事务里生效）。
//  4. 末尾补上 pg_dump 不带或不能原样带的：函数固定的 search_path（原迁移按执行时的 schema 设置）、
//     函数上撤掉的 PUBLIC EXECUTE（--no-privileges 不导出权限）、分区。
//  5. 写 manifest：覆盖的归档版本 + checksum、baseline.sql 的 sha256、执行归档链的起止时刻。
//
// 等价性由 internal/platform/migrate 的测试兜底（归档链建的库与基线建的库逐项比对结构与数据）。
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/migrate"
	"speedtoken/server/migrations"
)

const srcSchema = "st_baseline_src"

func main() {
	dbURL := flag.String("db", "", "生成用的空库连接串（会在里面建并删除 schema "+srcSchema+"）")
	pgdump := flag.String("pgdump", "pg_dump", "pg_dump 命令（含连到同一个库的参数），例如 \"docker exec ctr pg_dump -U postgres -d st\"")
	pgver := flag.String("postgres", "", "写进 manifest 的 Postgres 版本")
	out := flag.String("out", "migrations/baseline", "输出目录（相对 server/）")
	flag.Parse()
	if *dbURL == "" {
		fmt.Fprintln(os.Stderr, "需要 -db")
		os.Exit(2)
	}
	if err := run(context.Background(), *dbURL, strings.Fields(*pgdump), *pgver, *out); err != nil {
		fmt.Fprintln(os.Stderr, "genbaseline:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, dbURL string, pgdump []string, pgver, out string) error {
	admin, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer admin.Close()
	for _, q := range []string{
		`DROP SCHEMA IF EXISTS ` + srcSchema + ` CASCADE`,
		`CREATE SCHEMA ` + srcSchema,
		`CREATE EXTENSION IF NOT EXISTS btree_gist SCHEMA public`,
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	defer admin.Exec(context.WithoutCancel(ctx), `DROP SCHEMA IF EXISTS `+srcSchema+` CASCADE`) //nolint:errcheck

	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return err
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = srcSchema + ",public"
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()

	archive, err := fs.Sub(migrations.FS, migrate.ArchiveDir)
	if err != nil {
		return err
	}
	files, err := migrate.Load(archive)
	if err != nil {
		return err
	}
	var from, to time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&from); err != nil {
		return err
	}
	done, err := migrate.Up(ctx, pool, archive, nil)
	if err != nil {
		return err
	}
	if len(done) != len(files) {
		return fmt.Errorf("归档链执行了 %d 个文件，应为 %d", len(done), len(files))
	}
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&to); err != nil {
		return err
	}

	epilogue, err := buildEpilogue(ctx, pool)
	if err != nil {
		return err
	}
	if err := dropPartitions(ctx, pool); err != nil {
		return err
	}

	args := append(append([]string{}, pgdump[1:]...),
		"--schema="+srcSchema, "--exclude-table="+srcSchema+".schema_migrations",
		"--no-owner", "--no-privileges", "--column-inserts")
	args = removeEmpty(args)
	cmd := exec.CommandContext(ctx, pgdump[0], args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	dump, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("pg_dump: %w: %s", err, stderr.String())
	}
	body, err := rewrite(string(dump))
	if err != nil {
		return err
	}
	sql := prologue + body + epilogue
	if strings.Contains(sql, srcSchema) {
		var bad []string
		for _, ln := range strings.Split(sql, "\n") {
			if strings.Contains(ln, srcSchema) && len(bad) < 10 {
				bad = append(bad, ln)
			}
		}
		return fmt.Errorf("基线里还有 %s，后处理没覆盖到：\n%s", srcSchema, strings.Join(bad, "\n"))
	}

	m := migrate.Manifest{
		Note:           "迁移基线清单：baseline.sql 等价于在全新的库上依次执行 archive/ 下列出的全部版本。由 server/scripts/gen-baseline.sh 生成，不要手改。",
		Postgres:       pgver,
		GeneratedFrom:  from.UTC().Format(time.RFC3339Nano),
		GeneratedTo:    to.UTC().Format(time.RFC3339Nano),
		BaselineSHA256: sha(sql),
	}
	for _, f := range files {
		m.Covers = append(m.Covers, migrate.Covered{Version: f.Version, Checksum: f.Checksum})
	}
	mb, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "baseline.sql"), []byte(sql), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "manifest.json"), append(mb, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("genbaseline: %d 个归档版本 → %s（%d 字节）\n", len(files), filepath.Join(out, "baseline.sql"), len(sql))
	return nil
}

func removeEmpty(args []string) []string {
	var r []string
	for _, a := range args {
		if a != "" {
			r = append(r, a)
		}
	}
	return r
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

const prologue = `-- 迁移基线（评审 R14）：等价于在全新的库上依次执行 server/migrations/archive/ 全部文件，覆盖的版本见 manifest.json。
-- 由 server/scripts/gen-baseline.sh 生成（pg_dump 后处理），不要手改；只在全新的库上由 migrate 在一个事务里执行。
-- 对象建在执行时的当前 schema（search_path 第一个）里。

-- 0001_init：价格版本、费率规则生效区间不重叠的排他约束需要
CREATE EXTENSION IF NOT EXISTS btree_gist;

`

var (
	reSet        = regexp.MustCompile(`^SET ([a-z_]+) = (.*);$`)
	reFnPath     = regexp.MustCompile(`^\s*SET search_path TO .*$`)
	reCreateSch  = regexp.MustCompile(`^CREATE SCHEMA ` + srcSchema + `;$`)
	reSetSearch  = regexp.MustCompile(`^SELECT pg_catalog\.set_config\('search_path', '', false\);$`)
	schemaPrefix = srcSchema + "."
)

// rewrite 把 pg_dump 的输出改成可以在任意当前 schema 里、在一个事务里执行的 SQL。
func rewrite(dump string) (string, error) {
	var b strings.Builder
	lines := strings.Split(dump, "\n")
	for i, ln := range lines {
		switch {
		case strings.HasPrefix(ln, `\`): // \restrict / \unrestrict 等 psql 元命令（较新的 pg_dump 会输出）
			continue
		case reSetSearch.MatchString(ln):
			continue
		case reCreateSch.MatchString(ln):
			continue
		case reFnPath.MatchString(ln) && strings.Contains(ln, srcSchema):
			// 函数固定的 search_path 写死了生成时的 schema；在 epilogue 里按执行时的 schema 重新设置
			continue
		case strings.HasPrefix(ln, "SET transaction_timeout"): // pg 17+ 才有的参数
			continue
		}
		if m := reSet.FindStringSubmatch(ln); m != nil {
			ln = "SET LOCAL " + m[1] + " = " + m[2] + ";"
		}
		if strings.HasPrefix(ln, "--") {
			ln = strings.ReplaceAll(ln, srcSchema, "-") // 「-- Name: x; Type: TABLE; Schema: st_baseline_src; ...」这类注释
		}
		ln = strings.ReplaceAll(ln, schemaPrefix, "")
		b.WriteString(ln)
		if i < len(lines)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

// buildEpilogue 按目录生成 pg_dump 带不过来的语句：函数固定的 search_path、撤掉的 PUBLIC EXECUTE、分区。
func buildEpilogue(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var b strings.Builder
	b.WriteString("\n-- 以下由 genbaseline 按归档链执行后的目录补上（pg_dump 带不过来的部分）\n")

	// 1) 表、序列、视图上的授权：归档链里没有，出现了说明有新情况，需要扩展本程序
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relacl IS NOT NULL`, srcSchema).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", fmt.Errorf("有 %d 个表/序列带显式授权，genbaseline 还不会处理，请扩展 buildEpilogue", n)
	}

	// 2) 函数：固定的 search_path、ACL
	rows, err := pool.Query(ctx, `
SELECT p.oid::regprocedure::text, coalesce(p.proconfig, '{}'), coalesce(p.proacl::text[], '{}'), r.rolname
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace JOIN pg_roles r ON r.oid = p.proowner
 WHERE n.nspname = $1 AND (p.proconfig IS NOT NULL OR p.proacl IS NOT NULL)
 ORDER BY 1`, srcSchema)
	if err != nil {
		return "", err
	}
	type fn struct {
		sig    string
		config []string
		acl    []string
		owner  string
	}
	fns, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (fn, error) {
		var f fn
		err := r.Scan(&f.sig, &f.config, &f.acl, &f.owner)
		return f, err
	})
	if err != nil {
		return "", err
	}
	for _, f := range fns {
		sig := strings.TrimPrefix(f.sig, schemaPrefix)
		for _, c := range f.config {
			k, v, _ := strings.Cut(c, "=")
			if k != "search_path" {
				return "", fmt.Errorf("函数 %s 设置了 %s，genbaseline 还不会处理", sig, c)
			}
			var parts []string
			var fmtArgs []string
			for _, p := range strings.Split(v, ",") {
				p = strings.Trim(strings.TrimSpace(p), `"`)
				if p == srcSchema {
					parts = append(parts, "%I")
					fmtArgs = append(fmtArgs, "current_schema()")
				} else {
					parts = append(parts, p)
				}
			}
			if len(fmtArgs) == 0 {
				continue // 不含生成时的 schema，pg_dump 原样带过来了
			}
			fmt.Fprintf(&b, "DO $$ BEGIN\n  EXECUTE format('ALTER FUNCTION %s SET search_path = %s', %s);\nEND $$;\n",
				strings.ReplaceAll(sig, "'", "''"), strings.Join(parts, ", "), strings.Join(fmtArgs, ", "))
		}
		if len(f.acl) > 0 {
			public := false
			for _, a := range f.acl {
				grantee, _, _ := strings.Cut(a, "=")
				switch grantee {
				case "":
					public = true
				case f.owner:
				default:
					return "", fmt.Errorf("函数 %s 授权给了 %s，genbaseline 还不会处理", sig, grantee)
				}
			}
			if !public {
				fmt.Fprintf(&b, "REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC;\n", sig)
			}
		}
	}
	b.WriteString("-- 按执行当天建分区（与 0001_init / 20261112900001 一样调 st_ensure_partitions_all）\nSELECT st_ensure_partitions_all();\n")
	return b.String(), nil
}

// dropPartitions 删掉全部分区子表，并确认 st_ensure_partitions_all() 能原样建回来。
func dropPartitions(ctx context.Context, pool *pgxpool.Pool) error {
	list := func(q interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}) ([]string, error) {
		rows, err := q.Query(ctx, `
SELECT c.relname || ' ' || p.relname || ' ' || pg_get_expr(c.relpartbound, c.oid)
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_inherits i ON i.inhrelid = c.oid JOIN pg_class p ON p.oid = i.inhparent
 WHERE n.nspname = $1 AND c.relispartition AND c.relkind IN ('r', 'p')
 ORDER BY 1`, srcSchema)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[string])
	}
	before, err := list(pool)
	if err != nil {
		return err
	}
	sort.Strings(before)
	if len(before) == 0 {
		return nil
	}
	// 子表必须是空的：基线不带分区里的数据
	for _, row := range before {
		name := strings.Fields(row)[0]
		var has bool
		if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s)`, pgx.Identifier{srcSchema, name}.Sanitize())).Scan(&has); err != nil {
			return err
		}
		if has {
			return fmt.Errorf("分区 %s 里有数据，基线没法不带它", name)
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(`DROP TABLE %s`, pgx.Identifier{srcSchema, name}.Sanitize())); err != nil {
			return err
		}
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT st_ensure_partitions_all()`); err != nil {
		return err
	}
	after, err := list(tx)
	if err != nil {
		return err
	}
	sort.Strings(after)
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		return fmt.Errorf("st_ensure_partitions_all() 建出的分区与归档链不一致：\n归档链：%v\n重建：%v", before, after)
	}
	return nil
}
