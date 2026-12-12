package account

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// ---- 给 admin 模块用的账号状态变更（禁用或启用账号）----
//
// 禁用账号时「拦截其全部 Key、暂停其全部挂牌」分别属于 apikey / gateway、asset，由 admin 在同一事务里调用它们的函数；
// 这里只改 users.status、写审计与站内信。事务提交后 admin 再调 DestroySessions 注销该用户的全部会话。

// ErrBadTransition 表示账号状态迁移不合法（注销是终态）。
var ErrBadTransition = httpx.Conflict("账号当前状态不能执行该操作")

// SetStatus 把账号置为 enum.UserActive 或 enum.UserDisabled（必填原因）。q 传调用方事务。返回原状态；状态未变时不写任何东西。
func SetStatus(ctx context.Context, q db.Querier, userID int64, to int16, reason string, now time.Time) (from int16, err error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return 0, httpx.BadRequest("必填原因")
	}
	if to != enum.UserActive && to != enum.UserDisabled {
		return 0, errors.New("account: SetStatus 只支持 active / disabled")
	}
	err = q.QueryRow(ctx, `SELECT status FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&from)
	if db.IsNoRows(err) {
		return 0, httpx.NotFound("用户不存在")
	}
	if err != nil {
		return 0, err
	}
	if from == to {
		return from, nil
	}
	if from == enum.UserClosed {
		return from, ErrBadTransition
	}
	if _, err := q.Exec(ctx, `UPDATE users SET status = $2, updated_at = $3 WHERE id = $1`, userID, to, now); err != nil {
		return from, err
	}
	action, kind, title := "user.disable", notify.KindAccountOff, "账号已被禁用"
	if to == enum.UserActive {
		action, kind, title = "user.enable", notify.KindAccountOn, "账号已恢复"
	}
	if err := audit.Write(ctx, q, audit.Entry{Action: action, ObjectType: "user", ObjectID: ids.Format(ids.User, userID),
		Before: map[string]any{"status": enum.UserStatus(from).Code()},
		After:  map[string]any{"status": enum.UserStatus(to).Code(), "reason": reason}}); err != nil {
		return from, err
	}
	_, err = notify.Send(ctx, q, notify.Message{UserID: userID, Kind: kind, Title: title, Body: "原因：" + reason})
	return from, err
}

// DestroySessions 注销用户的全部会话（禁用账号、改密码后调用，必须在事务提交之后）。
func DestroySessions(ctx context.Context, d *app.Deps, userID int64) error {
	d.Sessions.ForgetUser(userID)
	return d.Sessions.DestroyAll(ctx, d.Sessions.User, userID)
}

// userStatusCache 是会话中间件核对 users.status 的进程内缓存时长（禁用后其他进程最多这么久仍放行；
// 禁用流程还会 DestroySessions，本进程立即生效）。
const userStatusCache = 10 * time.Second

// installUserGuard 让 RequireUser / OptionalUser 每次请求核对 users.status：非正常（禁用、注销、不存在）即拒绝并注销会话。
func installUserGuard(d *app.Deps) {
	if d.Sessions == nil || d.DB == nil {
		return
	}
	pool := d.DB
	d.Sessions.SetUserGuard(func(ctx context.Context, uid int64) (bool, error) {
		var status int16
		err := pool.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, uid).Scan(&status)
		if db.IsNoRows(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return status == enum.UserActive, nil
	}, userStatusCache)
}

// ---- user.create 引擎同步（「在引擎里创建用户」）----

// userCreate 只在 worker 运行：engine.ProvisionBuyer 建引擎 user（max_budget 0、回读）+ 生成并加密保存引擎 Key + /key/generate 回读；
// 成功后写 users.engine_synced_at。幂等可重放（引擎重建后重放会重新注册同一把 Key）。
func userCreate(d *app.Deps) outbox.Handler {
	return func(ctx context.Context, t outbox.Task) error {
		uid, err := ids.Parse(ids.User, t.ObjectID)
		if err != nil {
			return outbox.Permanent(fmt.Errorf("user.create: 对象 ID 不对 %q", t.ObjectID))
		}
		var exists bool
		if err := d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, uid).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return outbox.Permanent(fmt.Errorf("user.create: 用户 %s 不存在", t.ObjectID))
		}
		if d.Engine == nil || d.Decrypter == nil {
			return errors.New("user.create: 当前进程没有引擎管理或解密权限（只应在 worker 运行）")
		}
		if err := engine.ProvisionBuyer(ctx, d.Engine, d.DB, d.Decrypter, uid); err != nil {
			return err
		}
		_, err = d.DB.Exec(ctx, `UPDATE users SET engine_synced_at = now() WHERE id = $1`, uid)
		return err
	}
}

// awaitEngineAccount 在注册提交后等 worker 把这条 user.create 做完（「注册时同步开户一次」）：
// api 没有引擎 master key，开户仍只在 worker 执行；这里按 Config.RegisterEngineWait（默认 3 秒）每 100 毫秒看一次任务状态，
// 成功就返回 true，新买家拿到 Key 后的第一次调用不会撞上「引擎 Key 未就绪」503。超时、失败或出错返回 false，
// 注册照常成功，开户照旧由 outbox 异步重试，重试用尽的由每小时引擎核对补开户。
func awaitEngineAccount(ctx context.Context, d *app.Deps, taskID int64) bool {
	if d.Config == nil || d.Config.RegisterEngineWait <= 0 || taskID == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, d.Config.RegisterEngineWait)
	defer cancel()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		var st int16
		if err := d.DB.QueryRow(ctx, `SELECT status FROM engine_sync_tasks WHERE id = $1`, taskID).Scan(&st); err != nil {
			return false
		}
		switch st {
		case enum.SyncSucceeded:
			return true
		case enum.SyncFailed, enum.SyncAbandoned:
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}
