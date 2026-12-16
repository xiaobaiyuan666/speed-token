// Package report 是买入用量、卖出收入与质量报告、平台大盘、小时和日汇总表。
//
// 本包负责：
//
//	接口（「交易大厅」「我的买入」「我的卖出」、「运营总览」）：
//	  GET /api/console/hall/overview（未开通卖出能力的不返回卖出部分）
//	  GET /api/console/buy/usage（按模型、Key、天、挂牌、用量标签 tag（读明细）；筛选 model、key、listing_id、seller_id、tag、untagged）
//	  GET /api/console/sell/quality、/api/console/sell/revenue
//	  GET /api/admin/overview（金额类卡片按角色过滤）
//	  GET /api/admin/todos（只返回待办，顶栏轮询用；方案）
//	  POST、GET /api/console/contact；GET /api/admin/contact-requests、POST …/{id}/reply（联系平台）
//	表：usage_hourly、usage_daily；staff_notifications（员工通知）、contact_requests（用户留言）
//	任务：report.hourly、report.daily（从 usage_records 汇总；日表按北京时间切日）、report.staff_notify（每分钟按待办生成员工通知）
package report

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d, todos: newTodosCache(todosCacheTTLFromEnv())}

	r.Console("GET /api/console/hall/overview", httpx.Handle(h.overview))
	r.Console("GET /api/console/buy/usage", httpx.Handle(h.buyUsage))
	r.Console("GET /api/console/buy/usage/compare", httpx.Handle(h.buyUsageCompare))
	r.Console("GET /api/console/buy/usage/alternatives", httpx.Handle(h.buyAlternatives))
	registerBuyerQuotes(r, h)
	r.Public("GET /api/market/models/{code}/delivery", httpx.Handle(h.quoteDelivery))
	r.Console("GET /api/console/sell/listings/{id}/delivery", httpx.Handle(h.sellerListingDelivery))
	r.Console("GET /api/console/sell/listings/{id}/retry-origins", httpx.Handle(h.sellerRetryOrigins))
	r.Console("GET /api/console/sell/quality", httpx.Handle(h.sellQuality))
	r.Console("GET /api/console/sell/returns", httpx.Handle(h.sellerReturns))
	r.Console("GET /api/console/sell/revenue", httpx.Handle(h.sellRevenue))

	r.Admin("GET /api/admin/overview", app.AnyStaff, httpx.Handle(h.adminOverview))
	r.Admin("GET /api/admin/market-supply", app.Operator, httpx.Handle(h.adminMarketSupply))
	r.Admin("GET /api/admin/market-supply/watch-outcomes", app.Operator, httpx.Handle(h.adminWatchOutcomes))
	r.Admin("GET /api/admin/market-supply/demands", app.Operator, httpx.Handle(h.adminDemandMatches))
	r.Admin("GET /api/admin/market-supply/returns", app.Operator, httpx.Handle(h.adminMarketReturns))
	r.Admin("GET /api/admin/market-supply/listing-delivery", app.Operator, httpx.Handle(h.adminListingDelivery))
	r.Admin("GET /api/admin/market-supply/retry-origins", app.Operator, httpx.Handle(h.adminRetryOrigins))
	r.Admin("GET /api/admin/market-supply/delivery", app.Operator, httpx.Handle(h.adminMarketDelivery))
	r.Admin("GET /api/admin/overview/sellers", app.AnyStaff, httpx.Handle(h.adminTradeSellers))
	r.Admin("GET /api/admin/overview/trades", app.Finance, httpx.Handle(h.adminTradeCalls))
	r.Admin("GET /api/admin/overview/market-cash", app.Finance, httpx.Handle(h.adminMarketCash))
	r.Admin("GET /api/admin/overview/purchase-costs", app.Finance, httpx.Handle(h.adminPurchaseCosts))
	r.Admin("GET /api/admin/gift-flow", app.Finance, httpx.Handle(h.adminGiftFlow))
	r.Admin("GET /api/admin/gift-flow/review", app.Finance, httpx.Handle(h.adminGiftReview))
	r.Admin("GET /api/admin/funnel", app.AnyStaff, httpx.Handle(h.adminFunnel)) // 转化漏斗
	r.Admin("GET /api/admin/todos", app.AnyStaff, httpx.Handle(h.adminTodosOnly))
	r.Admin("GET /api/admin/todos/approvals", app.AnyStaff, httpx.Handle(h.adminApprovals))
	r.Admin("GET /api/admin/workbench/summary", app.AnyStaff, httpx.Handle(h.workbenchSummary))
	r.Admin("GET /api/admin/notifications", app.AnyStaff, httpx.Handle(h.staffNotifications))
	r.Admin("POST /api/admin/notifications/read", app.AnyStaff, httpx.Handle(h.staffNotificationsRead))
	r.Console("GET /api/console/sell/todos", httpx.Handle(h.sellerTodosAPI))
	// 联系平台（用户留言 → 运营待办 → 站内信回复）
	r.Console("POST /api/console/contact", httpx.Handle(h.createContact))
	r.Console("GET /api/console/contact", httpx.Handle(h.myContacts))
	r.Admin("GET /api/admin/contact-requests", app.Operator, httpx.Handle(h.adminContacts))
	r.Admin("POST /api/admin/contact-requests/{id}/reply", app.Operator, httpx.Handle(h.replyContact))
	// Alertmanager 告警经 api 转发到后台配置的群机器人（只在内部监听上）
	registerAlertForward(r, d)
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	ru := &Rollup{DB: d.DB, Clock: d.Clock}
	return []app.Job{
		{Name: "report.repeat_alerts", Proc: app.ProcWorker, Every: 5 * time.Minute, Run: func(ctx context.Context) error { return RunRepeatAlerts(ctx, d) }, Doc: "按个人订阅发送复购报价缺货、恢复或调价站内信"},
		{Name: "report.hourly", Proc: app.ProcWorker, Every: 5 * time.Minute, Run: ru.Hourly, Doc: "usage_records → usage_hourly（重算最近 3 小时）"},
		{Name: "report.daily", Proc: app.ProcWorker, Every: time.Hour, Run: ru.Daily, Doc: "usage_hourly → usage_daily（北京时间自然日；先重算最近 26 小时的小时桶）"},
		{Name: "report.staff_notify", Proc: app.ProcWorker, Every: time.Minute, Run: (&staffNotifier{h: &handlers{d: d}}).Run,
			Doc: "员工通知（T-O5）：按各员工的待办生成「有新待办 / 已超期 / 每日核对不平 / 你发起的单被复核」，同一件事只通知一次"},
	}
}

// SyncHandlers 返回本模块负责的 outbox 任务处理函数：staff.webhook（员工群机器人）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	s, err := newWebhookSender(d)
	if err != nil {
		if d.Log != nil {
			d.Log.Error("report: 群机器人客户端构造失败，staff.webhook 暂不处理", "err", err)
		}
		return map[string]outbox.Handler{TaskStaffWebhook: nil}
	}
	return map[string]outbox.Handler{TaskStaffWebhook: s.handle}
}
