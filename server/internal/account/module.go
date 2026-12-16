// Package account 是用户注册登录与账号资料。
//
// 本包负责：
//
//	接口（「账号与实名」、「公告与协议」）：
//	  POST /api/auth/code、/register、/login、/refresh、/logout、/password/reset
//	  GET  /api/agreements/current
//	  GET  /api/agreements/{id}/content            （底座未登记：协议正文，content_url 指向这里）
//	  GET、PATCH /api/console/account
//	  GET  /api/console/me                         （底座未登记：/api/console/account 的别名，前端会话探测用）
//	  GET、PUT   /api/console/account/invoice-profile
//	  GET        /api/console/account/invoice-profile/kyc-default（按生效实名带出抬头、税号）
//	  GET、POST  /api/admin/agreements
//	表：users、agreements、agreement_signatures（用户协议）、identity_signals（登录 IP、设备）、
//	  invoice_profiles（底座补充）；注册时同一事务里建 seller_profiles（kyc.EnsureSellerProfile）与 wallets 空行
//	引擎同步：user.create（注册时入队，engine.ProvisionBuyer：/user/new 带 max_budget 0 + 引擎 Key）
//	任务：无
//
// 会话、验证码、密码哈希用 platform/auth。开发环境可用 ST_DEV_SMS_CODE 指定固定验证码。
//
// 对其他模块导出：Sign（写协议签署）、CurrentAgreements、RecordSignal（identity_signals 采集）、
// SetStatus / DestroySessions（admin 禁用、启用账号）、ValidPassword、ValidNickname。
package account

import (
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d}
	installUserGuard(d)

	// 6.1 公开
	r.Public("POST /api/auth/code", httpx.Handle(h.sendCode))
	r.Public("GET /api/auth/sms-status", httpx.Handle(h.smsStatus)) // 短信没接时注册 / 登录页提前提示
	r.Public("POST /api/auth/register", httpx.Handle(h.register))
	r.Public("POST /api/auth/login", httpx.Handle(h.login))
	r.Public("POST /api/auth/handoff", httpx.Handle(h.handoff)) // 平台托管账号：管理端签发的一次性交接码换会话
	r.Public("POST /api/auth/refresh", httpx.Handle(h.refresh))
	r.Public("POST /api/auth/logout", httpx.Handle(h.logout))
	r.Public("POST /api/auth/password/reset", httpx.Handle(h.resetPassword))
	r.Public("GET /api/agreements/current", httpx.Handle(h.currentAgreements))
	r.Public("GET /api/auth/trial-credit", httpx.Handle(h.trialCreditInfo)) // 注册页「新用户送 ¥x 体验额度」
	r.Public("GET /api/agreements/{id}/content", httpx.Handle(h.agreementContent))
	r.Public("GET /api/agreements/operator", httpx.Handle(h.operatorInfo)) // 运营主体公示

	// 6.2 账号与实名
	r.Console("GET /api/console/account", httpx.Handle(h.getAccount))
	r.Console("GET /api/console/me", httpx.Handle(h.getAccount))
	r.Console("PATCH /api/console/account", httpx.Handle(h.patchAccount))
	r.Console("POST /api/console/account/verification-code", httpx.Handle(h.sendOperationCode))
	r.Console("POST /api/console/account/phone/code", httpx.Handle(h.sendPhoneChangeCode)) // 更换手机号
	r.Console("POST /api/console/account/phone", httpx.Handle(h.changePhone))
	r.Console("GET /api/console/account/invoice-profile", httpx.Handle(h.getInvoice))
	r.Console("PUT /api/console/account/invoice-profile", httpx.Handle(h.putInvoice))
	r.Console("GET /api/console/account/invoice-profile/kyc-default", httpx.Handle(h.invoiceKYCDefault))
	r.Console("POST /api/console/account/sensitive-consents", httpx.Handle(h.createSensitiveConsent)) // 敏感个人信息单独同意

	// 6.3 用户管理「公告与协议」
	r.Admin("GET /api/admin/agreements", app.OperatorSuper, httpx.Handle(h.adminListAgreements))
	r.Admin("POST /api/admin/agreements", app.OperatorSuper, httpx.Handle(h.adminCreateAgreement))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	return map[string]outbox.Handler{
		outbox.KindUserCreate: userCreate(d),
	}
}

type handlers struct{ d *app.Deps }

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}
