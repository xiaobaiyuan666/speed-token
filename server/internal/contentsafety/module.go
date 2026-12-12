package contentsafety

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// Register 登记管理端接口（路由见 api.go、guard.go、words.go）。全部只给运营（超管照常通过），财务不可用。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := newHandler(d)
	H := httpx.Handle
	r.Admin("GET /api/admin/content-hits", app.Operator, H(h.list))
	r.Admin("GET /api/admin/content-hits/view-requests", app.Operator, H(h.listViews))
	r.Admin("POST /api/admin/content-hits/view-requests/{id}/review", app.Operator, H(h.reviewView))
	r.Admin("GET /api/admin/content-hits/{id}", app.Operator, H(h.detail))
	r.Admin("POST /api/admin/content-hits/{id}/view-requests", app.Operator, H(h.createView))
	r.Admin("POST /api/admin/content-hits/{id}/reveal", app.Operator, H(h.reveal))
	r.Admin("POST /api/admin/content-hits/{id}/review", app.Operator, H(h.review))
	r.Admin("POST /api/admin/content-hits/{id}/hold", app.Operator, H(h.hold))
	r.Admin("POST /api/admin/content-hits/{id}/unlock-key", app.Operator, H(h.unlockKey))
	// 护栏模式与费用看板、平台敏感词库
	r.Admin("GET /api/admin/content-safety/guard", app.Operator, H(h.getGuard))
	r.Admin("PUT /api/admin/content-safety/guard", app.Operator, H(h.putGuard))
	r.Admin("GET /api/admin/content-safety/words", app.Operator, H(h.listWords))
	r.Admin("POST /api/admin/content-safety/words", app.Operator, H(h.addWord))
	r.Admin("POST /api/admin/content-safety/words/import", app.Operator, H(h.importWords))
	r.Admin("PATCH /api/admin/content-safety/words/{id}", app.Operator, H(h.patchWord))
}

// Jobs 是本模块的定时任务（worker）。
func Jobs(d *app.Deps) []app.Job {
	now := time.Now
	if d.Clock != nil {
		now = d.Clock.Now
	}
	return []app.Job{
		{Name: "contentsafety.body_purge", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "清除满 6 个月的内容安全命中正文密文（法律保全中的不清）",
			Run: func(ctx context.Context) error {
				n, err := PurgeBodies(ctx, d.DB, now())
				if n > 0 && d.Log != nil {
					d.Log.Info("contentsafety: 命中正文已清除", "rows", n)
				}
				return err
			}},
		{Name: "contentsafety.escalate_retry", Proc: app.ProcWorker, Every: 10 * time.Minute,
			Doc: "补做重复命中升级：近 1 小时有命中、最新一条还没挂风控事件的用户重算一次（升级失败不丢命中行）",
			Run: func(ctx context.Context) error {
				st := NewStore(d.DB, d.Settings)
				st.now = now
				_, err := st.RetryEscalations(ctx)
				return err
			}},
		{Name: "contentsafety.cleanup", Proc: app.ProcWorker, Every: 24 * time.Hour,
			Doc: "删除超过 content_hit_meta_days（不低于 190 天）的命中处置元数据（法律保全中的不删）",
			Run: func(ctx context.Context) error {
				days := 365
				if d.Settings != nil {
					days = d.Settings.ContentSafety(ctx).MetaDays
				}
				n, err := CleanupHits(ctx, d.DB, days, now())
				if n > 0 && d.Log != nil {
					d.Log.Info("contentsafety: 命中元数据已清理", "rows", n)
				}
				return err
			}},
	}
}

// SyncHandlers 本模块没有引擎同步任务。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
