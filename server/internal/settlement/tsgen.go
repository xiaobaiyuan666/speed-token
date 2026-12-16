package settlement

import "speedtoken/server/internal/platform/tsgen"

// TSTypes 是管理端结算（结算申请、对账单、结算明细、收款账户、出单预览）的响应 DTO，
// 生成 web/src/api/generated/settlement.ts（server/cmd/tsgen）。
func TSTypes() tsgen.File {
	return tsgen.File{
		Name: "settlement",
		Doc:  "结算：server/internal/settlement（requests.go、dto.go、approvals.go、deemed.go、payout.go、generate_preview.go、invoice_verify.go）",
		Types: []tsgen.Type{
			tsgen.Of[SettlementRequest]("AdminSettlementRequest"),
			tsgen.Of[RequestStatement]("RequestStatement"),
			tsgen.Of[RequestInvoice]("RequestInvoice"),
			tsgen.Of[InvoiceCheckDTO]("InvoiceCheckRecord"),
			tsgen.Of[RiskChecks]("RiskChecks"),
			tsgen.Of[StatementDTO]("AdminStatement"),
			tsgen.Of[StatementListingRow]("StatementListingRow"),
			tsgen.Of[ProgressStep]("ProgressStep"),
			tsgen.Of[LateDispute]("StatementLateDispute"),
			tsgen.Of[ConcentrationReview]("ConcentrationReview"),
			tsgen.Of[EntryDTO]("SettlementEntry"),
			tsgen.Of[EntryAction]("EntryAction"),
			tsgen.Of[PayoutAccount]("AdminPayoutAccount"),
			tsgen.Of[PayoutHistoryItem]("PayoutHistoryItem"),
			tsgen.Of[GeneratePreview]("GeneratePreview"),
			tsgen.Of[PreviewSeller]("GeneratePreviewSeller"),
		},
	}
}
