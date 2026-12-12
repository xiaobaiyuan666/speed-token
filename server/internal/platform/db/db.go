// Package db 封装业务库连接池与事务。
//
// 约定：
//   - 写账务的代码一律在 InTx 里做，余额行用 SELECT ... FOR UPDATE 或乐观锁 version 列。
//   - 业务函数接收 Querier，既能传连接池也能传事务，审计、outbox 入队与业务写放在同一事务里。
//   - 序列化失败（40001）和死锁（40P01）由 InTx 自动重试，事务函数必须可重入（不在里面发外部请求）。
package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Querier 是连接池和事务的共同接口。
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var (
	_ Querier = (*pgxpool.Pool)(nil)
	_ Querier = (pgx.Tx)(nil)
)

// Open 建立连接池并探活。
func Open(ctx context.Context, url string, appName string) (*pgxpool.Pool, error) {
	if url == "" {
		return nil, errors.New("db: 连接串为空")
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("db: 解析连接串: %w", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	if appName != "" {
		cfg.ConnConfig.RuntimeParams["application_name"] = appName
	}
	// 业务口径时间统一存 TIMESTAMPTZ；会话时区设 UTC，切日由代码按北京时间算
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	UTCTimes(cfg)
	if cfg.MaxConns < 4 {
		cfg.MaxConns = 4
	}
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: 连接失败: %w", err)
	}
	return pool, nil
}

// UTCTimes 让连接把 timestamptz 扫描成 UTC 的 time.Time（pgx 默认用进程本地时区，本机会输出 +08:00，
// 违反「时间 RFC3339 UTC」的 JSON 约定）。Open 与 dbtest 都调用；已有的 .UTC() 转换保留也无害。
func UTCTimes(cfg *pgxpool.Config) {
	prev := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		c.TypeMap().RegisterType(&pgtype.Type{Name: "timestamptz", OID: pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC}})
		if prev != nil {
			return prev(ctx, c)
		}
		return nil
	}
}

// TxOptions 是事务选项。
type TxOptions = pgx.TxOptions

// 常用隔离级别。
var (
	ReadCommitted = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	Serializable  = pgx.TxOptions{IsoLevel: pgx.Serializable}
)

// Beginner 是能开事务的对象（*pgxpool.Pool）。
type Beginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

const maxTxAttempts = 3

// InTx 在 READ COMMITTED 事务里执行 fn；fn 返回错误则回滚。遇到序列化失败或死锁自动重试，最多 3 次。
func InTx(ctx context.Context, b Beginner, fn func(tx pgx.Tx) error) error {
	return InTxOpts(ctx, b, ReadCommitted, fn)
}

// InTxOpts 同 InTx，可指定隔离级别。
func InTxOpts(ctx context.Context, b Beginner, opts pgx.TxOptions, fn func(tx pgx.Tx) error) error {
	var err error
	for attempt := 1; attempt <= maxTxAttempts; attempt++ {
		err = runTx(ctx, b, opts, fn)
		if err == nil || !IsRetryable(err) || ctx.Err() != nil {
			return err
		}
		time.Sleep(time.Duration(attempt*attempt) * 10 * time.Millisecond)
	}
	return err
}

func runTx(ctx context.Context, b Beginner, opts pgx.TxOptions, fn func(tx pgx.Tx) error) (err error) {
	tx, err := b.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// PgCode 返回 PostgreSQL 错误码，非数据库错误返回空串。
func PgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// IsRetryable 判断是否为可重试的并发冲突。
func IsRetryable(err error) bool {
	c := PgCode(err)
	return c == "40001" || c == "40P01"
}

// IsUniqueViolation 判断是否违反唯一约束；constraint 非空时还要求约束名一致。
func IsUniqueViolation(err error, constraint string) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "23505" {
		return false
	}
	return constraint == "" || pe.ConstraintName == constraint
}

// IsForeignKeyViolation 判断是否违反外键。
func IsForeignKeyViolation(err error) bool { return PgCode(err) == "23503" }

// IsCheckViolation 判断是否违反 CHECK 约束。
func IsCheckViolation(err error) bool { return PgCode(err) == "23514" }

// IsNoRows 判断是否为查无数据。
func IsNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// EnsurePartitions 调用 0001_init.sql 里的 st_ensure_partitions，为按时间分区的表预建分区。
// 由 worker 每天跑一次（wiring 里的核心任务）；迁移时也会预建一批。
func EnsurePartitions(ctx context.Context, q Querier) error {
	_, err := q.Exec(ctx, `SELECT st_ensure_partitions_all()`)
	return err
}

// DropPartition 经 st_drop_partition（迁移 20261125000201）删一个过期日分区，返回是否真的删了（分区不存在返回 false）。
// 生产里业务层以 st_app 连库，不是分区属主，不能直接 DROP TABLE；该函数以属主身份执行，
// 只认 request_meters / listing_stats_5m 的 <父表>_YYYYMMDD 分区且整天早于最短保留期。
// 库里判定仍在保留期内（SQLSTATE 55000，应用与库的时钟在零点附近差一天时会出现）时跳过、返回 false，下次再删。
func DropPartition(ctx context.Context, q Querier, parent, part string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT st_drop_partition($1, $2)`, parent, part).Scan(&ok)
	if PgCode(err) == "55000" {
		return false, nil
	}
	return ok, err
}
