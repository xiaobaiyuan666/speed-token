// Package migrate 按文件名顺序执行内嵌的 SQL 迁移（server/migrations）。
//
//   - 迁移文件 = 根目录 *.sql（基线之后的新迁移）+ archive/*.sql（基线合并前的历史迁移），合在一起按版本号排序。
//   - 已执行的版本记在 schema_migrations（version、checksum、applied_at）。
//   - 每个文件在一个事务里执行；文件首行写 `-- migrate:no-transaction` 的不包事务（如 CREATE INDEX CONCURRENTLY）。
//   - 已执行文件的内容被改动时报错（checksum 不一致），改结构请新建文件。
//   - 用 advisory lock 防止多个进程同时迁移。
//   - 基线：fsys 里有 baseline/baseline.sql + baseline/manifest.json 时，全新的库（schema_migrations 为空、
//     当前 schema 里除 schema_migrations 与扩展对象外什么都没有）不逐个执行 archive/，而是一个事务执行基线，
//     再把 manifest 列的归档版本与 checksum 全部写进 schema_migrations，然后照常执行根目录的新迁移。
//     已有库（schema_migrations 非空）完全照旧：archive/ + 根目录逐个核对 checksum、缺的按顺序补执行，不碰基线。
//     schema_migrations 为空但 schema 里已有表等对象（半初始化）时报错，不执行基线也不逐个执行。
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const lockKey = 7_301_202_611 // 任意固定值，避免和别的 advisory lock 冲突

// 目录与文件名约定（相对 fsys 根目录）。
const (
	ArchiveDir   = "archive"
	BaselineSQL  = "baseline/baseline.sql"
	BaselineMeta = "baseline/manifest.json"
)

// BaselineVersion 是基线执行后在 Up 返回值里的占位版本名（不写进 schema_migrations）。
const BaselineVersion = "baseline"

// File 是一个迁移文件。
type File struct {
	Version  string // 文件名去掉 .sql
	SQL      string
	Checksum string
	Archived bool // 在 archive/ 里
}

// Manifest 是 baseline/manifest.json：基线覆盖的归档版本，以及生成信息。
type Manifest struct {
	// Note 说明文件用途与重新生成方法（给人看）。
	Note string `json:"note"`
	// Postgres 是生成基线用的 pg_dump / 服务端版本。
	Postgres string `json:"postgres"`
	// GeneratedFrom / GeneratedTo 是生成时在库里执行归档链的起止时刻（UTC，RFC3339Nano）。
	// 基线里由 now() 写入的时间都落在这个区间里，等价测试据此认出「执行时刻」而不是把它当成差异。
	GeneratedFrom string `json:"generated_from"`
	GeneratedTo   string `json:"generated_to"`
	// BaselineSHA256 是 baseline.sql 的 sha256，防止手改基线。
	BaselineSHA256 string `json:"baseline_sha256"`
	// Covers 是基线覆盖的全部归档版本与 checksum，必须和 archive/ 完全一致。
	Covers []Covered `json:"covers"`
}

// Covered 是基线覆盖的一个归档版本。
type Covered struct {
	Version  string `json:"version"`
	Checksum string `json:"checksum"`
}

// Baseline 是读出来并已核对过的基线。
type Baseline struct {
	SQL      string
	Manifest Manifest
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func loadDir(fsys fs.FS, dir string, archived bool) ([]File, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		if archived && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var files []File
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		p := e.Name()
		if dir != "." {
			p = dir + "/" + e.Name()
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil, err
		}
		files = append(files, File{
			Version:  strings.TrimSuffix(e.Name(), ".sql"),
			SQL:      string(b),
			Checksum: checksum(b),
			Archived: archived,
		})
	}
	return files, nil
}

// Load 读取 fsys 根目录与 archive/ 下的全部 .sql 文件并按版本号（文件名）排序。两处有同名版本时报错。
func Load(fsys fs.FS) ([]File, error) {
	top, err := loadDir(fsys, ".", false)
	if err != nil {
		return nil, err
	}
	arc, err := loadDir(fsys, ArchiveDir, true)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, f := range arc {
		seen[f.Version] = true
	}
	for _, f := range top {
		if seen[f.Version] {
			return nil, fmt.Errorf("migrate: 版本 %s 同时出现在根目录和 %s/ 里", f.Version, ArchiveDir)
		}
	}
	files := append(arc, top...)
	sort.Slice(files, func(i, j int) bool { return files[i].Version < files[j].Version })
	return files, nil
}

// LoadBaseline 读取并核对基线；fsys 里没有基线时返回 nil, nil。
// 核对：baseline.sql 的 sha256 与 manifest 一致；manifest 覆盖的版本与 checksum 和 archive/ 完全一致；
// 根目录的新迁移版本号都大于最大的归档版本（否则全新库与已有库的执行顺序会不同）。
func LoadBaseline(fsys fs.FS, files []File) (*Baseline, error) {
	sqlb, err := fs.ReadFile(fsys, BaselineSQL)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err2 := fs.Stat(fsys, BaselineMeta); err2 == nil {
			return nil, fmt.Errorf("migrate: 有 %s 但没有 %s", BaselineMeta, BaselineSQL)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	metab, err := fs.ReadFile(fsys, BaselineMeta)
	if err != nil {
		return nil, fmt.Errorf("migrate: 读 %s: %w", BaselineMeta, err)
	}
	var m Manifest
	if err := json.Unmarshal(metab, &m); err != nil {
		return nil, fmt.Errorf("migrate: 解析 %s: %w", BaselineMeta, err)
	}
	const regen = "；基线由 server/scripts/gen-baseline.sh 生成，archive/ 不应再改动或新增——新迁移放 server/migrations/ 根目录；确需改 archive/ 时重新生成基线"
	if got := checksum(sqlb); got != m.BaselineSHA256 {
		return nil, fmt.Errorf("migrate: %s 的 sha256 与 manifest 不一致（被手改过？）%s", BaselineSQL, regen)
	}
	arc := map[string]string{}
	maxArchived := ""
	for _, f := range files {
		if f.Archived {
			arc[f.Version] = f.Checksum
			if f.Version > maxArchived {
				maxArchived = f.Version
			}
		}
	}
	covered := map[string]bool{}
	for _, c := range m.Covers {
		sum, ok := arc[c.Version]
		if !ok {
			return nil, fmt.Errorf("migrate: 基线覆盖的 %s 不在 %s/ 里%s", c.Version, ArchiveDir, regen)
		}
		if sum != c.Checksum {
			return nil, fmt.Errorf("migrate: %s/%s.sql 与基线记录的 checksum 不一致%s", ArchiveDir, c.Version, regen)
		}
		covered[c.Version] = true
	}
	for v := range arc {
		if !covered[v] {
			return nil, fmt.Errorf("migrate: %s/%s.sql 不在基线覆盖范围里%s", ArchiveDir, v, regen)
		}
	}
	for _, f := range files {
		if !f.Archived && f.Version < maxArchived {
			return nil, fmt.Errorf("migrate: 新迁移 %s 的版本号小于最大归档版本 %s，请改用当前 UTC 时间戳命名", f.Version, maxArchived)
		}
	}
	return &Baseline{SQL: string(sqlb), Manifest: m}, nil
}

// Up 执行所有未执行的迁移，返回本次执行的版本（执行了基线时第一项是 BaselineVersion）。重复执行不报错。
func Up(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, log *slog.Logger) ([]string, error) {
	files, err := Load(fsys)
	if err != nil {
		return nil, err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, lockKey) //nolint:errcheck

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    TEXT PRIMARY KEY,
		checksum   TEXT NOT NULL,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
	)`); err != nil {
		return nil, err
	}

	applied := map[string]string{}
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v, c string
		if err := rows.Scan(&v, &c); err != nil {
			rows.Close()
			return nil, err
		}
		applied[v] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var done []string
	// 基线只在全新的库上读取与核对：已有库不读基线，行为与基线合并前完全一样
	var base *Baseline
	if len(applied) == 0 {
		if base, err = LoadBaseline(fsys, files); err != nil {
			return nil, err
		}
	}
	if base != nil {
		objs, err := schemaObjects(ctx, conn)
		if err != nil {
			return nil, err
		}
		if len(objs) > 0 {
			return nil, fmt.Errorf("migrate: schema_migrations 为空但当前 schema 里已有对象（%s 等），不是全新的库也没有迁移记录；"+
				"请确认连对了库，或先清空该 schema 再执行", strings.Join(objs, "、"))
		}
		if log != nil {
			log.Info("migrate: 全新的库，执行基线", "covers", len(base.Manifest.Covers))
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, base.SQL); err != nil {
				return err
			}
			batch := &pgx.Batch{}
			for _, c := range base.Manifest.Covers {
				batch.Queue(`INSERT INTO schema_migrations(version, checksum) VALUES ($1, $2)`, c.Version, c.Checksum)
			}
			return tx.SendBatch(ctx, batch).Close()
		})
		if err != nil {
			return nil, fmt.Errorf("migrate: baseline: %w", err)
		}
		for _, c := range base.Manifest.Covers {
			applied[c.Version] = c.Checksum
		}
		done = append(done, BaselineVersion)
	}

	for _, f := range files {
		if c, ok := applied[f.Version]; ok {
			if c != f.Checksum {
				return done, fmt.Errorf("migrate: %s 已执行但内容被改动（checksum 不一致）；请新建迁移文件而不是修改旧文件", f.Version)
			}
			continue
		}
		noTx := strings.HasPrefix(strings.TrimSpace(f.SQL), "-- migrate:no-transaction")
		if log != nil {
			log.Info("migrate: applying", "version", f.Version, "transaction", !noTx)
		}
		if noTx {
			if _, err := conn.Exec(ctx, f.SQL); err != nil {
				return done, fmt.Errorf("migrate: %s: %w", f.Version, err)
			}
			if _, err := conn.Exec(ctx, `INSERT INTO schema_migrations(version, checksum) VALUES ($1, $2)`, f.Version, f.Checksum); err != nil {
				return done, err
			}
		} else {
			err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, f.SQL); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version, checksum) VALUES ($1, $2)`, f.Version, f.Checksum)
				return err
			})
			if err != nil {
				return done, fmt.Errorf("migrate: %s: %w", f.Version, err)
			}
		}
		done = append(done, f.Version)
	}
	return done, nil
}

// schemaObjects 列出当前 schema（search_path 第一个）里除 schema_migrations 外、不属于扩展的对象（最多 5 个）。
// 生产的 public 里可能预装了 btree_gist 等扩展，扩展对象不算。
func schemaObjects(ctx context.Context, conn *pgxpool.Conn) ([]string, error) {
	rows, err := conn.Query(ctx, `
WITH ns AS (SELECT oid FROM pg_namespace WHERE nspname = current_schema()),
ext AS (SELECT objid, classid FROM pg_depend WHERE deptype = 'e')
SELECT name FROM (
  SELECT c.relname AS name FROM pg_class c, ns
   WHERE c.relnamespace = ns.oid AND c.relname NOT IN ('schema_migrations', 'schema_migrations_pkey')
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_class'::regclass AND ext.objid = c.oid)
  UNION ALL
  SELECT p.proname FROM pg_proc p, ns
   WHERE p.pronamespace = ns.oid
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_proc'::regclass AND ext.objid = p.oid)
  UNION ALL
  SELECT t.typname FROM pg_type t, ns
   WHERE t.typnamespace = ns.oid AND t.typtype IN ('e', 'd', 'c', 'r', 'm')
     AND (t.typtype <> 'c' OR EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'c'))
     AND NOT EXISTS (SELECT 1 FROM ext WHERE ext.classid = 'pg_type'::regclass AND ext.objid = t.oid)
) o ORDER BY name LIMIT 5`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
