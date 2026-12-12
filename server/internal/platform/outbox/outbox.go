// Package outbox 是引擎同步任务队列 engine_sync_tasks 的通用实现。
//
// 业务库是唯一账本，LiteLLM 是投影：业务写和「把变化同步到引擎」的任务在同一个事务里入队（Enqueue），
// worker 进程的 Runner 领取任务、调用各 kind 的处理函数（只有 worker 持有 master key）。
//
// 语义：
//   - 唯一 (kind, object_id, object_version)：同一版本重复入队是空操作。
//   - 同一对象（kind 的前缀 + object_id，如 deployment/lst_xxx）的任务串行：前面还有未完成的任务时，后面的不领取。
//   - 旧版本任务遇到同对象更新版本已成功时直接放弃（abandoned）。
//   - depends_on 的前置任务没成功之前不领取（如 key.create 依赖 user.create）。
//   - 失败按指数退避重试（1s、2s、4s … 上限 5 分钟，带抖动）；返回 Permanent(err) 或重试次数用完进入 failed，
//     由管理端 /api/admin/engine/sync-tasks/{id}/retry 人工重试。
//   - 领取时把 next_run_at 设为租约到期时间；进程崩溃后租约到期，任务会被重新领取。处理函数必须幂等（引擎写绝对值）。
//   - payload 不含明文凭证，处理函数执行时现取现解密。
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 任务种类（engine_sync_tasks.kind）。新增 kind 时在这里加常量。
const (
	KindDeploymentUpsert  = "deployment.upsert"
	KindDeploymentBlock   = "deployment.block"
	KindDeploymentUnblock = "deployment.unblock"
	KindDeploymentDelete  = "deployment.delete"
	KindUserCreate        = "user.create"
	KindUserBudget        = "user.budget"
	KindKeyCreate         = "key.create"
	KindKeyBlock          = "key.block"
	KindKeyDelete         = "key.delete"
)

// Task 是一条同步任务。
type Task struct {
	ID            int64
	Kind          string
	ObjectID      string // 对外 ID 字符串，如 lst_xxx、usr_xxx、key_xxx
	ObjectVersion int64  // 同一对象单调递增的版本号（如 listing 的 engine 版本、钱包的 version）
	DependsOn     int64  // 0 表示无前置
	Payload       json.RawMessage
	Attempts      int
}

// Enqueue 入队。q 传事务，与业务写原子提交。重复的 (kind, object_id, object_version) 返回已有任务 ID。
func Enqueue(ctx context.Context, q db.Querier, t Task) (int64, error) {
	if t.Kind == "" || t.ObjectID == "" {
		return 0, errors.New("outbox: kind 与 object_id 必填")
	}
	if len(t.Payload) == 0 {
		t.Payload = json.RawMessage(`{}`)
	}
	var dep any
	if t.DependsOn != 0 {
		dep = t.DependsOn
	}
	var id int64
	err := q.QueryRow(ctx, `
		INSERT INTO engine_sync_tasks (id, kind, object_id, object_version, depends_on, payload, status, attempts, next_run_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 0, now())
		ON CONFLICT (kind, object_id, object_version) DO UPDATE SET kind = EXCLUDED.kind
		RETURNING id`,
		ids.New(), t.Kind, t.ObjectID, t.ObjectVersion, dep, []byte(t.Payload), enum.SyncPending).Scan(&id)
	return id, err
}

// Handler 处理一种 kind 的任务。返回 nil 表示成功。
type Handler func(ctx context.Context, t Task) error

type permanentErr struct{ err error }

func (p permanentErr) Error() string { return p.err.Error() }
func (p permanentErr) Unwrap() error { return p.err }

// Permanent 标记不可重试的错误（如回读校验发现引擎拒绝了参数），任务直接进入 failed。
func Permanent(err error) error { return permanentErr{err} }

// ErrSuperseded 可由处理函数返回，表示任务已被更新的版本取代，任务进入 abandoned。
var ErrSuperseded = errors.New("outbox: 已被更新版本取代")

// Runner 领取并执行任务。
type Runner struct {
	Pool        *pgxpool.Pool
	Handlers    map[string]Handler
	Log         *slog.Logger
	WorkerID    string
	Batch       int           // 每轮最多领取条数，默认 20
	Lease       time.Duration // 租约，默认 2 分钟
	MaxAttempts int           // 默认 8
	BaseBackoff time.Duration // 默认 1 秒
	MaxBackoff  time.Duration // 默认 5 分钟
}

func (r *Runner) defaults() {
	if r.Batch == 0 {
		r.Batch = 20
	}
	if r.Lease == 0 {
		r.Lease = 2 * time.Minute
	}
	if r.MaxAttempts == 0 {
		r.MaxAttempts = 8
	}
	if r.BaseBackoff == 0 {
		r.BaseBackoff = time.Second
	}
	if r.MaxBackoff == 0 {
		r.MaxBackoff = 5 * time.Minute
	}
	if r.WorkerID == "" {
		r.WorkerID = ids.RandomToken(8)
	}
	if r.Log == nil {
		r.Log = slog.Default()
	}
}

// objectKey 是串行化的对象标识：kind 的前缀 + object_id。
const objectKeySQL = `split_part(%s.kind, '.', 1) || '/' || %s.object_id`

func objKey(alias string) string { return fmt.Sprintf(objectKeySQL, alias, alias) }

// Claim 领取一批可执行任务并标记为执行中。
func (r *Runner) Claim(ctx context.Context) ([]Task, error) {
	r.defaults()
	// 可领取：待执行且到点，或执行中但租约已过期（进程崩溃）；
	// 前置任务已成功；同一对象没有更早的未完成任务。
	sql := fmt.Sprintf(`
		WITH cand AS (
			SELECT t.id FROM engine_sync_tasks t
			WHERE t.status IN (%[1]d, %[2]d) AND t.next_run_at <= now()
			  AND (t.depends_on IS NULL OR EXISTS (
			        SELECT 1 FROM engine_sync_tasks d WHERE d.id = t.depends_on AND d.status = %[3]d))
			  AND NOT EXISTS (
			        SELECT 1 FROM engine_sync_tasks o
			        WHERE %[4]s = %[5]s AND o.id <> t.id
			          AND o.status IN (%[1]d, %[2]d, %[6]d)
			          AND (o.object_version < t.object_version OR (o.object_version = t.object_version AND o.id < t.id)))
			ORDER BY t.id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE engine_sync_tasks t
		SET status = %[2]d, attempts = t.attempts + 1, next_run_at = now() + $2::interval,
		    locked_by = $3, updated_at = now()
		FROM cand WHERE t.id = cand.id
		RETURNING t.id, t.kind, t.object_id, t.object_version, COALESCE(t.depends_on, 0), t.payload, t.attempts`,
		enum.SyncPending, enum.SyncRunning, enum.SyncSucceeded, objKey("o"), objKey("t"), enum.SyncFailed)
	rows, err := r.Pool.Query(ctx, sql, r.Batch, fmt.Sprintf("%d seconds", int(r.Lease.Seconds())), r.WorkerID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Task, error) {
		var t Task
		var payload []byte
		err := row.Scan(&t.ID, &t.Kind, &t.ObjectID, &t.ObjectVersion, &t.DependsOn, &payload, &t.Attempts)
		t.Payload = payload
		return t, err
	})
}

// RunOnce 领取一批并逐条执行，返回处理条数。
func (r *Runner) RunOnce(ctx context.Context) (int, error) {
	tasks, err := r.Claim(ctx)
	if err != nil {
		return 0, err
	}
	for _, t := range tasks {
		r.execute(ctx, t)
	}
	return len(tasks), nil
}

func (r *Runner) execute(ctx context.Context, t Task) {
	// 同对象更新版本已成功：放弃旧任务
	var newer bool
	_ = r.Pool.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM engine_sync_tasks o
		WHERE %s = split_part($1, '.', 1) || '/' || $2 AND o.object_version > $3 AND o.status = %d)`,
		objKey("o"), enum.SyncSucceeded), t.Kind, t.ObjectID, t.ObjectVersion).Scan(&newer)
	if newer {
		r.finish(ctx, t, enum.SyncAbandoned, "superseded by newer version", -1)
		return
	}
	h, ok := r.Handlers[t.Kind]
	if !ok {
		// 当前进程没有这个 kind 的处理函数：放回去，稍后再试，不计入失败
		r.finish(ctx, t, enum.SyncPending, "no handler registered for kind "+t.Kind, time.Minute)
		return
	}
	err := safeCall(ctx, h, t)
	switch {
	case err == nil:
		r.finish(ctx, t, enum.SyncSucceeded, "", -1)
	case errors.Is(err, ErrSuperseded):
		r.finish(ctx, t, enum.SyncAbandoned, err.Error(), -1)
	case errors.As(err, new(permanentErr)) || t.Attempts >= r.MaxAttempts:
		r.Log.Error("outbox: task failed", "id", t.ID, "kind", t.Kind, "object", t.ObjectID, "attempts", t.Attempts, "err", err)
		r.finish(ctx, t, enum.SyncFailed, err.Error(), -1)
	default:
		delay := Backoff(t.Attempts, r.BaseBackoff, r.MaxBackoff)
		r.Log.Warn("outbox: task retry", "id", t.ID, "kind", t.Kind, "object", t.ObjectID, "attempts", t.Attempts, "retry_in", delay.String(), "err", err)
		r.finish(ctx, t, enum.SyncPending, err.Error(), delay)
	}
}

func safeCall(ctx context.Context, h Handler, t Task) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return h(ctx, t)
}

// finish 结束一次执行。delay >= 0 时把 next_run_at 设为数据库 now() + delay（用数据库时钟，避免与应用主机时钟偏差）。
func (r *Runner) finish(ctx context.Context, t Task, status int16, lastErr string, delay time.Duration) {
	ctx = context.WithoutCancel(ctx)
	var nextArg any
	if delay >= 0 {
		nextArg = fmt.Sprintf("%d microseconds", delay.Microseconds())
	}
	if len(lastErr) > 2000 {
		lastErr = lastErr[:2000]
	}
	_, err := r.Pool.Exec(ctx, `UPDATE engine_sync_tasks
		SET status = $2, last_error = NULLIF($3, ''), next_run_at = COALESCE(now() + $4::interval, next_run_at), locked_by = NULL, updated_at = now()
		WHERE id = $1 AND locked_by = $5`, t.ID, status, lastErr, nextArg, r.WorkerID)
	if err != nil {
		r.Log.Error("outbox: finish failed", "id", t.ID, "err", err)
	}
}

// Backoff 返回第 attempt 次失败后的等待时间：base × 2^(attempt-1)，上限 max，±20% 抖动。
func Backoff(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	jitter := time.Duration(float64(d) * (rand.Float64()*0.4 - 0.2))
	return d + jitter
}

// Retry 把失败或放弃的任务重新置为待执行（管理端人工重试）。
func Retry(ctx context.Context, q db.Querier, id int64) error {
	tag, err := q.Exec(ctx, `UPDATE engine_sync_tasks SET status = $2, next_run_at = now(), attempts = 0, updated_at = now()
		WHERE id = $1 AND status IN ($3, $4)`, id, enum.SyncPending, enum.SyncFailed, enum.SyncAbandoned)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("outbox: 任务不存在或不在失败、放弃状态")
	}
	return nil
}

// Stats 返回各状态的任务数（管理端引擎状态页的「同步任务积压」）。
func Stats(ctx context.Context, q db.Querier) (map[int16]int64, error) {
	rows, err := q.Query(ctx, `SELECT status, count(*) FROM engine_sync_tasks GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int16]int64{}
	for rows.Next() {
		var s int16
		var n int64
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		out[s] = n
	}
	return out, rows.Err()
}

// ObjectPrefix 返回 kind 的对象前缀（deployment、user、key）。
func ObjectPrefix(kind string) string {
	p, _, _ := strings.Cut(kind, ".")
	return p
}
