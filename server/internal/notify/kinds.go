package notify

import (
	"encoding/json"
	"fmt"
	"sort"
)

// Kind 是站内信的事件类型（messages.kind，附 A），JSON 编码为英文码。
// 值一经使用不能改；新增事件在这里加一行（码、分类、标签）。
type Kind int16

// Category 是消息中心的筛选分类（买入 / 卖出 / 资金 / 系统）。
type Category string

const (
	CatBuy    Category = "buy"
	CatSell   Category = "sell"
	CatFunds  Category = "funds"
	CatSystem Category = "system"
)

// Side 标识站内信所属工作台，包括买入、卖出、系统。
// 买入、卖出、系统三个分类原样对应；资金类按关联单据拆开：充值、退款、余额预警、欠款归买入，
// 对账单、结算、收入转入、结算明细暂挂归卖出。卖家中心的消息铃铛只计 sell。
type Side string

const (
	SideBuy    Side = "buy"
	SideSell   Side = "sell"
	SideSystem Side = "system"
)

// Sides 是全部工作台口径（固定顺序）。
var Sides = []Side{SideBuy, SideSell, SideSystem}

// 附 A 的事件。接收方都是前台用户；后台告警（审核超时、对账差异等）不走站内信。
const (
	// 账号与实名
	KindKYCApproved Kind = 1  // 实名审核通过
	KindKYCRejected Kind = 2  // 实名审核驳回
	KindKYCNeedMore Kind = 3  // 实名要求补充资料
	KindKYCExpired  Kind = 4  // 实名已失效（信息变更或证件过期）
	KindKYCExpiring Kind = 10 // 实名证件即将到期（到期前 30、7、1 天）
	KindSellOpened  Kind = 5  // 卖出能力开通
	KindSellFrozen  Kind = 6  // 卖出能力冻结
	KindSellThawed  Kind = 7  // 卖出能力解冻
	KindAccountOff  Kind = 8  // 账号被禁用（禁用后用户登录不了，留作记录）
	KindAccountOn   Kind = 9  // 账号恢复

	// 卖出侧：验真、审核、巡检
	KindVerifyDone     Kind = 20 // 验真完成（通过、失败）
	KindReviewApproved Kind = 21 // 上架审核通过
	KindReviewRejected Kind = 22 // 上架审核驳回
	KindReviewNeedMore Kind = 23 // 上架审核要求补充
	KindListingDemoted Kind = 24 // 降权、进兜底层
	KindListingPaused  Kind = 25 // 自动暂停（含原因）
	KindListingDelist  Kind = 26 // 自动下架
	KindMeterSummary   Kind = 27 // 计量交叉校验命中每日汇总
	KindPriceEffective Kind = 28 // 改价生效
	KindKeyRotation    Kind = 29 // 上游 Key 轮换结果
	KindPriceAboveCap  Kind = 30 // 挂牌价高于新限价

	// 卖出侧：对账单与结算
	KindStatementReady      Kind = 40 // 对账单生成
	KindStatementRemind     Kind = 41 // 待确认提醒（第 3、7 天）
	KindStatementAnswered   Kind = 42 // 异议答复
	KindStatementLocked     Kind = 43 // 对账单已锁定
	KindSettleRejected      Kind = 44 // 结算申请驳回
	KindPayoutDone          Kind = 45 // 付款完成
	KindPayoutFailed        Kind = 46 // 付款失败
	KindIncomeTransferred   Kind = 47 // 收入转入余额到账
	KindIncomeManual        Kind = 48 // 收入转入转人工复核
	KindEntryHeld           Kind = 49 // 明细被暂挂
	KindEntryHoldResult     Kind = 50 // 暂挂复核结论
	KindDisputeToReply      Kind = 51 // 争议待回应（卖方）
	KindDisputeSellerEnd    Kind = 52 // 争议裁决结果（卖方）
	KindPOToConfirm         Kind = 53 // 平台采购单待确认（供应商）
	KindPOPayment           Kind = 54 // 平台采购单预付到账、退款到账登记（供应商）
	KindPOStatus            Kind = 55 // 平台采购单上线、用完、到期顺延、结清、终止、取消（供应商）
	KindPODeduction         Kind = 56 // 平台采购质量扣款通知、裁定、生效（供应商）
	KindPOStatement         Kind = 57 // 平台采购对账单待确认、付款（供应商）
	KindTrustAppeal         Kind = 58 // 可信报告与等级申诉受理、出结论（卖方）
	KindGradeOverride       Kind = 59 // 卖家等级人工调整生效、结束（卖方）
	KindSupplierApp         Kind = 31 // 平台供应商入驻 / 资料变更申请退回、驳回、通过（卖方）
	KindPOInvoice           Kind = 32 // 供应商上传的采购发票确认、驳回（卖方）
	KindSettleInvoiceRemind Kind = 33 // 结算申请待上传发票提醒（第 7、20、27 天）
	KindSettleAutoCanceled  Kind = 34 // 结算申请超过开票期限自动取消（可重新申请）
	KindCaseDisclosed       Kind = 35 // 认定程序证据包已披露、可申诉（卖方）
	KindCaseConcluded       Kind = 36 // 认定程序结案结论（卖方）
	// 上游平台成本同步（只发站内信）
	KindUpstreamCost    Kind = 37 // 上游成本变动（含已按上游成本自动调价、待卖家确认、实测扣费与公布倍率不一致、同步状态异常）
	KindUpstreamBalance Kind = 38 // 上游余额不足（余额低于提醒线、预计可用时长不足 24 小时、分组 Key 额度低于 10%）
	KindUpstreamLoss    Kind = 39 // 上游成本高于净收入（亏损提醒、按限价售卖会亏损、亏损暂停）

	// 买入侧
	KindRechargePaid     Kind = 60 // 充值到账
	KindRefundProgress   Kind = 61 // 退款进度
	KindRefundDone       Kind = 62 // 退款完成
	KindBalanceAlert     Kind = 63 // 余额预警
	KindDebtBlocked      Kind = 64 // 欠款并已拦截
	KindBalanceAlertAuto Kind = 70 // 首次充值到账时系统自动开启余额预警（可改可关）
	KindKeySpike         Kind = 65 // Key 用量突增
	KindKeyDisabled      Kind = 66 // Key 被平台禁用
	KindKeyQuotaLow      Kind = 67 // Key 额度将用尽
	KindDisputeAccepted  Kind = 68 // 争议受理（买方）
	KindDisputeBuyerEnd  Kind = 69 // 争议裁决结果（买方）
	// 在用挂牌涨价 / 下架通知近 7 天调用过的买家；Key 额度用尽
	KindListingRaiseBuyer Kind = 76 // 在用挂牌涨价预告（买方）
	KindListingGoneBuyer  Kind = 77 // 在用挂牌下架（买方）
	KindKeyQuotaOut       Kind = 78 // Key 额度已用尽
	// 内容安全处置（重复命中自动停用 Key、复核确认违规后停用 Key）。正文写原因与复核入口，不引用命中原文
	KindContentSafety Kind = 71 // 内容安全处置

	// Key 周期额度预警（达到阈值，默认 80%）、周期额度已用尽（100%）
	KindKeyPeriodLow Kind = 80 // Key 周期额度预警
	KindKeyPeriodOut Kind = 81 // Key 周期额度已用尽

	// 自选模型提醒仅发买家站内信，开关和降价门槛由自选设置管理。
	KindWatchSupply     Kind = 82
	KindWatchPriceDrop  Kind = 83
	KindDemandOffer     Kind = 84 // 求购收到卖家报价
	KindRepeatQuote     Kind = 89 // 买家订阅的复购报价变化
	KindListingDelivery Kind = 88 // 已计费流式响应持续中断
	KindDemandReady     Kind = 85 // 卖家订阅的可回应求购

	// 项目周期预算预警（达到阈值，默认 80%）、预算已用尽（100%）
	KindProjectBudgetLow Kind = 86 // 项目预算预警
	KindProjectBudgetOut Kind = 87 // 项目预算已用尽

	KindSystemNotice     Kind = 90 // 系统通知（其他）
	KindAutoReview       Kind = 92 // 对系统自动结论申请人工复核的受理与结论
	KindAnnouncementPush Kind = 91 // 公告推送（预留）
)

type kindInfo struct {
	code  string
	cat   Category
	label string
}

var kinds = map[Kind]kindInfo{
	KindKYCApproved: {"kyc_approved", CatSystem, "实名审核通过"},
	KindKYCRejected: {"kyc_rejected", CatSystem, "实名审核驳回"},
	KindKYCNeedMore: {"kyc_need_more", CatSystem, "实名需补充资料"},
	KindKYCExpired:  {"kyc_expired", CatSystem, "实名已失效"},
	KindKYCExpiring: {"kyc_expiring", CatSystem, "实名证件即将到期"},
	KindSellOpened:  {"sell_opened", CatSell, "卖出能力开通"},
	KindSellFrozen:  {"sell_frozen", CatSell, "卖出能力冻结"},
	KindSellThawed:  {"sell_unfrozen", CatSell, "卖出能力解冻"},
	KindAccountOff:  {"account_disabled", CatSystem, "账号被禁用"},
	KindAccountOn:   {"account_enabled", CatSystem, "账号已恢复"},

	KindVerifyDone:     {"verify_done", CatSell, "验真完成"},
	KindReviewApproved: {"review_approved", CatSell, "上架审核通过"},
	KindReviewRejected: {"review_rejected", CatSell, "上架审核驳回"},
	KindReviewNeedMore: {"review_need_more", CatSell, "上架审核要求补充"},
	KindListingDemoted: {"listing_demoted", CatSell, "挂牌降权或转为备用"},
	KindListingPaused:  {"listing_paused", CatSell, "挂牌自动暂停"},
	KindListingDelist:  {"listing_delisted", CatSell, "挂牌自动下架"},
	KindMeterSummary:   {"meter_summary", CatSell, "计量校验每日汇总"},
	KindPriceEffective: {"price_effective", CatSell, "改价生效"},
	KindKeyRotation:    {"key_rotation", CatSell, "上游 Key 轮换结果"},
	KindPriceAboveCap:  {"price_above_cap", CatSell, "挂牌价高于新限价"},

	KindStatementReady:      {"statement_ready", CatFunds, "对账单生成"},
	KindStatementRemind:     {"statement_remind", CatFunds, "对账单待确认提醒"},
	KindStatementAnswered:   {"statement_answered", CatFunds, "对账单异议答复"},
	KindStatementLocked:     {"statement_locked", CatFunds, "对账单已锁定"},
	KindSettleRejected:      {"settlement_rejected", CatFunds, "结算申请驳回"},
	KindPayoutDone:          {"payout_done", CatFunds, "付款完成"},
	KindPayoutFailed:        {"payout_failed", CatFunds, "付款失败"},
	KindIncomeTransferred:   {"income_transferred", CatFunds, "收入转入余额到账"},
	KindIncomeManual:        {"income_transfer_manual", CatFunds, "收入转入转人工复核"},
	KindEntryHeld:           {"entry_held", CatFunds, "结算明细被暂挂"},
	KindEntryHoldResult:     {"entry_hold_result", CatFunds, "暂挂复核结论"},
	KindDisputeToReply:      {"dispute_to_reply", CatSell, "争议待回应"},
	KindDisputeSellerEnd:    {"dispute_decided_seller", CatSell, "争议裁决结果（卖出）"},
	KindPOToConfirm:         {"po_to_confirm", CatSell, "平台采购单待确认"},
	KindPOPayment:           {"po_payment", CatFunds, "平台采购单付款"},
	KindPOStatus:            {"po_status", CatSell, "平台采购单状态变化"},
	KindPODeduction:         {"po_deduction", CatSell, "平台采购质量扣款"},
	KindPOStatement:         {"po_statement", CatFunds, "平台采购对账单"},
	KindTrustAppeal:         {"trust_appeal", CatSell, "可信报告与等级申诉"},
	KindGradeOverride:       {"grade_override", CatSell, "卖家等级人工调整"},
	KindSupplierApp:         {"supplier_application", CatSell, "平台供应商申请"},
	KindPOInvoice:           {"po_invoice", CatFunds, "平台采购发票核对"},
	KindSettleInvoiceRemind: {"settlement_invoice_remind", CatFunds, "结算申请待上传发票"},
	KindSettleAutoCanceled:  {"settlement_auto_canceled", CatFunds, "结算申请超期取消"},
	KindCaseDisclosed:       {"case_disclosed", CatSell, "认定程序待申诉"},
	KindCaseConcluded:       {"case_concluded", CatSell, "认定程序结论"},
	KindUpstreamCost:        {"upstream_cost_change", CatSell, "上游成本变动"},
	KindUpstreamBalance:     {"upstream_balance_low", CatSell, "上游余额不足"},
	KindUpstreamLoss:        {"upstream_cost_loss", CatSell, "上游成本高于净收入"},

	KindRechargePaid:      {"recharge_paid", CatFunds, "充值到账"},
	KindRefundProgress:    {"refund_progress", CatFunds, "退款进度"},
	KindRefundDone:        {"refund_done", CatFunds, "退款完成"},
	KindBalanceAlert:      {"balance_alert", CatFunds, "余额预警"},
	KindDebtBlocked:       {"debt_blocked", CatFunds, "欠款并已拦截"},
	KindBalanceAlertAuto:  {"balance_alert_auto", CatFunds, "余额预警已自动开启"},
	KindKeySpike:          {"key_spike", CatBuy, "Key 用量或来源异常"},
	KindKeyDisabled:       {"key_disabled", CatBuy, "Key 被平台禁用"},
	KindKeyQuotaLow:       {"key_quota_low", CatBuy, "Key 额度将用尽"},
	KindDisputeAccepted:   {"dispute_accepted", CatBuy, "争议受理"},
	KindDisputeBuyerEnd:   {"dispute_decided_buyer", CatBuy, "争议裁决结果（买入）"},
	KindListingRaiseBuyer: {"listing_price_raise", CatBuy, "在用挂牌涨价预告"},
	KindListingGoneBuyer:  {"listing_gone", CatBuy, "在用挂牌下架"},
	KindKeyQuotaOut:       {"key_quota_exhausted", CatBuy, "Key 额度已用尽"},
	KindContentSafety:     {"content_safety_action", CatBuy, "内容安全处置"},

	KindKeyPeriodLow: {"key_period_quota_low", CatBuy, "Key 周期额度预警"},
	KindKeyPeriodOut: {"key_period_quota_exhausted", CatBuy, "Key 周期额度已用尽"},

	KindWatchSupply:     {"watch_supply", CatBuy, "自选模型恢复供应"},
	KindWatchPriceDrop:  {"watch_price_drop", CatBuy, "自选模型降价"},
	KindDemandOffer:     {"demand_offer", CatBuy, "求购收到报价"},
	KindRepeatQuote:     {"repeat_quote", CatBuy, "复购报价变动"},
	KindListingDelivery: {"listing_delivery", CatSell, "挂牌交付异常"},
	KindDemandReady:     {"demand_ready", CatSell, "有求购可回应"},

	KindProjectBudgetLow: {"project_budget_low", CatBuy, "项目预算预警"},
	KindProjectBudgetOut: {"project_budget_exhausted", CatBuy, "项目预算已用尽"},

	KindSystemNotice:     {"system_notice", CatSystem, "系统通知"},
	KindAutoReview:       {"auto_review", CatSystem, "人工复核申请"},
	KindAnnouncementPush: {"announcement", CatSystem, "平台公告"},
}

var kindByCode = func() map[string]Kind {
	m := make(map[string]Kind, len(kinds))
	for k, v := range kinds {
		m[v.code] = k
	}
	return m
}()

// Valid 表示是否是已定义的事件。
func (k Kind) Valid() bool { _, ok := kinds[k]; return ok }

// Code 返回英文码；未定义返回空串。
func (k Kind) Code() string { return kinds[k].code }

// Category 返回分类；未定义的归入 system。
func (k Kind) Category() Category {
	if v, ok := kinds[k]; ok {
		return v.cat
	}
	return CatSystem
}

// fundsBuy 是资金类里归买入的事件；其余资金类事件归卖出。
var fundsBuy = map[Kind]bool{
	KindRechargePaid: true, KindRefundProgress: true, KindRefundDone: true, KindBalanceAlert: true, KindDebtBlocked: true,
	KindBalanceAlertAuto: true,
}

// Side 返回工作台口径；未定义的归入 system。
func (k Kind) Side() Side {
	switch k.Category() {
	case CatBuy:
		return SideBuy
	case CatSell:
		return SideSell
	case CatFunds:
		if fundsBuy[k] {
			return SideBuy
		}
		return SideSell
	}
	return SideSystem
}

// ParseSide 解析工作台口径；空串返回 "", nil。
func ParseSide(s string) (Side, error) {
	switch Side(s) {
	case "", SideBuy, SideSell, SideSystem:
		return Side(s), nil
	}
	return "", fmt.Errorf("notify: 未知的口径 %q", s)
}

// kindFilter 按分类和工作台口径（两者取交集）返回事件值；都为空时返回 nil（不过滤）。
func kindFilter(cat Category, side Side) []int16 {
	if cat == "" && side == "" {
		return nil
	}
	out := []int16{}
	for _, k := range KindsOf(cat) {
		if side == "" || k.Side() == side {
			out = append(out, int16(k))
		}
	}
	return out
}

// Label 返回中文名（通知设置页显示）。
func (k Kind) Label() string { return kinds[k].label }

// MarshalJSON 编码为英文码；未定义的值编码为 "system_notice"，不让数字漏到前端。
func (k Kind) MarshalJSON() ([]byte, error) {
	if !k.Valid() {
		return json.Marshal(KindSystemNotice.Code())
	}
	return json.Marshal(k.Code())
}

// ParseKind 把英文码解析为 Kind。
func ParseKind(code string) (Kind, error) {
	if k, ok := kindByCode[code]; ok {
		return k, nil
	}
	return 0, fmt.Errorf("notify: 未知的事件 %q", code)
}

// ParseCategory 解析分类；空串返回 "", nil。
func ParseCategory(s string) (Category, error) {
	switch Category(s) {
	case "", CatBuy, CatSell, CatFunds, CatSystem:
		return Category(s), nil
	}
	return "", fmt.Errorf("notify: 未知的分类 %q", s)
}

// KindsOf 返回某个分类下的全部事件（升序）；cat 为空返回全部。
func KindsOf(cat Category) []Kind {
	out := make([]Kind, 0, len(kinds))
	for k, v := range kinds {
		if cat == "" || v.cat == cat {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
