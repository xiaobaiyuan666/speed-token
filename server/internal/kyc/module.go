// Package kyc 是实名认证与卖出能力开通。
//
// 本包负责：
//
//	接口（「账号与实名」「我的卖出」、「实名审核」）：
//	  GET、POST /api/console/account/kyc
//	  POST /api/console/account/kyc/{id}/supplement
//	  GET  /api/console/sell/eligibility           （不受卖出闸门限制）
//	  POST /api/console/sell/agreements/sign       （只要求实名为 PENDING 或 APPROVED，不经卖出闸门）
//	  GET  /api/admin/kyc
//	  GET  /api/admin/kyc/{id}                    （审核抽屉）
//	  POST /api/admin/kyc/{id}/approve、/reject、/request-info
//	  POST /api/callback/kyc/{provider}
//	表：identity_verifications、identity_verification_events（本包迁移新增）、seller_profiles、agreement_signatures（卖家协议）；
//	  维护 users.kyc_type、kyc_verified_at、can_sell（APPROVED 且已签卖家协议时为真；EXPIRED 时置 false 并按 4.1 处理在售挂牌）
//	  kyc_audits（事后抽查，取消后只读历史）；identity_verifications.provider_detail（自动核验的逐项比对）
//	任务：kyc.expire_check（证件过期 → EXPIRED）
//	自动核验：见 auto.go，内置、没有开关，接了核验渠道（kycprovider.Live）就调
//
// 证件号用 crypto 信封加密（用途 id_no，Sealed.Pack 存 id_no_enc），查重与关联比对用 crypto.Hasher；界面和日志只出现脱敏值。
//
// 对其他模块导出：EnsureSellerProfile（注册事务里建空行）、RecomputeCanSell（admin 冻结 / 解冻卖出能力后调用）、
// GetEligibility、ExpireCheck。
package kyc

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
	h := &handlers{d: d}

	r.Console("GET /api/console/account/kyc", httpx.Handle(h.getState))
	r.Console("POST /api/console/account/kyc", httpx.Handle(h.submit))
	r.Console("POST /api/console/account/kyc/{id}/supplement", httpx.Handle(h.supplement))
	// 支付宝刷脸：查状态（刷脸中时顺便查一次支付宝）、取消
	r.Console("GET /api/console/account/kyc/face", httpx.Handle(h.faceStatus))
	r.Console("POST /api/console/account/kyc/face/cancel", httpx.Handle(h.faceCancel))

	r.Console("GET /api/console/sell/eligibility", httpx.Handle(h.eligibility))
	r.Console("POST /api/console/sell/agreements/sign", httpx.Handle(h.signAgreement))

	r.Admin("GET /api/admin/kyc", app.Operator, httpx.Handle(h.adminList))
	r.Admin("GET /api/admin/kyc/{id}", app.Operator, httpx.Handle(h.adminDetail))
	r.Admin("POST /api/admin/kyc/{id}/approve", app.Operator, httpx.Handle(h.adminApprove))
	r.Admin("POST /api/admin/kyc/{id}/reject", app.Operator, httpx.Handle(h.adminReject))
	r.Admin("POST /api/admin/kyc/{id}/request-info", app.Operator, httpx.Handle(h.adminRequestInfo))

	r.Callback("POST /api/callback/kyc/{provider}", httpx.Handle(h.callback))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	return []app.Job{
		{Name: "kyc.expire_check", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "证件过期的实名记录 APPROVED → EXPIRED，can_sell 置 false（A02）；到期前 30、7、1 天站内信提醒（T-S5）",
			Run: func(ctx context.Context) error {
				now := time.Now().UTC()
				if d.Clock != nil {
					now = d.Clock.Now().UTC()
				}
				n, err := ExpireCheck(ctx, d, now)
				if n > 0 && d.Log != nil {
					d.Log.Info("kyc.expire_check", "expired", n)
				}
				if err != nil {
					return err
				}
				m, err := ExpireRemind(ctx, d, now)
				if m > 0 && d.Log != nil {
					d.Log.Info("kyc.expire_check", "reminded", m)
				}
				return err
			}},
		{Name: "kyc.face_poll", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "补查支付宝刷脸中的个人实名：通过 → 自动实名；发起 30 分钟仍未通过 → 记为未完成、可重新提交",
			Run: func(ctx context.Context) error {
				n, err := FacePoll(ctx, d)
				if n > 0 && d.Log != nil {
					d.Log.Info("kyc.face_poll", "finished", n)
				}
				return err
			}},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

type handlers struct{ d *app.Deps }

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}
