// Package verification 是验真编排与报告、上架后持续抽检。
// 实际发请求的是 probe 进程。
//
// 本包负责：
//
//	接口（「我的卖出」、「上架审核」「模型目录」）：
//	  GET  /api/console/sell/assets/{id}/verification-progress
//	  GET  /api/console/sell/listings/{id}/verifications（不含题目原文）
//	  POST /api/console/sell/listings/{id}/verifications（每 24 小时最多 verify_daily_max 次）
//	  POST /api/console/sell/listings/{id}/self-test（走探针通道，每日 self_test_daily_max 次）
//	  GET、POST /api/admin/verifications
//	  POST /api/admin/verifications/{id}/decide、/rerun
//	  GET、POST /api/admin/baselines
//	  补充（03 未列出）：GET /api/console/sell/listings/{id}/self-tests/{test_id}、GET /api/admin/verifications/{id}、
//	    GET /api/console/sell/verifications（卖家全部挂牌的验真与抽检时间线）
//	表：verification_reports、verification_baselines、verification_questions；
//	  本模块迁移 20261112000601 新建 verification_probe_calls、verification_self_tests、verification_address_checks
//	任务（probe 进程）：verification.run（执行待跑的验真）、verification.sampling（持续抽检）、verification.baseline_fit（基线计数系数拟合）、
//	  verification.fingerprint_daily（官方直连挂牌每日分词指纹抽样）、verification.address_recheck（每日地址复查，直连、不跟随重定向）
//
// 探针通道：验真、抽检、自测全部经引擎验真 deployment（engine.VerifyModelName / VerifyDeploymentID）用内部验真 Key 发出；
// 只有第一步模型发现和每日地址复查由 probe 经上游出站代理直连卖家地址。验真 deployment 的注册与删除由 worker 的同步任务完成。
// 探针费用按挂牌价结给卖家、平台承担（settlement_entries.type = probe），受 probe_daily_budget、verify_token_budget 限制。
package verification

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

var (
	svcMu sync.Mutex
	svcs  = map[*app.Deps]*Service{}
)

// ServiceFor 返回该进程的验真服务（Register 与 Jobs 共用一个实例）。
func ServiceFor(d *app.Deps) *Service {
	svcMu.Lock()
	defer svcMu.Unlock()
	if s, ok := svcs[d]; ok {
		return s
	}
	s := NewService(d)
	svcs[d] = s
	return s
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	a := &API{S: ServiceFor(d)}
	h := httpx.Handle

	r.Console("GET /api/console/sell/assets/{id}/verification-progress", h(a.progress))
	r.Console("GET /api/console/sell/listings/{id}/verifications", h(a.listForSeller))
	r.Console("GET /api/console/sell/verifications", h(a.listAllForSeller)) // 卖家级时间线，可按挂牌、资产、类型、结论筛选
	r.Seller("POST /api/console/sell/listings/{id}/verifications", h(a.sellerRequest))
	r.Seller("POST /api/console/sell/listings/{id}/self-test", h(a.selfTest))
	// 自测超过同步等待时间后轮询结果
	r.Console("GET /api/console/sell/listings/{id}/self-tests/{test_id}", h(a.getSelfTest))

	r.Admin("GET /api/admin/verifications", app.Operator, h(a.adminList))
	r.Admin("POST /api/admin/verifications", app.Operator, h(a.adminTrigger))
	// 审核抽屉的报告详情（含逐项原始数据）
	r.Admin("GET /api/admin/verifications/{id}", app.Operator, h(a.adminGet))
	r.Admin("POST /api/admin/verifications/{id}/decide", app.Operator, h(a.adminDecide))
	r.Admin("POST /api/admin/verifications/{id}/rerun", app.Operator, h(a.adminRerun))
	r.Admin("GET /api/admin/baselines", app.Operator, h(a.baselinesGet))
	r.Admin("POST /api/admin/baselines", app.Operator, h(a.baselinesPost))
}

// Jobs 返回本模块的定时任务（全部在 probe 进程）。
func Jobs(d *app.Deps) []app.Job {
	s := ServiceFor(d)
	return []app.Job{
		{Name: "verification.run", Proc: app.ProcProbe, Every: 5 * time.Second, Doc: "执行待跑的上架验真、重新验真、抽检与卖家自测（5.1 七组检测）",
			Run: func(ctx context.Context) error {
				_, err1 := s.ProcessSelfTests(ctx)
				_, err2 := s.RunQueue(ctx)
				return errors.Join(err1, err2)
			}},
		{Name: "verification.sampling", Proc: app.ProcProbe, Every: time.Minute, Doc: "上架后持续抽检（5.2）与轻量探活，受 probe_daily_budget 限制",
			Run: func(ctx context.Context) error {
				_, err1 := s.ScheduleSampling(ctx)
				_, err2 := s.Liveness(ctx)
				return errors.Join(err1, err2)
			}},
		{Name: "verification.responses_backfill", Proc: app.ProcProbe, Every: 10 * time.Minute, Doc: "在售 OpenAI 协议对话挂牌还没测过原生 Responses API 的补测一次，受 probe_daily_budget 限制",
			Run: func(ctx context.Context) error { _, err := s.ResponsesBackfill(ctx); return err }},
		{Name: "verification.overhead_stats", Proc: app.ProcProbe, Every: time.Hour, Doc: "附加量分布与缓存命中滚动汇总：探活观测合进生效 min / 中位数，买家流量更新缓存命中比例",
			Run: func(ctx context.Context) error { _, err := s.OverheadStats(ctx); return err }},
		{Name: "verification.baseline_fit", Proc: app.ProcProbe, Every: 30 * time.Second, Doc: "验真基线登记或要求重新拟合后，用分词样本拟合平台计数系数",
			Run: func(ctx context.Context) error { _, err := s.FitBaselines(ctx); return err }},
		{Name: "verification.traffic_gap", Proc: app.ProcProbe, Every: time.Hour, Doc: "对比同一时段的买家调用与平台探测，显著偏差时提醒并在预算内复测",
			Run: func(ctx context.Context) error { _, err := s.CheckTrafficGap(ctx); return err }},
		{Name: "verification.fingerprint_daily", Proc: app.ProcProbe, Every: time.Hour, Doc: "官方直连挂牌每日分词指纹抽样（A21）",
			Run: func(ctx context.Context) error { _, err := s.FingerprintDaily(ctx); return err }},
		{Name: "verification.auto_retest", Proc: app.ProcProbe, Every: time.Minute, Doc: "系统暂停（连不上、地址异常、长期无调用、低成功率）后按退避节奏自动重测，通过即恢复；暂停第 23、28 天提醒（D55 Z02）",
			Run: func(ctx context.Context) error { _, err := s.RunAutoRetest(ctx); return err }},
		{Name: "verification.address_recheck", Proc: app.ProcProbe, Every: time.Hour, Doc: "每日地址复查：直连、不跟随重定向，3xx 判失败并暂停（A20）",
			Run: func(ctx context.Context) error { _, err := s.AddressRecheck(ctx); return err }},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
// 验真 deployment（__verify__/{listing_id}，object_id = v_lst_…，版本 = 报告 ID）的注册与删除复用 deployment.upsert / deployment.delete，
// payload 里带 verify=true，由 asset 的处理函数执行；本模块只入队（OutboxChannel）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
