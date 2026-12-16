// Package settlement 是结算明细汇总、观察期届满转可用、月度对账单、结算申请、收款账户、卖出收入台账
//
// 本包负责：
//
//	接口（「我的卖出」、「结算申请审核」「模型目录」「用户管理」）：
//	  GET  /api/console/sell/ledger（读 seller_ledgers，可按科目筛选；另返回各科目余额与随时转上限）
//	  GET  /api/console/sell/statements、/api/console/sell/statements/{id}（?include=entries 带逐笔明细，不含买家身份）
//	  GET  /api/console/sell/statements/{id}/entries.csv（逐笔明细 CSV）、/api/console/sell/income/daily（日 × 挂牌汇总）
//	  POST /api/console/sell/statements/{id}/confirm、/dispute、/late-dispute（视为确认后 5 个工作日内提异议）
//	  GET、POST /api/console/sell/payout-accounts
//	  POST  /api/console/sell/payout-accounts/{id}/verify（只是提交人工核验）
//	  PATCH /api/console/sell/payout-accounts/{id}；DELETE /api/console/sell/payout-accounts/{id}（软停用；有进行中的结算申请返回 409）
//	  GET、POST /api/console/sell/settlement-requests（个人卖家在 individual_settlement_enabled=false 时 403 individual_settlement_disabled）
//	  POST /api/console/sell/settlement-requests/{id}/invoice（file_keys 1–3 个）、/cancel；GET …/{id}/voucher（打款回单下载）
//	  GET  /api/console/sell/platform-invoice-info（平台开票信息，系统设置 platform_invoice_info；未配置为 null）
//	  GET  /api/admin/settlement-requests；POST /{id}/approve、/reject、/mark-paid、/mark-failed、/retry、/return-invoice
//	  GET  /api/admin/payout-accounts；POST /api/admin/payout-accounts/{id}/verify
//	  GET  /api/admin/settlement-entries；POST /{id}/hold、/release-hold（请求体带 flag）、/void（生成全额冲正 finance_void）
//	  POST /api/admin/statements/generate；GET /api/admin/statements、/api/admin/statements/{id}
//	  GET  /api/admin/statements/generate-preview（只读预览）、/api/admin/statements/{id}/entries.csv
//	  POST /api/admin/statements/{id}/lock、/resolve-dispute、/regenerate、/concentration-review、/late-dispute/resolve
//	  GET、POST /api/admin/fee-rebates（财务发起、超管复核；GET 列表）
//	  POST /api/admin/users/{id}/deposit（保证金登记）
//	  认定程序（cases.go）：GET /api/admin/cases、/{id}；POST /api/admin/cases；PUT /{id}/evidence；
//	    POST /{id}/disclose、/cancel、/retest、/conclude（运营）、/review（超管）；
//	    GET /api/console/sell/cases、/{id}、/{id}/files/{fid}；POST /api/console/sell/cases/{id}/appeal
//	表：settlement_entries（billing 写 deal/probe，本包写其余类型与状态）、statements、settlement_requests、
//	  seller_invoices、seller_ledgers（只追加）、seller_balances、platform_accounts、platform_ledgers（只追加）、fee_rebates、
//	  payout_accounts、concentration_whitelist；本组迁移新增 settlement_reversal_splits、settlement_entry_actions、statement_concentration_reviews；
//	  认定程序 seller_cases、seller_case_holds、seller_case_reviews（20261119200001_seller_cases.sql）
//	任务：settlement.release（观察期届满 booked/reconciled → released）、settlement.post（结算明细按批次汇总过账到 seller_ledgers、
//	  seller_balances；平台科目按分钟过账）、settlement.statements（每月 statement_day 出上一自然月对账单；待确认提醒；待开票超期取消）、
//	  settlement.invariants（每日：平台科目借贷平衡、卖出收入台账 = 明细之和）、settlement.overdraft（每分钟：补足欠款解除 overdraft 暂挂）、
//	  settlement.debt_writeoff（每小时：超支满 debt_writeoff_days 的指定挂牌明细不结算、智能路由欠款核销坏账，见 overdraft.go）
//
// 「财务发起、超管复核」的接口（hold、release-hold、void、concentration-review、fee-rebates）：请求体不带 decision 为财务发起（202），
// 带 decision（approve / reject）为超管复核当前待复核的那一条（见 approvals.go）。
//
// 对账单应结金额向下取到分、尾差滚入下期：money.FloorToFen；为负记 0、差额记 debt。
package settlement

import (
	"context"
	"net/http"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/wallet"
)

func init() {
	// wallet 的收入转余额、卖家侧调账改用本包的台账实现（wallet/income.go 的 IncomeLedger）
	wallet.UseIncomeLedger(Ledger{})
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(d)
	h := httpx.Handle

	r.Console("GET /api/console/sell/ledger", h(s.handleLedger))
	r.Console("GET /api/console/sell/statements", h(s.handleSellerStatements))
	r.Console("GET /api/console/sell/statements/{id}", h(s.handleSellerStatement))
	r.Console("GET /api/console/sell/statements/{id}/entries.csv", h(s.handleSellerStatementCSV)) // 对账单明细导出：逐笔明细 CSV（UTF-8 BOM）
	r.Console("GET /api/console/sell/income/daily", h(s.handleIncomeDaily))                       // 日 × 挂牌汇总带状态与对账单
	r.Console("GET /api/console/sell/income/entries", h(s.handleIncomeEntries))                   // 按归属日和挂牌，或按对账单查分录
	r.Console("GET /api/console/sell/income/trace/{id}", h(s.handleIncomeTrace))
	r.Seller("POST /api/console/sell/statements/{id}/confirm", h(s.handleConfirm))
	r.Seller("POST /api/console/sell/statements/{id}/dispute", h(s.handleSellerDispute))
	r.Seller("POST /api/console/sell/statements/{id}/late-dispute", h(s.handleSellerLateDispute)) // 视为确认后 5 个工作日内提异议

	r.Console("GET /api/console/sell/payout-accounts", h(s.handleListPayout))
	r.Console("GET /api/console/sell/payout-accounts/{id}/history", h(s.handleSellerPayoutHistory))
	r.Console("GET /api/console/sell/payout-accounts/expected-holder", h(s.handleExpectedHolder)) // 户名预检
	r.Seller("POST /api/console/sell/payout-accounts", h(s.handleCreatePayout))
	r.Seller("POST /api/console/sell/payout-accounts/{id}/verify", h(s.handleVerifyPayout))
	r.Seller("PATCH /api/console/sell/payout-accounts/{id}", h(s.handleUpdatePayout))
	r.Seller("DELETE /api/console/sell/payout-accounts/{id}", h(s.handleDeletePayout))

	r.Console("GET /api/console/sell/settlement-requests", h(s.handleSellerRequests))
	r.Console("GET /api/console/sell/settlement-requests/{id}/voucher", h(s.handleSellerVoucher)) // 打款回单（财务上传的文件）
	r.Console("GET /api/console/sell/platform-invoice-info", h(s.handlePlatformInvoiceInfo))
	r.Console("GET /api/console/sell/settle-precheck", h(s.handleSettlePrecheck)) // 「申请结算」置灰原因、逾期欠款横幅
	r.Seller("POST /api/console/sell/settlement-requests", h(s.handleCreateRequest))
	r.Seller("POST /api/console/sell/settlement-requests/{id}/invoice", h(s.handleInvoice))
	r.Seller("POST /api/console/sell/settlement-requests/{id}/cancel", h(s.handleCancelRequest))
	r.Seller("POST /api/console/sell/settlement-requests/{id}/invoice-recheck", h(s.handleInvoiceRecheck)) // 对系统自动退回申请人工查验
	r.Console("GET /api/console/sell/settle-prefs", h(s.handleGetPrefs))                                   // 锁定后偏好
	r.Seller("PUT /api/console/sell/settle-prefs", h(s.handlePutPrefs))

	r.Admin("GET /api/admin/settlement-requests", app.Finance, h(s.handleAdminRequests))
	for _, act := range []string{"approve", "reject", "mark-paid", "mark-failed", "retry", "return-invoice"} {
		r.Admin("POST /api/admin/settlement-requests/{id}/"+act, app.Finance, s.handleAdminRequestAction(act)) // 大额由服务端要求第二名财务或超管复核
	}
	r.Admin("POST /api/admin/settlement-requests/{id}/reverify", app.Finance, h(s.handleAdminReverify)) // 重新查验发票
	r.Admin("GET /api/admin/payout-accounts", app.Finance, h(s.handleAdminPayouts))
	r.Admin("GET /api/admin/payout-accounts/{id}/history", app.Finance, h(s.handleAdminPayoutHistory))
	r.Admin("POST /api/admin/payout-accounts/{id}/verify", app.Finance, h(s.handleAdminVerifyPayout))

	r.Admin("GET /api/admin/settlement-entries", app.Finance, h(s.handleAdminEntries))
	r.Admin("POST /api/admin/settlement-entries/{id}/hold", app.Finance, s.handleEntryAction(ActionHold))
	r.Admin("POST /api/admin/settlement-entries/{id}/release-hold", app.Finance, s.handleEntryAction(ActionReleaseHold))
	r.Admin("POST /api/admin/settlement-entries/{id}/void", app.Finance, s.handleEntryAction(ActionVoid))

	r.Admin("POST /api/admin/statements/generate", app.Finance, h(s.handleGenerate))
	r.Admin("GET /api/admin/statements/generate-preview", app.Finance, h(s.handleGeneratePreview))   // 只读预览（同一套选单，事务回滚）
	r.Admin("GET /api/admin/statements/{id}/entries.csv", app.Finance, h(s.handleAdminStatementCSV)) // 对账单明细导出
	r.Admin("GET /api/admin/statements", app.Finance, h(s.handleAdminStatements))
	r.Admin("GET /api/admin/statements/{id}", app.Finance, h(s.handleAdminStatement))   // 单条（含按挂牌子表；?include=entries 带明细）
	r.Admin("POST /api/admin/statements/batch-lock", app.Finance, h(s.handleBatchLock)) // 批量检查并锁定
	r.Admin("POST /api/admin/statements/{id}/late-dispute/resolve", app.Finance, h(s.handleResolveLateDispute))
	for _, act := range []string{"lock", "resolve-dispute", "regenerate", "concentration-review"} {
		r.Admin("POST /api/admin/statements/{id}/"+act, app.Finance, s.handleStatementAction(act))
	}

	r.Admin("GET /api/admin/fee-rebates", app.Finance, h(s.handleListRebates)) // ?status=pending|approved|rejected、seller_id、period
	r.Admin("POST /api/admin/fee-rebates", app.Finance, h(s.handleFeeRebate))
	r.Admin("POST /api/admin/users/{id}/deposit", app.Finance, h(s.handleDeposit))

	// 认定程序：运营立案、取证、披露、撤销、复测、出结论；超管复核（服务端再校验不能是出结论的人）
	r.Admin("GET /api/admin/cases", app.OperatorSuper, h(s.handleAdminCases))
	r.Admin("GET /api/admin/cases/{id}", app.OperatorSuper, h(s.handleAdminCase))
	r.Admin("POST /api/admin/cases", app.Operator, h(s.handleOpenCase))
	r.Admin("PUT /api/admin/cases/{id}/evidence", app.Operator, h(s.handleCaseEvidence))
	for _, act := range []string{"disclose", "cancel", "retest", "conclude"} {
		r.Admin("POST /api/admin/cases/{id}/"+act, app.Operator, s.handleCaseAction(act))
	}
	r.Admin("POST /api/admin/cases/{id}/review", app.SuperOnly, s.handleCaseAction("review"))
	r.Console("GET /api/console/sell/cases", h(s.handleSellerCases))
	r.Console("GET /api/console/sell/cases/{id}", h(s.handleSellerCase))
	r.Console("GET /api/console/sell/cases/{id}/files/{fid}", h(s.handleSellerCaseFile))
	// 卖出能力被冻结的卖家也要能申诉（被冻结的往往正是被认定的卖家）；只能申诉自己的程序，AppealCase 校验归属（审查修正）
	r.Console("POST /api/console/sell/cases/{id}/appeal", h(s.handleSellerAppeal))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(d)
	return []app.Job{
		{Name: "settlement.release", Proc: app.ProcWorker, Every: time.Minute, Doc: "观察期届满且无暂挂的明细 → released（10.2）",
			Run: func(ctx context.Context) error {
				for {
					n, err := s.ReleaseDue(ctx, 0)
					if err != nil || n == 0 {
						return err
					}
				}
			}},
		{Name: "settlement.post", Proc: app.ProcWorker, Every: time.Minute, Doc: "结算明细按批次过账到 seller_ledgers、seller_balances；平台科目按分钟过账",
			Run: func(ctx context.Context) error {
				for {
					n, err := s.PostPending(ctx, 0)
					if err != nil {
						return err
					}
					if n == 0 {
						break
					}
				}
				return s.PostPlatformAccounts(ctx)
			}},
		{Name: "settlement.overdraft", Proc: app.ProcWorker, Every: time.Minute, Doc: "买家补足欠款后解除 overdraft 暂挂",
			Run: func(ctx context.Context) error { _, err := s.RunOverdraftRelease(ctx); return err }},
		{Name: "settlement.debt_writeoff", Proc: app.ProcWorker, Every: time.Hour, Doc: "超支满 debt_writeoff_days：指定挂牌明细不结算、智能路由欠款核销坏账",
			Run: func(ctx context.Context) error { _, err := s.RunDebtWriteoff(ctx); return err }},
		{Name: "settlement.statements", Proc: app.ProcWorker, Every: time.Hour, Doc: "每月 statement_day 在日对账与观察期任务之后出上月对账单（10.3）；待确认提醒；待开票第 7、20、27 天提醒（T-S4）；待开票超期取消并通知可重新申请",
			Run: func(ctx context.Context) error {
				if err := s.RunStatementsJob(ctx); err != nil {
					return err
				}
				if err := s.SendInvoiceReminders(ctx); err != nil {
					return err
				}
				_, err := s.ExpireInvoicePending(ctx)
				return err
			}},
		{Name: "settlement.auto_lock", Proc: app.ProcWorker, Every: time.Minute, Doc: "卖家已确认的对账单跑锁定前检查，全部通过由系统锁定；被拦的每小时重试，关联交易、暂挂、集中度未复核的进财务待办（D51 Z10，D84 内置）",
			Run: func(ctx context.Context) error { _, err := s.RunAutoLock(ctx); return err }},
		{Name: "settlement.after_lock", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "D56 Z11：卖家选了「锁定后自动转入余额 / 自动申请结算」的对账单锁定后由系统代提交（前置校验照旧；D84 内置）",
			Run: func(ctx context.Context) error { _, err := s.RunAfterLock(ctx); return err }},
		{Name: "settlement.auto_review", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "D56 Z13：发票查验一致的结算申请系统初审到待付款（D84 内置）；初审后新出现风险的退回人工；付款失败、卖家更正账户后自动重试；单管理员模式下存量待复核收口",
			Run: func(ctx context.Context) error {
				if _, err := s.RunAutoReview(ctx); err != nil {
					return err
				}
				if _, err := s.RunFailedRetry(ctx); err != nil {
					return err
				}
				_, err := s.RunOneStepBacklog(ctx)
				return err
			}},
		{Name: "settlement.deemed_confirm", Proc: app.ProcWorker, Every: 10 * time.Minute,
			Doc: "D59 Z09：出单后第 7 天仍未确认也未提异议的对账单按《卖家服务协议》视为确认（D84 内置；需协议版本生效且卖家已签该版或之后的版本）",
			Run: func(ctx context.Context) error { _, err := s.RunDeemedConfirm(ctx); return err }},
		{Name: "settlement.invariants", Proc: app.ProcWorker, Every: 24 * time.Hour, Doc: "平台科目借贷平衡、卖出收入台账 = 明细之和（5.1）",
			Run: s.RunInvariants},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数（本模块不碰引擎）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
