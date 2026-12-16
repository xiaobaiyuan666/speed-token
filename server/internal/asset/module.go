// Package asset 是资产、资产版本、listing 与快速上架。
//
// 本包负责：
//
//	接口（「我的卖出」、「上架审核」）：
//	  POST /api/console/sell/quick/probe；GET /api/console/sell/quick/probe/{task_id}
//	  PUT / PATCH /api/console/sell/assets/{id}/listings（全量保存 / 仅保存所选）
//	  POST /api/console/sell/assets/{id}/submit
//	  GET  /api/console/sell/listings
//	  POST /api/console/sell/listings/{id}/pause、/resume、/delist
//	  PATCH /api/console/sell/listings/{id}；PUT /api/console/sell/listings/{id}/capabilities（能力声明）
//	  GET  /api/console/sell/assets、/api/console/sell/assets/{id}
//	  POST /api/console/sell/assets/{id}/pause、/resume、/delist
//	  PATCH /api/console/sell/assets/{id}
//	  POST /api/console/sell/assets/{id}/rotate-key、/change-base-url
//	  GET  /api/console/sell/assets/{id}/versions
//	  GET  /api/admin/assets、/api/admin/listings；单条 GET /api/admin/assets/{id}、/api/admin/listings/{id}
//	  POST /api/admin/listings/{id}/force-pause、/unpause、/force-delist（立即进网关拦截名单，必填原因，写审计）
//	  GET  /internal/egress/allowlist（底座分配：在册资产的 base_host 由本包维护）
//	  GET  /internal/egress/routes（卖家出站代理的反代路由表；egress_routes.go）
//	表：assets、asset_versions、listings、gateway_blocklist；listing 状态机（7 态）的状态变更都经本包
//	引擎同步：deployment.upsert、deployment.block、deployment.unblock、deployment.delete
//	  （listing → deployment 的投影由本包组装：解密卖家 Key、取当前价格版本与权重，调 engine.Build + UpsertDeployment 回读校验；
//	  pricing 改价、改权重后只入队 deployment.upsert，不自己调引擎）
//	任务：asset.pause_timeout（暂停超 pause_max_days 自动下架）、asset.idle_check（7 天无成功请求 → idle）、
//	  asset.price_cap_check（高于新限价上限超过 cap_grace_days → price_cap）、
//	  asset.quality_pause（5.3：24 小时低成功率 → low_success，计量偏差 → metering；billing 对账缺行持续为正经 AutoPause → reconcile）
//
// 卖家 Key 用 Deps.Encrypter 信封加密，AAD = "asset:<id>"；api 进程只能加密。接口只回显主机名和 Key 指纹。
package asset

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	registerVerificationHooks()

	// 快速上架三步
	r.Seller("POST /api/console/sell/quick/probe", quickProbe(d))
	r.Console("GET /api/console/sell/quick/probe/{task_id}", quickProbeResult(d))
	r.Seller("PUT /api/console/sell/assets/{id}/listings", putListings(d))
	r.Seller("PATCH /api/console/sell/assets/{id}/listings", putListings(d))
	r.Seller("POST /api/console/sell/assets/{id}/submit", submitAsset(d))

	// 我的挂牌
	r.Console("GET /api/console/sell/listings", myListings(d))
	r.Seller("POST /api/console/sell/listings/{id}/pause", listingAction(d, sellerPause))
	r.Seller("POST /api/console/sell/listings/{id}/resume", listingResume(d)) // 先连通检测再恢复
	r.Seller("POST /api/console/sell/listings/{id}/delist", listingAction(d, sellerDelist))
	r.Seller("PATCH /api/console/sell/listings/{id}", patchListing(d))
	r.Seller("PUT /api/console/sell/listings/{id}/capabilities", putCapabilities(d)) // 能力声明

	// 我的资产
	r.Console("GET /api/console/sell/assets", myAssets(d))
	r.Console("GET /api/console/sell/assets/{id}", myAsset(d))
	r.Seller("POST /api/console/sell/assets/{id}/pause", assetAction(d, sellerPause, func(l *Listing) bool { return l.Status == enumListed }))
	r.Seller("POST /api/console/sell/assets/{id}/resume", assetResume(d)) // 先连通检测再恢复
	r.Seller("POST /api/console/sell/assets/{id}/delist", assetAction(d, sellerDelistAsset, func(l *Listing) bool { return l.Status == enumListed || l.Status == enumPaused }))
	r.Seller("PATCH /api/console/sell/assets/{id}", patchAsset(d))
	r.Seller("POST /api/console/sell/assets/{id}/rotate-key", rotateKey(d))
	r.Seller("POST /api/console/sell/assets/{id}/change-base-url", changeBaseURL(d))
	r.Seller("PUT /api/console/sell/assets/{id}/proxy", changeProxy(d))
	r.Console("GET /api/console/sell/assets/{id}/versions", assetVersions(d))

	// 管理端「上架审核」
	r.Admin("GET /api/admin/assets", app.Operator, adminAssets(d))
	r.Admin("GET /api/admin/assets/{id}", app.Operator, adminAsset(d))
	r.Admin("GET /api/admin/listings", app.Operator, adminListings(d))
	r.Admin("GET /api/admin/listings/{id}", app.Operator, adminListing(d))
	r.Admin("POST /api/admin/listings/{id}/force-pause", app.Operator, adminAction(d, forcePause))
	r.Admin("POST /api/admin/listings/{id}/unpause", app.Operator, adminAction(d, unpause))
	r.Admin("POST /api/admin/listings/{id}/force-delist", app.Operator, adminAction(d, forceDelist))

	// 内部：上游出站代理拉取主机名单
	r.Internal("GET /internal/egress/allowlist", egressAllowlist(d))
	r.Internal("GET /internal/egress/routes", egressRoutes(d))

	// 上游平台与分组接入
	registerPlatforms(r, d)
}

// Jobs 返回本模块的定时任务。worker、probe 进程不调 Register，verification 的挂钩也在这里注册（验真在 probe 里出结论）。
func Jobs(d *app.Deps) []app.Job {
	registerVerificationHooks()
	return []app.Job{
		{Name: "asset.pause_timeout", Proc: app.ProcWorker, Every: time.Hour, Doc: "暂停超过 pause_max_days 的 listing 自动下架（《业务规则》第 3 节）",
			Run: func(ctx context.Context) error { return RunPauseTimeout(ctx, d) }},
		{Name: "asset.idle_check", Proc: app.ProcWorker, Every: time.Hour, Doc: "7 天无成功请求的 listing 暂停，pause_reason=idle",
			Run: func(ctx context.Context) error { return RunIdleCheck(ctx, d) }},
		{Name: "asset.price_cap_check", Proc: app.ProcWorker, Every: time.Hour, Doc: "挂牌价高于新限价上限超过 cap_grace_days 的暂停，pause_reason=price_cap（6.2）",
			Run: func(ctx context.Context) error { return RunPriceCapCheck(ctx, d) }},
		{Name: "asset.quality_pause", Proc: app.ProcWorker, Every: 5 * time.Minute, Doc: "24 小时成功率 < 80% → low_success；超容差占比 > 10% 或上游 token 汇总高出平台计数 5% → metering（5.3，样本 ≥ 50）",
			Run: func(ctx context.Context) error { return RunQualityPause(ctx, d) }},
		{Name: "asset.key_purge", Proc: app.ProcWorker, Every: time.Hour, Doc: "全部下架满 key_retention_days 的资产销毁 Key 密文（4.4 第 6 条）",
			Run: func(ctx context.Context) error { return RunKeyPurge(ctx, d) }},
		{Name: "asset.discovery", Proc: app.ProcProbe, Every: 2 * time.Second, Doc: "快速上架第一步的连通与模型发现（probe 直连，不跟随重定向；A19）",
			Run: func(ctx context.Context) error { return RunDiscovery(ctx, d) }},
	}
}
