// Package notify 是站内信、邮件与公告。
//
// 本包负责：
//
//	接口（「账号与实名」、「用户管理」公告）：
//	  GET  /api/console/messages                         （?category=buy|sell|funds|system&unread=true；响应另带 unread_count）
//	  POST /api/console/messages/{id}/read、/api/console/messages/read-all
//	  GET、PUT /api/console/account/notify-settings
//	  GET、POST /api/admin/announcements
//	  POST /api/admin/announcements/{id}/publish、/withdraw （底座未登记「发布与下线公告」需要）
//	  GET  /api/announcements                            （底座未登记：已发布公告，游客可看）
//	表：messages、notify_settings、announcements
//	任务：无；outbox 任务 notify.email（worker 发邮件，见 email.go）
//
// 对其他模块导出：Send(ctx, q, Message) 在调用方事务里写站内信；事件类型见 kinds.go（Kind*）。
package notify

import (
	"net/http"
	"os"
	"strings"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d}

	r.Console("GET /api/console/messages", h.wrap(h.listMessages))
	r.Console("POST /api/console/messages/{id}/read", h.wrap(h.readMessage))
	r.Console("POST /api/console/messages/read-all", h.wrap(h.readAll))
	r.Console("GET /api/console/account/notify-settings", h.wrap(h.getSettings))
	r.Console("PUT /api/console/account/notify-settings", h.wrap(h.putSettings))

	r.Admin("GET /api/admin/announcements", app.OperatorSuper, h.wrap(h.adminListAnnouncements))
	r.Admin("POST /api/admin/announcements", app.OperatorSuper, h.wrap(h.adminCreateAnnouncement))
	r.Admin("POST /api/admin/announcements/{id}/publish", app.OperatorSuper, h.wrap(h.adminPublishAnnouncement))
	r.Admin("POST /api/admin/announcements/{id}/withdraw", app.OperatorSuper, h.wrap(h.adminWithdrawAnnouncement))
	r.Public("GET /api/announcements", h.wrap(h.publicAnnouncements))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 返回本模块负责的 outbox 任务处理函数：notify.email。
// 发件适配器按 ST_EMAIL_PROVIDER 选（EmailSenderFromEnv）；配置错误时登记 kind 但不给处理函数（任务留在队列里，启动日志报错）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	sender, err := EmailSenderFromEnv(d, nil)
	if err != nil {
		if d.Log != nil {
			d.Log.Error("notify: 邮件渠道配置错误，邮件任务暂不处理", "err", err)
		}
		return map[string]outbox.Handler{TaskEmail: nil}
	}
	if d.DB == nil {
		return map[string]outbox.Handler{TaskEmail: nil}
	}
	sender = withChannel(d.Channels, sender) // 后台配置的邮件推送优先
	h := &handlers{d: d}
	w := &emailWorker{q: d.DB, sender: sender, now: h.now, web: strings.TrimSpace(os.Getenv("ST_PUBLIC_WEB_BASE"))}
	return map[string]outbox.Handler{TaskEmail: w.handle}
}

type handlers struct{ d *app.Deps }

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}
