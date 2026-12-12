// Package migrations 内嵌全部 SQL 迁移文件，供 migrate 子命令执行。
//
// 目录（00 R14 基线合并，2026-11-27）：
//   - archive/*.sql：基线合并前的 146 个历史迁移，内容一字不改（生产与开发库的 schema_migrations 里记着它们的 checksum）。
//     已有库照旧按版本号逐个核对 checksum、缺的按顺序补执行。不要再往 archive/ 里加文件，也不要改里面的文件。
//   - baseline/baseline.sql + baseline/manifest.json：在全新的库上依次执行 archive/ 全部文件后的 pg_dump（结构 + 种子数据，
//     不含 schema_migrations 与按日期建的分区）。只给「全新的库」用：migrate 发现 schema_migrations 为空且当前 schema
//     里没有任何对象时，一个事务执行基线，并把 manifest 里的归档版本与 checksum 全部记进 schema_migrations。
//     由 scripts/gen-baseline.sh 生成，不要手改；archive/ 变了必须重新生成（migrate 包的测试会报错提示）。
//   - 根目录 *.sql：基线之后的新迁移，命名用 UTC 时间戳开头，避免并行开发时编号冲突：
//     YYYYMMDDHHMMSS_<模块>_<说明>.sql，例如 20261215093000_wallet_add_alert_index.sql。版本号必须大于 archive/ 里最大的版本。
//   - 已执行过的文件不能再改（migrate 会校验 checksum），改结构就新建文件。
package migrations

import "embed"

// FS 是根目录的新迁移、archive/ 历史迁移与 baseline/ 基线。
// 用 * 而不是 *.sql：根目录暂时没有新迁移时 *.sql 匹配不到文件会编译失败；多嵌进去的 embed.go 等非 .sql 文件 migrate 不读。
//
//go:embed *
var FS embed.FS
