// Package market 是交易大厅：行情聚合、挂牌报价表、快速买入面板数据。
//
// 本包负责：
//
//	接口（「交易大厅」、「运营总览」）：
//	  GET /api/market/ticker（ETag + computed_at，Redis 缓存 30 秒）
//	  GET /api/market/models/{code}
//	  GET /api/market/models/{code}/quotes（Redis 缓存 15 秒；不返回卖家实名和接口地址；每行带 source_tag、privacy_notice_code）
//	  GET /api/market/models/{code}/metrics
//	  GET /api/market/models/{code}/trend（模型全部在售挂牌合计的成功率、首字延迟、输出吞吐曲线，默认 7 天）
//	  GET /api/market/models/{code}/price-history、GET /api/market/pricing（实时价格页，price_hourly.go）
//	  GET /api/market/listings/{short_code}
//	  GET /api/market/filters
//	  GET /api/market/notices（隐私披露文案，读 disclosure_versions）
//	  GET /api/market/status、GET /api/market/incidents（全站状态页与事故公告，status.go、incidents.go）
//	  GET/PUT /api/console/hall/watchlist（自选存账号，watchlist.go）；ticker 每行 min_price_7d（price_daily.go）
//	  GET/POST /api/admin/status-incidents、PUT/DELETE …/{id}、POST …/{id}/updates /resolve（事故公告管理）
//	  GET /api/console/hall/quick-buy
//	  GET /api/admin/market
//	  （trust.go、grade.go、trust_appeal.go、trust_method.go）：
//	  GET /api/market/listings/{short_code}/trust-report（可信报告，Redis 缓存 5 分钟）、GET /api/market/trust-methodology、
//	  GET /api/market/sellers（卖家列表，可按等级筛选）、GET /api/console/sell/grade、GET/POST /api/console/sell/trust-appeals、
//	  POST /api/console/sell/trust-appeals/{id}/withdraw、GET /api/admin/seller-grades、POST /api/admin/seller-grades/recompute
//	  （管理端申诉处理与等级管理，trust_appeal.go、grade_admin.go、grade_override.go）：
//	  GET /api/admin/trust-appeals、GET …/{id}、POST …/{id}/accept /propose /review（受理 → 初审 → 另一人复核）；
//	  GET /api/admin/seller-grades/summary、GET …/{seller_id}、POST …/{seller_id}/recompute、POST …/{seller_id}/overrides；
//	  GET /api/admin/grade-overrides、POST …/{id}/approve /reject（超管）/cancel /revoke
//	  表：listing_trust_baselines、seller_grades、seller_grade_history、trust_appeals、trust_appeal_events、seller_grade_overrides、seller_grade_runs
//	  任务：market.trust_baselines（每小时）、market.seller_grades（每小时检查，北京时间每天第一次运行时重算）、
//	  market.grade_overrides（每分钟：结束到期的人工调整、作废 7 天没审批的）
//	表：listing_stats_5m（billing 入账时累加，本包负责建表后的保留期清理）、listing_metrics、listing_metrics_history、
//	  market_model_stats；disclosure_versions
//	任务：market.aggregate（每 ST_MARKET_REFRESH_SECONDS 秒，listing_metrics 与 market_model_stats）、
//	  market.metrics_history（按天快照）、market.stats_cleanup（listing_stats_5m 保留 35 天）、
//	  market.price_hourly_cleanup（market_price_hourly 保留 90 天）
//
// 「最低价」口径：在售且验真正常的挂牌中综合单价 (3 × 输入价 + 输出价) ÷ 4 最低的那一个挂牌的一对价格，
// 比例取系统设置 composite_price_weights。改价、上架、暂停、下架立即重算对应模型行：其他模块在业务事务提交后调用
// market.New(d).RefreshModel(ctx, model_code)；定价提示用 MarketMin（可排除本人挂牌）。口径细节见 aggregate.go 文件头。
package market

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// New 返回本模块的聚合器（其他模块在改价、上架、暂停、下架后调 RefreshModel 即时重算对应模型行）。
func New(d *app.Deps) *Aggregator {
	return &Aggregator{DB: d.DB, Q: d.DB, Settings: d.Settings, Clock: d.Clock, Cache: &Cache{R: d.Redis}}
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d, cache: &Cache{R: d.Redis}}

	r.Public("GET /api/market/ticker", httpx.Handle(h.ticker))
	r.Public("GET /api/market/models/{code}", httpx.Handle(h.model))
	r.Public("GET /api/market/models/{code}/quotes", httpx.Handle(h.quotes))
	r.Public("GET /api/market/models/{code}/metrics", httpx.Handle(h.metrics))
	r.Public("GET /api/market/models/{code}/trend", httpx.Handle(h.trend))
	// 实时价格页（price_hourly.go）
	r.Public("GET /api/market/models/{code}/price-history", httpx.Handle(h.priceHistory))
	r.Public("GET /api/market/pricing", httpx.Handle(h.pricing))
	r.Public("GET /api/market/listings/{short_code}", httpx.Handle(h.listing))
	r.Public("GET /api/market/filters", httpx.Handle(h.filters))
	r.Public("GET /api/market/notices", httpx.Handle(h.notices))
	// 全站状态页、事故公告（status.go、incidents.go）
	r.Public("GET /api/market/status", httpx.Handle(h.status))
	r.Public("GET /api/market/incidents", httpx.Handle(h.incidents))
	// 对外推理接入地址（站内开发者文档 /docs 游客也要显示正确的地址，api_base.go）
	r.Public("GET /api/market/api-base", httpx.Handle(h.apiBase))

	r.Console("GET /api/console/hall/quick-buy", httpx.Handle(h.quickBuy))
	r.Console("GET /api/console/hall/examples", httpx.Handle(h.keyExamples))
	r.Console("GET /api/console/hall/recommended", httpx.Handle(h.recommended)) // 注册后落地的推荐模型
	// 自选存到账号（watchlist.go）
	r.Console("GET /api/console/hall/watchlist", httpx.Handle(h.getWatchlist))
	r.Console("PUT /api/console/hall/watchlist", httpx.Handle(h.putWatchlist))
	r.Console("GET /api/console/hall/watch-alerts", httpx.Handle(h.getWatchAlerts))
	r.Console("PUT /api/console/hall/watch-alerts", httpx.Handle(h.putWatchAlerts))
	registerDemands(r, h)

	r.Admin("GET /api/admin/market", app.Operator, httpx.Handle(h.adminMarket))
	r.Admin("GET /api/admin/status-incidents", app.Operator, httpx.Handle(h.adminIncidents))
	r.Admin("POST /api/admin/status-incidents", app.Operator, httpx.Handle(h.createIncident))
	r.Admin("PUT /api/admin/status-incidents/{id}", app.Operator, httpx.Handle(h.updateIncident))
	r.Admin("POST /api/admin/status-incidents/{id}/updates", app.Operator, httpx.Handle(h.addIncidentUpdate))
	r.Admin("POST /api/admin/status-incidents/{id}/resolve", app.Operator, httpx.Handle(h.resolveIncident))
	r.Admin("DELETE /api/admin/status-incidents/{id}", app.Operator, httpx.Handle(h.hideIncident))

	// 可信报告、方法说明、卖家等级、卖家列表、申诉（trust_appeal.go）
	h.agg = New(d)
	registerTrust(r, h)
	r.Public("GET /api/market/sellers/{seller_ref}", httpx.Handle(h.storefront))
	registerSellerStore(r, h)
	registerStoreFavorites(r, h)
	// 卖家经营分析（seller_analytics.go）：GET /api/console/sell/analytics、…/analytics/listings/{id}
	registerSellerAnalytics(r, h)
	r.Console("GET /api/console/sell/opportunities", httpx.Handle(h.sellerOpportunities))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	every := d.Config.MarketRefresh
	if every <= 0 {
		every = time.Minute
	}
	a := New(d)
	return []app.Job{
		{Name: "market.aggregate", Proc: app.ProcWorker, Every: every, Run: a.Run,
			Doc: "从 listing_stats_5m 滚动求和到 listing_metrics，再汇总 market_model_stats（2.1）"},
		{Name: "market.watch_alerts", Proc: app.ProcWorker, Every: every, Run: a.WatchAlertsJob,
			Doc: "检查自选模型的有效供给与最低综合单价，按账号偏好发送恢复供应、降价站内信"},
		{Name: "market.demand_alerts", Proc: app.ProcWorker, Every: every, Run: a.DemandAlertsJob,
			Doc: "按卖家订阅汇总新匹配的可回应求购，最多每小时一封站内信"},
		{Name: "market.metrics_history", Proc: app.ProcWorker, Every: time.Hour, Run: a.MetricsHistory,
			Doc: "listing_metrics 按天快照到 listing_metrics_history"},
		{Name: "market.trust_baselines", Proc: app.ProcWorker, Every: time.Hour, Run: a.TrustBaselinesJob,
			Doc: "把新的上架 / 变更验真通过报告并入可信报告基线 listing_trust_baselines（D38）"},
		{Name: "market.seller_grades", Proc: app.ProcWorker, Every: time.Hour, Run: a.SellerGradesJob,
			Doc: "卖家等级：北京时间每天第一次运行时按 seller_grade_rules 重算 seller_grades 并写当天历史（D39）"},
		{Name: "market.grade_overrides", Proc: app.ProcWorker, Every: time.Minute, Run: a.GradeOverridesJob,
			Doc: "卖家等级人工调整：到期的结束并回到公式结果，待审批 7 天的作废（D45）"},
		{Name: "market.stats_cleanup", Proc: app.ProcWorker, Every: 24 * time.Hour,
			Run: func(ctx context.Context) error { _, err := a.StatsCleanup(ctx); return err },
			Doc: "删除超过 35 天的 listing_stats_5m 分区"},
		{Name: "market.price_hourly_cleanup", Proc: app.ProcWorker, Every: 24 * time.Hour,
			Run: func(ctx context.Context) error { _, err := a.PriceHourlyCleanup(ctx); return err },
			Doc: "删除超过 90 天的 market_price_hourly 小时行"},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
