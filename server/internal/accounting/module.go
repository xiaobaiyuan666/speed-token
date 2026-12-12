// Package accounting 是平台会计分录：按北京自然日从现有业务台账（钱包流水、卖家科目流水、结算明细、
// 平台采购的预付台账与追偿台账、坏账、采购专票）派生借贷平衡的日汇总凭证，提供查询、通用凭证 CSV 导出（金蝶 / 用友列头）、
// 月度试算平衡表和每日不变式第 14 项。只读台账，不改任何入账热路径；凭证是派生数据，按天先删后算、可重建。
//
//	接口（管理端「会计分录」，财务、超管）：
//	  GET  /api/admin/accounting/status            概况：最早有台账的日子、最近生成的日子、最近一次核对
//	  GET  /api/admin/accounting/days               每天的生成记录与核对结果
//	  GET  /api/admin/accounting/subjects           科目表；PUT /api/admin/accounting/subjects/{role} 改代码、名称
//	  GET  /api/admin/accounting/vouchers           按期间、业务类型、科目查凭证（含分录）
//	  GET  /api/admin/accounting/export             导出通用凭证 CSV（format = generic | kingdee | yonyou；只导出已按全天生成、凭证号不再变的日子）
//	  GET  /api/admin/accounting/export/check       导出前预检：能导出几张、跳过哪些日子及原因
//	  GET  /api/admin/accounting/trial-balance      月度试算平衡表（format=csv 导出）
//	  POST /api/admin/accounting/rebuild            重新生成一段日期（最多 92 天，可含今天）
//	  POST /api/admin/accounting/check              立即核对
//	  GET  /api/admin/accounting/month-status       本月状态：生成到哪天、核对结果、上月导出包
//	  GET  /api/admin/accounting/month-package      下载月度导出包 zip（凭证 CSV + 试算平衡表），记「已导出」
//	表：acct_subjects、acct_days、acct_vouchers、acct_voucher_lines
//	任务：accounting.journal（每 10 分钟补生成结束满 30 分钟的日子并核对）、accounting.invariants（每日核对，不平记风控 acct_invariant）
package accounting

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(d)
	h := httpx.Handle
	r.Admin("GET /api/admin/accounting/status", app.Finance, h(s.handleStatus))
	r.Admin("GET /api/admin/accounting/days", app.Finance, h(s.handleDays))
	r.Admin("GET /api/admin/accounting/subjects", app.Finance, h(s.handleSubjects))
	r.Admin("PUT /api/admin/accounting/subjects/{role}", app.Finance, h(s.handleSubjectUpdate))
	r.Admin("GET /api/admin/accounting/vouchers", app.Finance, h(s.handleVouchers))
	r.Admin("GET /api/admin/accounting/export", app.Finance, h(s.handleExport))
	r.Admin("GET /api/admin/accounting/export/check", app.Finance, h(s.handleExportCheck))
	r.Admin("GET /api/admin/accounting/trial-balance", app.Finance, h(s.handleTrialBalance))
	r.Admin("POST /api/admin/accounting/rebuild", app.Finance, h(s.handleRebuild))
	r.Admin("POST /api/admin/accounting/check", app.Finance, h(s.handleCheck))
	// 本月状态、月度导出包
	r.Admin("GET /api/admin/accounting/month-status", app.Finance, h(s.handleMonthStatus))
	r.Admin("GET /api/admin/accounting/month-package", app.Finance, h(s.handleMonthPackage))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(d)
	return []app.Job{
		{Name: "accounting.journal", Proc: app.ProcWorker, Every: 10 * time.Minute,
			Doc: "会计分录：按北京自然日补生成结束满 30 分钟的日子（每轮最多 31 天，从最早有台账的那天起），生成后核对",
			Run: func(ctx context.Context) error {
				n, err := s.RunJournal(ctx)
				if n > 0 {
					s.log().Info("accounting.journal", "days", n)
				}
				return err
			}},
		{Name: "accounting.month_package", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "Z36：每月 1 日起上月凭证全部按全天生成且核对平衡后备好导出包（试算平衡 + 凭证 CSV），通知财务下载；导出后有改动的核对平衡后自动重备；不锁月（D57，D84 内置）",
			Run: func(ctx context.Context) error {
				ok, err := s.RunMonthPackage(ctx)
				if ok {
					s.log().Info("accounting.month_package", "ready", true)
				}
				return err
			}},
		{Name: "accounting.invariants", Proc: app.ProcWorker, Every: 24 * time.Hour,
			Doc: "每日不变式第 14 项：凭证借贷平衡、往来科目余额与台账一致、过渡科目为 0、生成日期连续；不平记风控 acct_invariant",
			Run: func(ctx context.Context) error {
				res, err := s.CheckLatest(ctx)
				if res != nil {
					s.log().Info("accounting.invariants", "day", res.Day, "ok", res.OK)
				}
				return err
			}},
	}
}

// SyncHandlers 本模块没有引擎同步任务。
func SyncHandlers(*app.Deps) map[string]outbox.Handler { return nil }
