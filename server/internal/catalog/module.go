// Package catalog 是模型目录与官方端点表。
//
// 本包负责：
//
//	接口（「模型目录」，「我的卖出」）：
//	  GET、POST /api/admin/models；PATCH /api/admin/models/{code}
//	  GET、POST /api/admin/endpoints；PATCH /api/admin/endpoints/{id}（运营发起、超管复核）
//	  GET、POST /api/admin/model-requests（1b，保持 501；新增模型申请并入目录缺口）
//	  POST /api/console/sell/model-requests（卖家申请加入目录，记进目录缺口）
//	  GET  /api/admin/catalog-gaps、POST /api/admin/catalog-gaps/{name}/ignore、/reopen、/alias（目录缺口；设为别名）
//	  GET  /api/admin/models/{code}/onboarding（上新向导步骤清单）
//	  GET  /api/console/models（用户控制台只读目录：启用中的模型，带 listable；平台模型下拉、模型选项）
//	表：models_catalog、official_endpoints、catalog_gaps、catalog_gap_sellers
//	任务：无
//
// 对其他模块导出：Get / Resolve（统一模型名或别名 → model_code，gateway 入口映射）、OfficialEndpointFor（官方直连判定，
// 只看规范化后的主机名与启用行 host 完全一致；asset 上架、换地址时调用）、EnabledHosts（出站允许名单）、
// EndpointsForModel（上架时带出推荐地址）、Model.PriceLimits（限价上下限，pricing 校验挂牌价）、SetBaselineVersion（verification）、
// RecalcLowBalanceThreshold（挂牌价变动后重算低余额阈值）。
// 「最低价」等行情口径不在这里，在 market。
package catalog

import (
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
//
// 官方端点的复核使用独立接口 POST /api/admin/endpoints/{id}/review（仅超管），
// 与 /service-fee-rules/{id}/review、/adjustments/{id}/review 同形；PATCH 只发起变更（README「模块实现记录」）。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	ni := app.NotImplemented
	m := &adminModels{d: d}
	e := &adminEndpoints{d: d}

	r.Console("GET /api/console/models", httpx.Handle((&consoleModels{d: d}).list))
	r.Console("GET /api/console/models/match", httpx.Handle((&consoleModels{d: d}).match)) // 上游模型名 → 平台统一模型名（match.go）

	r.Admin("GET /api/admin/models", app.Operator, httpx.Handle(m.list))
	r.Admin("POST /api/admin/models", app.Operator, httpx.Handle(m.create))
	r.Admin("PATCH /api/admin/models/{code}", app.Operator, httpx.Handle(m.patch))

	r.Admin("GET /api/admin/endpoints", app.Operator, httpx.Handle(e.list))
	r.Admin("POST /api/admin/endpoints", app.Operator, httpx.Handle(e.create))
	r.Admin("PATCH /api/admin/endpoints/{id}", app.Operator, httpx.Handle(e.patch))
	r.Admin("POST /api/admin/endpoints/{id}/review", app.SuperOnly, httpx.Handle(e.review))

	// 目录缺口（卖家检测发现、申请加入目录的模型名）与上新向导
	r.Admin("GET /api/admin/catalog-gaps", app.Operator, httpx.Handle(m.gaps))
	r.Admin("POST /api/admin/catalog-gaps/{name}/ignore", app.Operator, httpx.Handle(m.gapDecide(GapIgnored)))
	r.Admin("POST /api/admin/catalog-gaps/{name}/reopen", app.Operator, httpx.Handle(m.gapDecide(GapOpen)))
	r.Admin("POST /api/admin/catalog-gaps/{name}/alias", app.Operator, httpx.Handle(m.gapAlias))
	r.Admin("GET /api/admin/models/{code}/onboarding", app.Operator, httpx.Handle(m.onboarding))
	r.Seller("POST /api/console/sell/model-requests", httpx.Handle((&sellerRequests{m: m}).create))

	// 1b：管理端「新增模型申请」并入目录缺口（GET /api/admin/catalog-gaps），这两个保持 501
	r.Admin("GET /api/admin/model-requests", app.Operator, ni)
	r.Admin("POST /api/admin/model-requests", app.Operator, ni)
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

func nowOf(d *app.Deps) time.Time {
	if d != nil && d.Clock != nil {
		return d.Clock.Now()
	}
	return time.Now().UTC()
}
