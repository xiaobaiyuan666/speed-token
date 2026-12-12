// Package admin 是管理端登录、用户管理、系统设置、后台账号、审计查询、引擎状态与重建。
//
// 本包负责：
//
//	接口：
//	  POST /api/admin/auth/login、/logout（后台独立登录，强制两步验证：platform/auth 的 VerifyTOTP，TOTP 密钥信封加密存 staff.totp_secret_enc）
//	  POST /api/admin/auth/totp/bind（本包补充：首次登录绑定两步验证的第二步）
//	  POST /api/admin/auth/password（本包补充：本人改密码；新建或重置密码后首次登录要求修改）
//	  GET  /api/admin/auth/me（底座补登记，03 未列出，前端会话探测用）
//	  GET  /api/admin/engine/status、/api/admin/engine/sync-tasks（outbox.Stats）
//	  POST /api/admin/engine/sync-tasks/{id}/retry（outbox.Retry）
//	  POST /api/admin/engine/rebuild（超管，二次确认，从业务库全量重建引擎配置）
//	  GET  /api/admin/users、/api/admin/users/{id}
//	  POST /api/admin/users/{id}/disable、/enable（禁用时拦截其全部 Key、暂停其全部挂牌、auth.Manager.DestroyAll）
//	  POST /api/admin/users/{id}/sell-freeze、/sell-unfreeze
//	  POST /api/admin/users/{id}/phone（超管协助更换手机号：原因必填、注销会话、审计）
//	  PATCH /api/admin/users/{id}/seller-profile（运营发起、超管复核；auto_approve 只有 NULL / false 两档）
//	  POST /api/admin/users/{id}/seller-profile/review、GET /api/admin/seller-profile-changes（本包补充：复核与待复核列表）
//	  GET、PUT /api/admin/settings（超管；读写 system_settings，改完调用 settings.Store.Invalidate）
//	  GET /api/admin/settings/changes、POST /api/admin/settings/changes/{id}/review（本包补充：复核类设置的待复核与复核）
//	  GET、POST /api/admin/staff；PATCH /api/admin/staff/{id}；POST /api/admin/staff/{id}/issue-password（超管；
//	  建号、重置密码后由另一位超管签发初始密码）
//	  GET  /api/admin/audit（超管）
//	  GET  /api/admin/setup-status（超管；上线准备 12 项，setup_status.go）
//	  GET  /api/admin/search?q=（任意后台角色，按角色过滤；顶栏全局搜索，search.go）
//	表：staff、system_settings、setting_change_requests、seller_profile_change_requests（本包迁移）；
//	  读 audit_logs、engine_sync_tasks；读 users、seller_profiles、identity_verifications、wallets、seller_balances、listings、api_keys、
//	  reconcile_runs、usage_events_raw、egress_denied_logs（只读，展示用）；
//	  用户禁用 / 启用经 account.SetStatus，冻结 / 解冻卖出经 kyc.SetSellFrozen；卖家档案复核通过时本包直接写
//	  seller_profiles 的 hold_days、listing_limit、auto_approve（kyc 未导出设置函数，README「模块实现记录 · admin」）
//	引擎同步：rebuild.buyer（本包认领：全量重建时调 engine.ProvisionBuyer 重新注册买家，见 engine.go「全量重建」）
//	任务：admin.audit_chain（worker，审计上链与每日根哈希）、admin.audit_root_publish（probe，根文件写对象存储）
//
// 所有管理端写操作都要 audit.Write（7.7）。
package admin

import (
	"net/http"
	"os"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) { register(mux, d, newHandler(d)) }

func register(mux *http.ServeMux, d *app.Deps, h *handler) {
	r := app.NewRouter(mux, d)
	H := func(f func(w http.ResponseWriter, r *http.Request) error) http.Handler { return handle(f) }

	r.Public("POST /api/admin/auth/login", H(h.login))
	r.Public("POST /api/admin/auth/totp/bind", H(h.bindTOTP))
	r.Public("POST /api/admin/auth/logout", H(h.logout))
	// 当前后台账号（用户名、角色、是否已绑定 TOTP）。前端 web/src/api/admin/auth.ts 的 getStaffMe 依赖此接口。
	r.Admin("GET /api/admin/auth/me", app.AnyStaff, H(h.me))
	r.Admin("POST /api/admin/auth/password", app.AnyStaff, H(h.changePassword))
	// 列表页签上的数字一次取齐（逐个按原列表接口取 total，子请求仍各自校验角色）
	r.Admin("GET "+listCountsPath, app.AnyStaff, H(listCountsHandler(mux)))

	// 财务负责对账，引擎状态与同步任务两个只读接口放开给财务；重试、重建仍只给运营 / 超管
	r.Admin("GET /api/admin/engine/status", app.OperatorFinance, H(h.engineStatus))
	r.Admin("GET /api/admin/engine/sync-tasks", app.OperatorFinance, H(h.listSyncTasks))
	r.Admin("POST /api/admin/engine/sync-tasks/{id}/retry", app.OperatorSuper, H(h.retrySyncTask))
	r.Admin("POST /api/admin/engine/rebuild", app.SuperOnly, H(h.rebuild))

	// 标「运营」 角色为运营、财务、超管（财务在本页发起调账；金额类字段对运营脱敏到量级），读接口放开给财务
	r.Admin("GET /api/admin/users", app.OperatorFinance, H(h.listUsers))
	r.Admin("GET /api/admin/users/pick", app.OperatorFinance, H(h.pickUsers)) // 用户选择器
	r.Admin("GET /api/admin/users/{id}", app.OperatorFinance, H(h.getUser))
	r.Admin("POST /api/admin/users/{id}/disable", app.Operator, H(h.disableUser))
	r.Admin("POST /api/admin/users/{id}/enable", app.Operator, H(h.enableUser))
	r.Admin("POST /api/admin/users/{id}/sell-freeze", app.Operator, H(h.sellFreeze))
	r.Admin("POST /api/admin/users/{id}/sell-unfreeze", app.Operator, H(h.sellUnfreeze))
	r.Admin("POST /api/admin/users/{id}/phone", app.SuperOnly, H(h.changeUserPhone)) // 协助更换手机号
	r.Admin("PATCH /api/admin/users/{id}/seller-profile", app.Operator, H(h.patchSellerProfile))
	r.Admin("POST /api/admin/users/{id}/seller-profile/review", app.SuperOnly, H(h.reviewSellerProfile))
	r.Admin("GET /api/admin/seller-profile-changes", app.Operator, H(h.listSellerProfileChanges))

	r.Admin("GET /api/admin/settings", app.SuperOnly, H(h.getSettings))
	r.Admin("PUT /api/admin/settings", app.SuperOnly, H(h.putSettings))
	r.Admin("GET /api/admin/settings/changes", app.SuperOnly, H(h.listSettingChanges))
	r.Admin("GET /api/admin/settings/automation", app.SuperOnly, H(h.getAutomationPanel)) // 自动化开关面板
	r.Admin("POST /api/admin/settings/changes/{id}/review", app.SuperOnly, H(h.reviewSettingChange))
	// 渠道与站点（短信、在线支付、告警机器人、站点信息、护栏、邮件），密钥只写不读
	r.Admin("GET /api/admin/channels", app.SuperOnly, H(h.getChannels))
	r.Admin("PUT /api/admin/channels/{code}", app.SuperOnly, H(h.putChannel))
	r.Admin("POST /api/admin/channels/{code}/test", app.SuperOnly, H(h.testChannel))
	r.Admin("POST /api/admin/channels/{code}/reveal", app.SuperOnly, H(h.revealChannelSecret))
	r.Admin("GET /api/admin/managed-accounts", app.SuperOnly, H(h.listManaged))
	r.Admin("POST /api/admin/managed-accounts", app.SuperOnly, H(h.createManaged))
	r.Admin("POST /api/admin/managed-accounts/{id}/enter", app.SuperOnly, H(h.enterManaged))
	r.Admin("GET /api/admin/credentials", app.SuperOnly, H(h.getCredentials))
	r.Admin("POST /api/admin/credentials", app.SuperOnly, H(h.createCredential))
	r.Admin("PUT /api/admin/credentials/{id}", app.SuperOnly, H(h.updateCredential))
	r.Admin("DELETE /api/admin/credentials/{id}", app.SuperOnly, H(h.deleteCredential))
	r.Admin("POST /api/admin/credentials/{id}/reveal", app.SuperOnly, H(h.revealCredential))
	r.Admin("GET /api/admin/search", app.AnyStaff, H(h.search))                // 顶栏全局搜索（search.go，按角色只查能看的表）
	r.Admin("GET /api/admin/setup-status", app.SuperOnly, H(h.getSetupStatus)) // 上线准备 12 项后端统一判定（setup_status.go）
	r.Admin("GET /api/admin/staff", app.SuperOnly, H(h.listStaff))
	r.Admin("POST /api/admin/staff", app.SuperOnly, H(h.createStaff))
	r.Admin("PATCH /api/admin/staff/{id}", app.SuperOnly, H(h.patchStaff))
	r.Admin("POST /api/admin/staff/{id}/issue-password", app.SuperOnly, H(h.issuePassword))
	r.Admin("GET /api/admin/audit", app.SuperOnly, H(h.listAudit))
	r.Admin("GET /api/admin/audit/chain", app.SuperOnly, H(h.chainStatus))        // 审计哈希链概况与每日根哈希
	r.Admin("GET /api/admin/audit/chain/verify", app.SuperOnly, H(h.chainVerify)) // 区间校验

	// 初始化导入：发起只能在服务器上 `speedtoken import-init`，这里只有查看与超管复核
	r.Admin("GET /api/admin/init-imports", app.OperatorSuper, H(h.listInitImports))
	r.Admin("GET /api/admin/init-imports/{id}", app.OperatorSuper, H(h.getInitImport))
	r.Admin("POST /api/admin/init-imports/{id}/review", app.SuperOnly, H(h.reviewInitImport))
	// 引擎价格表：对比与收录（engine_prices.go）
	r.Admin("GET /api/admin/engine-prices", app.OperatorSuper, H(h.getEnginePrices))
	r.Admin("POST /api/admin/engine-prices/import", app.SuperOnly, H(h.importEnginePrices))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	return append(chainJobs(d), reconcileJobs(d)...) // 审计哈希链；每小时引擎核对
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
// rebuild.buyer：全量重建时重新注册买家的引擎 user 与引擎 Key（engine.ProvisionBuyer，与 account 的 user.create 相同、幂等）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	return map[string]outbox.Handler{KindRebuildBuyer: syncRebuildBuyer(d)}
}

// devSkipTOTP 读 ST_DEV_SKIP_TOTP：只在开发环境生效（联调时跳过两步验证），生产环境一律忽略并告警。
func devSkipTOTP(d *app.Deps) bool {
	if os.Getenv("ST_DEV_SKIP_TOTP") != "1" {
		return false
	}
	if d.Config == nil || !d.Config.IsDev() {
		if d.Log != nil {
			d.Log.Warn("admin: ST_DEV_SKIP_TOTP 在生产环境被忽略，后台登录仍强制两步验证")
		}
		return false
	}
	if d.Log != nil {
		d.Log.Warn("admin: ST_DEV_SKIP_TOTP=1，开发环境后台登录跳过两步验证（禁止用于生产）")
	}
	return true
}
