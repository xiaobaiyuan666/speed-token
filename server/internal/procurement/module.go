// Package procurement 是平台自营的集中采购。
//
// 本包负责：
//
//	接口（管理端「平台采购」菜单，单管理员模式下运营提交即发给供应商，复核 / 审批两步只在多人模式下走）：
//	  GET  /api/admin/procurement/candidates           采购工作台（现有卖家的开放挂牌 + 平台数据）
//	  GET  /api/admin/procurement/todo                 审批中心计数
//	  GET、POST /api/admin/purchase-orders             列表（todo=review|approve|payment）、新建草稿
//	  GET、PUT、DELETE /api/admin/purchase-orders/{id} 详情、改草稿、删从未提交的草稿
//	  POST /api/admin/purchase-orders/{id}/submit | review | approve | cancel | terminate | overage | top-ups | payable-settlements
//	  GET  /api/admin/purchase-orders/{id}/ledger      预付台账
//	  POST /api/admin/purchase-orders/{id}/items/{item_id}/sale-price   自营售价调整（发起）
//	  GET  /api/admin/procurement/sale-prices、POST /api/admin/procurement/sale-prices/{id}/review
//	  GET  /api/admin/po-payments（付款台账）、POST /api/admin/po-payments/{id}/register | review | fail | approve-top-up
//	  （review、approve-top-up 与采购单 review | approve、售价 review、扣款 approve、供应商申请 review 只在多人模式下用；
//	  单管理员模式下发起即生效；不再生成待复核的中间状态）
//	卖家中心：GET /api/console/sell/purchase-orders、/{id}；POST /{id}/confirm（签署《平台采购协议》）、/{id}/reject
//	表：purchase_orders、purchase_order_items、po_payments、po_ledger（只追加）、po_sale_price_requests、po_events；
//	  listings.po_item_id 由 asset 写（asset.CreatePOListing），usage_records.po_item_id / po_cost 由 billing 写（入账时调 ItemCostOf、Consume）
//	任务：procurement.monitor（每分钟）、procurement.invariants（每日）
//
// 第二步：质量扣款与追偿（deduction.go、quality.go、recovery.go）、履约保证金（deposit.go）、开放市场收入暂挂联动（recovery.go，
// 复用 settlement hold_flags 的 po_recovery 位）、后付采购对账单与发票（statement.go）、卖家等级联动（grade.go）、参考价折扣定价（validate.go）；
// 表 po_deductions、po_recovery_ledger、po_statements、po_grade_reviews。接口清单见 server/README「平台采购第二步」。
// 第三步：供应商入驻门户（supplier.go：申请、初审 → 复核、供应商档案、生成采购单草稿）与供应商自助上传发票
// （supplier_invoice.go：上传、财务核对视同专票登记、查验调用点 InvoiceVerifier）；表 supplier_applications、supplier_app_events、
// supplier_profiles、po_supplier_invoices。接口清单见 server/README「平台采购第三步」。
// 采购发票查验（invoice_check.go：供应商上传后自动查、财务登记前查、重新查验；渠道 platform/invoicecheck，Deps.InvoiceCheck 装配）；表 invoice_checks。
package procurement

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
	s := New(d)
	h := httpx.Handle

	r.Admin("GET /api/admin/procurement/candidates", app.Operator, h(s.handleCandidates))
	r.Admin("GET /api/admin/procurement/todo", app.OperatorFinance, h(s.handleTodo))
	r.Admin("GET /api/admin/purchase-orders", app.OperatorFinance, h(s.handleList))
	r.Admin("POST /api/admin/purchase-orders", app.Operator, h(s.handleCreate))
	r.Admin("GET /api/admin/purchase-orders/{id}", app.OperatorFinance, h(s.handleGet))
	r.Admin("PUT /api/admin/purchase-orders/{id}", app.Operator, h(s.handleUpdate))
	r.Admin("DELETE /api/admin/purchase-orders/{id}", app.Operator, h(s.handleDelete))
	r.Admin("POST /api/admin/purchase-orders/{id}/submit", app.Operator, h(s.handleSubmit))
	r.Admin("POST /api/admin/purchase-orders/{id}/review", app.Finance, h(s.handleReview))
	r.Admin("POST /api/admin/purchase-orders/{id}/approve", app.SuperOnly, h(s.handleApprove))
	r.Admin("POST /api/admin/purchase-orders/{id}/cancel", app.Operator, h(s.handleCancel))
	r.Admin("POST /api/admin/purchase-orders/{id}/terminate", app.SuperOnly, h(s.handleTerminate))
	r.Admin("POST /api/admin/purchase-orders/{id}/overage", app.Finance, h(s.handleOverage))
	r.Admin("POST /api/admin/purchase-orders/{id}/top-ups", app.Operator, h(s.handleTopUp))
	r.Admin("POST /api/admin/purchase-orders/{id}/payable-settlements", app.Finance, h(s.handlePayableSettle))
	r.Admin("GET /api/admin/purchase-orders/{id}/ledger", app.OperatorFinance, h(s.handleLedger))
	r.Admin("POST /api/admin/purchase-orders/{id}/items/{item_id}/sale-price", app.Operator, h(s.handleSalePriceRequest))
	r.Admin("GET /api/admin/procurement/sale-prices", app.OperatorFinance, h(s.handleSalePrices))
	r.Admin("POST /api/admin/procurement/sale-prices/{id}/review", app.Finance, h(s.handleSalePriceReview))
	r.Admin("GET /api/admin/po-payments", app.OperatorFinance, h(s.handlePayments))
	r.Admin("POST /api/admin/po-payments/{id}/register", app.Finance, h(s.handleRegister))
	r.Admin("POST /api/admin/po-payments/{id}/review", app.Finance, h(s.handlePaymentReview))
	r.Admin("POST /api/admin/po-payments/{id}/fail", app.Finance, h(s.handlePaymentFail))
	r.Admin("POST /api/admin/po-payments/{id}/approve-top-up", app.Finance, h(s.handleTopUpApprove))

	// 第二步：等级复核、质量扣款与追偿、保证金、采购对账单
	r.Admin("POST /api/admin/purchase-orders/{id}/deductions", app.Operator, h(s.handleDeductionCreate))
	r.Admin("POST /api/admin/purchase-orders/{id}/deductions/preview", app.Operator, h(s.handleDeductionPreview))
	// 可用率核算、审批预检、财务确认扣款生效与入驻核对清单。
	r.Admin("GET /api/admin/purchase-orders/{id}/availability", app.OperatorFinance, h(s.handleAvailabilityPreview))
	r.Admin("GET /api/admin/purchase-orders/{id}/availability-checks", app.OperatorFinance, h(s.handleAvailabilityChecks))
	r.Admin("GET /api/admin/purchase-orders/{id}/precheck", app.OperatorFinance, h(s.handlePrecheck))
	r.Admin("GET /api/admin/supplier-applications/{id}/checklist", app.OperatorFinance, h(s.handleAppChecklist))
	r.Admin("GET /api/admin/po-deductions", app.OperatorFinance, h(s.handleDeductionList))
	r.Admin("GET /api/admin/po-deductions/{id}", app.OperatorFinance, h(s.handleDeductionGet))
	r.Admin("POST /api/admin/po-deductions/{id}/review", app.Finance, h(s.handleDeductionReview))
	r.Admin("POST /api/admin/po-deductions/{id}/approve", app.SuperOnly, h(s.handleDeductionApprove))
	r.Admin("POST /api/admin/po-deductions/{id}/decide", app.Finance, h(s.handleDeductionDecide))
	r.Admin("POST /api/admin/po-deductions/{id}/withdraw", app.Operator, h(s.handleDeductionWithdraw))
	r.Admin("POST /api/admin/po-deductions/{id}/offset", app.Finance, h(s.handleDeductionOffset))
	r.Admin("POST /api/admin/po-deductions/{id}/receipts", app.Finance, h(s.handleDeductionReceipt))
	r.Admin("GET /api/admin/procurement/recovery", app.OperatorFinance, h(s.handleRecoverySummary))
	r.Admin("GET /api/admin/po-statements", app.OperatorFinance, h(s.handleStatementList))
	r.Admin("GET /api/admin/po-statements/{id}", app.OperatorFinance, h(s.handleStatementGet))
	r.Admin("POST /api/admin/po-statements/{id}/resolve", app.Finance, h(s.handleStatementResolve))
	r.Admin("POST /api/admin/po-statements/{id}/invoice", app.Finance, h(s.handleStatementInvoice))
	r.Admin("POST /api/admin/po-statements/{id}/pay", app.Finance, h(s.handleStatementPay))

	r.Console("GET /api/console/sell/po-deductions", h(s.handleSellerDeductionList))
	r.Console("GET /api/console/sell/po-deductions/{id}", h(s.handleSellerDeductionGet))
	r.Seller("POST /api/console/sell/po-deductions/{id}/appeal", h(s.handleSellerDeductionAppeal))
	r.Seller("POST /api/console/sell/po-deductions/{id}/accept", h(s.handleSellerDeductionAccept))
	r.Console("GET /api/console/sell/po-recovery", h(s.handleSellerRecovery)) // 逾期款概况
	r.Console("GET /api/console/sell/po-statements", h(s.handleSellerStatementList))
	r.Console("GET /api/console/sell/po-statements/{id}", h(s.handleSellerStatementGet))
	r.Seller("POST /api/console/sell/po-statements/{id}/confirm", h(s.handleSellerStatementConfirm))
	r.Seller("POST /api/console/sell/po-statements/{id}/dispute", h(s.handleSellerStatementDispute))

	// 第三步：供应商入驻门户与供应商自助上传发票
	r.Admin("GET /api/admin/supplier-applications", app.OperatorFinance, h(s.handleAdminAppList))
	r.Admin("GET /api/admin/supplier-applications/{id}", app.OperatorFinance, h(s.handleAdminAppGet))
	r.Admin("POST /api/admin/supplier-applications/{id}/initial", app.Operator, h(s.handleAdminAppInitial))
	r.Admin("POST /api/admin/supplier-applications/{id}/review", app.Finance, h(s.handleAdminAppReview))
	r.Admin("POST /api/admin/supplier-applications/{id}/purchase-order", app.Operator, h(s.handleAdminAppPO))
	r.Admin("GET /api/admin/supplier-profiles", app.OperatorFinance, h(s.handleAdminProfiles))
	r.Admin("GET /api/admin/po-supplier-invoices", app.OperatorFinance, h(s.handleAdminInvoiceList))
	r.Admin("POST /api/admin/po-supplier-invoices/{id}/review", app.Finance, h(s.handleAdminInvoiceReview))
	// 发票查验（重新查验、查验记录）
	r.Admin("POST /api/admin/po-supplier-invoices/{id}/reverify", app.Finance, h(s.handleAdminInvoiceReverify))
	r.Admin("GET /api/admin/po-statements/{id}/invoice-checks", app.OperatorFinance, h(s.handleStatementChecks))
	if d.InvoiceCheck != nil {
		SetInvoiceChecker(d.InvoiceCheck)
	}

	r.Console("GET /api/console/sell/supplier", h(s.handleSupplierHome))
	r.Console("GET /api/console/sell/supplier/listings", h(s.handleSupplierListings))
	r.Seller("POST /api/console/sell/supplier-applications", h(s.handleSupplierAppCreate))
	r.Console("GET /api/console/sell/supplier-applications/{id}", h(s.handleSupplierAppGet))
	r.Seller("PUT /api/console/sell/supplier-applications/{id}", h(s.handleSupplierAppUpdate))
	r.Seller("POST /api/console/sell/supplier-applications/{id}/submit", h(s.handleSupplierAppSubmit))
	r.Seller("POST /api/console/sell/supplier-applications/{id}/withdraw", h(s.handleSupplierAppWithdraw))
	r.Seller("POST /api/console/sell/supplier-applications/{id}/discard", h(s.handleSupplierAppDiscard))
	r.Console("GET /api/console/sell/po-statements/{id}/invoices", h(s.handleSellerInvoiceList))
	r.Seller("POST /api/console/sell/po-statements/{id}/invoices", h(s.handleSellerInvoiceSubmit))
	r.Seller("POST /api/console/sell/po-supplier-invoices/{id}/withdraw", h(s.handleSellerInvoiceWithdraw))
	r.Seller("POST /api/console/sell/po-supplier-invoices/{id}/recheck", h(s.handleSellerInvoiceRecheck))

	r.Console("GET /api/console/sell/purchase-orders", h(s.handleSellerList))
	r.Console("GET /api/console/sell/purchase-orders/{id}", h(s.handleSellerGet))
	r.Seller("POST /api/console/sell/purchase-orders/{id}/confirm", h(s.handleSellerConfirm))
	r.Seller("POST /api/console/sell/purchase-orders/{id}/reject", h(s.handleSellerReject))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(d)
	return []app.Job{
		{Name: "procurement.monitor", Proc: app.ProcWorker, Every: time.Minute,
			Doc: "采购单：确认超时取消、上线验真与上架、独家暂停、供应商可卖出联动、分批预付下一批、余额与穿透告警、到期顺延 / 结清 / 关闭（方案第 4、5、9、12 节）；退还与追偿的付款期限、逾期转追偿与自动抵扣（5.5，D48）；结清后自动建应付结清批次、对账单开票每 3 天提醒、两步流程存量中间状态一次性处理（D84）",
			Run: func(ctx context.Context) error {
				res, err := s.RunMonitor(ctx)
				if res != (MonitorResult{}) {
					s.log().Info("procurement.monitor", "result", res)
				}
				return err
			}},
		{Name: "procurement.availability", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "Z33：上个考核期（北京自然月）结束 2 小时后按平台探活与网关成功率算各采购单可用率，低于合同目标且样本够时起草扣款单并通知供应商进申辩期（D84；大额或 30 天内第 3 次起转财务确认）",
			Run: func(ctx context.Context) error {
				n, err := s.RunAvailability(ctx)
				if n > 0 {
					s.log().Info("procurement.availability", "drafted", n)
				}
				return err
			}},
		{Name: "procurement.renewal", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "Z30：执行中的采购单到期前 po_renewal_lead_days 天按原单起草续采单（只起草不提交，运营核对后提交即发给供应商，D61、D84）",
			Run: func(ctx context.Context) error {
				n, err := s.RunRenewals(ctx)
				if n > 0 {
					s.log().Info("procurement.renewal", "drafted", n)
				}
				return err
			}},
		{Name: "procurement.invariants", Proc: app.ProcWorker, Every: 24 * time.Hour,
			Doc: "采购单不变式每日核对（方案 7.3）：余额公式与台账、采购成本明细、服务费为 0；不平记风控告警",
			Run: func(ctx context.Context) error {
				res, err := s.CheckInvariants(ctx)
				if err == nil {
					s.log().Info("procurement.invariants", "checked", res.Checked, "failed", len(res.Failed))
				}
				return err
			}},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数（本模块不碰引擎；平台采购挂牌的 deployment 由 asset 对齐）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }
