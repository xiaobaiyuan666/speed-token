// Package pricing 是价格版本、平台服务费规则、引擎单价换算、路由权重与定价提示。
//
// 本包负责：
//
//	接口（「交易大厅」「我的卖出」、「模型目录」「上架审核」）：
//	  GET  /api/console/hall/sell-hint（市场最低价排除本人挂牌、平台指导价、参考价、价格上下限）
//	  GET  /api/market/price-changes（涨价预告，游客可看；涨价排好时通知近 7 天调用过的买家，见 raise_notify.go）
//	  POST /api/console/sell/listings/{id}/price-changes（降价下一整分钟生效、涨价 price_raise_notice_hours 后生效，每日 price_change_daily_max 次）
//	  GET  /api/console/sell/assets/{id}/price-rules、PUT / DELETE /api/console/sell/listings/{id}/price-rule（自动调价规则）
//	  POST /api/console/sell/assets/{id}/price-batch（批量改价）、POST /api/console/sell/listings/{id}/price-to-cap（降到上限）
//	  GET、POST /api/admin/service-fee-rules（财务发起）
//	  POST /api/admin/service-fee-rules/{id}/review（超管复核）
//	  PATCH /api/admin/listings/{id}（改权重；不能改卖家挂牌价）
//	表：listing_prices、service_fee_rules；维护 listings.current_price_id、weight、route_tier、
//	  models_catalog.low_balance_threshold（挂牌价变动时重算）
//	任务：pricing.apply_scheduled（到点的价格版本生效并入队 deployment.upsert）、pricing.weights（按价格、成功率、延迟重算权重与分层，
//	  写 listings 后入队 deployment.upsert；平台服务费率不参与权重）、pricing.guide_price（每日：近 7 天成交量加权均价）、
//	  pricing.auto_rules（每 10 分钟：卖家自动调价规则，每天最多代调一次）
//
// 金额规则用 platform/money：单价 money.UnitPrice（微元/百万 token，最多 4 位小数）、写入引擎 money.EnginePerToken、
// 服务费 money.Split。费率取请求开始时刻的快照（卖家特殊费率 > 平台默认费率，下限为平台默认行的 min_rate_ppm）。
package pricing

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)

	r.Console("GET /api/console/hall/sell-hint", sellHint(d))
	r.Seller("POST /api/console/sell/listings/{id}/price-changes", priceChange(d))
	// 自动调价规则、批量改价、降到上限
	r.Seller("GET /api/console/sell/assets/{id}/price-rules", listPriceRules(d))
	r.Seller("PUT /api/console/sell/listings/{id}/price-rule", putPriceRule(d))
	r.Seller("DELETE /api/console/sell/listings/{id}/price-rule", deletePriceRule(d))
	r.Seller("POST /api/console/sell/assets/{id}/price-batch", batchPrice(d))
	r.Seller("POST /api/console/sell/listings/{id}/price-to-cap", priceToCap(d))
	// 涨价预告（游客可看）
	r.Public("GET /api/market/price-changes", upcomingRaises(d))

	// 标「财务发起」，权限矩阵为「运营只读」，读接口放开给运营
	r.Admin("GET /api/admin/service-fee-rules", app.OperatorFinance, listFeeRules(d))
	r.Admin("POST /api/admin/service-fee-rules", app.Finance, createFeeRule(d))
	r.Admin("POST /api/admin/service-fee-rules/{id}/review", app.SuperOnly, reviewFeeRule(d))
	r.Admin("PATCH /api/admin/listings/{id}", app.Operator, adminPatchListing(d))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	return []app.Job{
		{Name: "pricing.apply_scheduled", Proc: app.ProcWorker, Every: 15 * time.Second, Doc: "到点生效的价格版本更新 current_price_id 并入队 deployment.upsert（6.3）",
			Run: func(ctx context.Context) error { return RunApplyScheduled(ctx, d) }},
		{Name: "pricing.weights", Proc: app.ProcWorker, Every: time.Minute, Doc: "重算路由权重与 route_tier（7.2、A11），变化时入队 deployment.upsert",
			Run: func(ctx context.Context) error { return RunWeights(ctx, d) }},
		{Name: "pricing.auto_rules", Proc: app.ProcWorker, Every: 10 * time.Minute, Doc: "卖家自动调价规则：每条每个北京自然日最多代调一次，照 6.3 提交（Z04，D61）",
			Run: func(ctx context.Context) error { return RunAutoRules(ctx, d) }},
		{Name: "pricing.guide_price", Proc: app.ProcWorker, Every: 24 * time.Hour, Doc: "平台指导价 = 近 7 天成交量加权均价（6.2）",
			Run: func(ctx context.Context) error { return RunGuidePrice(ctx, d) }},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数（deployment.* 由 asset 执行，本包只入队）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
