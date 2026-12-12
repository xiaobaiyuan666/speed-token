package payment

import "speedtoken/server/internal/platform/tsgen"

// TSTypes 是管理端充值与退款的响应 DTO，生成 web/src/api/generated/recharge.ts（server/cmd/tsgen）。
func TSTypes() tsgen.File {
	return tsgen.File{
		Name: "recharge",
		Doc:  "充值与退款：server/internal/payment（module.go、refund_detail.go、handoff.go、service.go）",
		Types: []tsgen.Type{
			tsgen.Of[adminOrderView]("AdminRechargeOrder"),
			tsgen.Of[refundBrief]("RefundBrief"),
			tsgen.Of[handoffView]("RechargeHandoff"),
			tsgen.Of[QueryResult]("ChannelQueryResult"),
			tsgen.Of[returnView]("RechargeReturn"),
			tsgen.Of[refundView]("AdminRechargeRefund"),
			tsgen.Of[refundDetailView]("AdminRechargeRefundDetail"),
			tsgen.Of[refundEvent]("RefundEvent"),
		},
	}
}
