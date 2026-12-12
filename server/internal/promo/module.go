// Package promo 是赠金类拉新活动：兑换码与一级邀请奖励。
//
// 两种活动都只发赠送余额，赠送规则不变：只能用于自营挂牌、不可退、不可结算、不可转入其他科目；
// 发放走钱包 gift 科目（type gift，ref_type coupon / referral），不出凭证，消费时由 accounting 记 销售费用—赠送余额消耗。
// 防刷统一用 risk/acctgroup 的赠金拦截（同一关联账户组、疑似关联、同设备、现算弱信号得分 ≥ 60），只决定「不发」，不处罚。
//
//	接口：
//	  POST /api/console/wallet/coupons/redeem      买家兑换（每人每小时失败 10 次后 429）
//	  GET  /api/console/wallet/coupons             我兑换过的码
//	  GET  /api/console/invite                     我的邀请链接、规则与记录
//	  GET  /api/admin/coupon-batches               批次列表（运营、财务、超管）
//	  POST /api/admin/coupon-batches               建批次并生成码（运营、超管；明文码只在响应里出现一次）
//	  GET  /api/admin/coupon-batches/{id}          批次详情：兑换记录、被拦记录
//	  POST /api/admin/coupon-batches/{id}/disable  停用（运营、超管；写理由）
//	  GET  /api/admin/referral-rewards             邀请奖励记录（运营、财务、超管）
//	任务：promo.referral_rewards（每分钟：被邀请人首次实付 10 分钟后判断并发放）
package promo

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// Service 是本包的依赖与业务入口（handlers、任务、测试共用）。
type Service struct {
	DB       *pgxpool.Pool
	Redis    *redis.Client
	Settings *settings.Store
	Clock    clock.Clock
}

// FromApp 从 app.Deps 构造。
func FromApp(d *app.Deps) *Service {
	s := &Service{DB: d.DB, Redis: d.Redis, Settings: d.Settings, Clock: d.Clock}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	return s
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock.Now()
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := FromApp(d)
	r.Console("POST /api/console/wallet/coupons/redeem", httpx.Handle(s.handleRedeem))
	r.Console("GET /api/console/wallet/coupons", httpx.Handle(s.handleMyCoupons))
	r.Console("GET /api/console/invite", httpx.Handle(s.handleInvite))

	r.Admin("GET /api/admin/coupon-batches", app.OperatorFinance, httpx.Handle(s.handleBatches))
	r.Admin("POST /api/admin/coupon-batches", app.Operator, httpx.Handle(s.handleCreateBatch))
	r.Admin("GET /api/admin/coupon-batches/{id}", app.OperatorFinance, httpx.Handle(s.handleBatchDetail))
	r.Admin("POST /api/admin/coupon-batches/{id}/disable", app.Operator, httpx.Handle(s.handleDisableBatch))
	r.Admin("GET /api/admin/referral-rewards", app.OperatorFinance, httpx.Handle(s.handleReferralRewards))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := FromApp(d)
	return []app.Job{
		{Name: "promo.referral_rewards", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "邀请奖励：被邀请人首次实付（单笔到账 ≥ referral_min_recharge）10 分钟后判断关联与上限，双方发赠送余额",
			Run: func(ctx context.Context) error {
				res, err := s.ProcessReferrals(ctx)
				if err == nil && d.Log != nil && (res.Rewarded > 0 || res.Skipped > 0) {
					d.Log.Info("promo.referral_rewards", "rewarded", res.Rewarded, "skipped", res.Skipped)
				}
				return err
			}},
	}
}

// SyncHandlers 本模块没有引擎同步任务（钱包记账自己入队 user.budget）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

func staffID(r *http.Request) int64 {
	if s := auth.StaffSession(r.Context()); s != nil {
		return s.SubjectID
	}
	return 0
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}
