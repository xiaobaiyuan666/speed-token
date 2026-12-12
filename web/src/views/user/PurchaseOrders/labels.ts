/**
 * 卖家中心「平台采购单」的文案与颜色（只给 /sell/purchase-orders* 用，管理端另有自己的对照）。
 * 颜色用 theme.css 的 st-tag 变体：gray / orange / green / red / blue。
 */
import type {
  PODeductionRule,
  PODeductionStatus,
  POEvent,
  POPaymentKind,
  POPaymentStatus,
  POPaymentTerms,
  PORecoveryKind,
  POStatementStatus,
  POStatus,
  POUnusedPolicy,
  SupplierType,
} from '@/api/console/sell-purchase-orders'

type Tone = 'gray' | 'orange' | 'green' | 'red' | 'blue'

export const PO_STATUS: Record<POStatus, { label: string; tone: Tone }> = {
  draft: { label: '草稿', tone: 'gray' },
  approving: { label: '平台审批中', tone: 'orange' },
  supplier_confirming: { label: '待你确认', tone: 'orange' },
  paying: { label: '待平台付款', tone: 'blue' },
  going_live: { label: '上线验真中', tone: 'blue' },
  active: { label: '执行中', tone: 'green' },
  exhausted: { label: '预付已用完', tone: 'orange' },
  settling: { label: '到期结清中', tone: 'blue' },
  closed: { label: '已关闭', tone: 'gray' },
  terminated: { label: '已终止', tone: 'red' },
  canceled: { label: '已取消', tone: 'gray' },
}

export const TERMS_LABEL: Record<POPaymentTerms, string> = {
  prepay_full: '全额预付',
  prepay_tranche: '分批预付',
  postpay_monthly: '后付月结',
}

export const UNUSED_LABEL: Record<POUnusedPolicy, string> = {
  extend_then_refund: '顺延一次再退还',
  refund: '到期退还',
  forfeit: '到期作废',
}

export const SUPPLIER_TYPE_LABEL: Record<SupplierType, string> = {
  vendor: '原厂',
  cloud: '云厂商',
  service_provider: '服务商',
}

export const PAY_KIND_LABEL: Record<POPaymentKind, string> = {
  prepay: '预付',
  refund: '退还未用预付',
  payable_settle: '结清应付',
  deposit_in: '你缴纳履约保证金',
  deposit_refund: '退还履约保证金',
  recovery: '你支付追偿款',
}

export const PAY_STATUS: Record<POPaymentStatus, { label: string; tone: Tone }> = {
  planned: { label: '计划中', tone: 'gray' },
  due: { label: '待付款', tone: 'orange' },
  pending_review: { label: '平台复核中', tone: 'blue' },
  done: { label: '已完成', tone: 'green' },
  failed: { label: '失败待重付', tone: 'red' },
  canceled: { label: '已取消', tone: 'gray' },
}

/** 时间线动作（后端 po_events.action）；没登记的按状态变化显示 */
const ACTION_LABEL: Record<string, string> = {
  approved: '平台审批通过，发给你确认',
  supplier_confirmed: '你已签署《平台采购协议》',
  supplier_rejected: '你已拒绝',
  confirm_timeout: '超过确认期限，自动取消',
  canceled: '平台取消',
  terminated: '平台终止',
  prepay_paid: '预付到账',
  tranche_due: '下一批预付到期',
  payment_registered: '平台已登记付款',
  payment_failed: '付款失败，平台将重新付款',
  payment_review_rejected: '付款登记被退回，平台将重新登记',
  going_live: '平台采购挂牌上线验真',
  listing_created: '平台采购挂牌已生成',
  activated: '开始执行',
  exhausted: '预付用完，平台采购挂牌暂停',
  resumed: '恢复执行',
  overage_changed: '平台调整「允许超出预付」',
  payable_settlement_created: '平台生成应付结清批次',
  payable_settled: '应付已结清',
  extended: '到期顺延',
  expired: '到期结清',
  refund_received: '未用预付已退还',
  closed: '已关闭',
  reopened: '有延迟入账，重新打开待结清',
  // 第二步
  deduction_notified: '平台通知一笔质量扣款，可在申辩期内申辩',
  deduction_appealed: '你已对扣款申辩',
  deduction_effective: '质量扣款生效',
  deduction_withdrawn: '平台撤回一笔扣款',
  deposit_required: '本单要求履约保证金',
  deposit_received: '履约保证金已到账',
  deposit_used: '履约保证金抵扣追偿',
  deposit_refund_due: '平台生成保证金退还批次',
  deposit_refunded: '履约保证金已退还',
  recovery_hold_offset: '暂挂的开放市场收入抵扣追偿',
  recovery_received: '追偿款已收到',
  statement_generated: '生成采购对账单',
  statement_confirmed: '采购对账单已确认',
  statement_disputed: '你对采购对账单提了异议',
  statement_maintained: '平台维持对账单，请重新确认',
  statement_reissued: '平台重出对账单',
  statement_merged: '期末对账单并入迟到账目重出',
  statement_invoiced: '平台已登记发票',
  statement_invoice_uploaded: '你上传了发票，待平台财务核对',
  statement_invoice_rejected: '平台退回你上传的发票',
  statement_invoice_withdrawn: '你撤回了上传的发票',
  statement_payment_created: '平台生成对账单付款批次',
  statement_to_recovery: '对账单本期为负，负数转为追偿',
  statement_recovery_withdrawn: '对账单重出，撤回已转的追偿',
  statement_rechained: '对账单重出（后续对账单同步更新）',
  legacy_negative_fix: '负数对账单转为追偿',
  tail_round_off: '不足一分的尾差抹零',
  legacy_tail_fix: '尾差与期末对账单调整',
}

/**
 * 平台内部动作（编辑草稿、审批往返、追加预付申请、自营售价调整），供应商视角不展示。
 * 后端卖家详情已滤掉这些（procurement.supplierEvent），这里再滤一遍兜底。
 */
const INTERNAL_ACTION = /^(created|updated|submitted|reviewed|returned|top_up_|sale_price_)/
/**
 * 第二步的平台内部动作（扣款单起草 / 复核 / 复核驳回、等级复核意见、建议终止、按等级系数暂缓下一批）：
 * 通知你之前的扣款流程和内部复核不展示。
 */
const INTERNAL_ACTION_2 = /^(deduction_created|deduction_reviewed|deduction_rejected|grade_reviewed|terminate_suggested|tranche_held|related_note|override_note|precheck_acked|deduction_manual|statement_invoice_reminded|statement_payment_manual)$/

export const visibleEvent = (e: POEvent) =>
  e.to_status === 'supplier_confirming' || (!INTERNAL_ACTION.test(e.action) && !INTERNAL_ACTION_2.test(e.action))

export function eventText(e: POEvent): string {
  if (e.to_status === 'supplier_confirming') return '平台审批通过，发给你确认'
  const a = ACTION_LABEL[e.action]
  if (a) return a
  if (e.to_status) return `变为「${PO_STATUS[e.to_status]?.label ?? e.to_status}」`
  return e.action
}

/** ppm → 百分比文字（800000 → 80%） */
export const ppmPercent = (ppm: number) => `${Math.round(ppm / 1000) / 10}%`

/* ---------------- 第二步：扣款、追偿、对账单 ---------------- */

export const DEDUCTION_RULE_LABEL: Record<PODeductionRule, string> = {
  availability: '可用性不达标',
  response: '故障响应超时',
  substitution: '模型替换 / 降级',
  other: '其他约定',
  statement: '对账单负净额转追偿',
  refund_overdue: '未用预付逾期转追偿',
}

export const DEDUCTION_STATUS: Record<PODeductionStatus, { label: string; tone: Tone }> = {
  pending_review: { label: '平台复核中', tone: 'blue' },
  pending_super: { label: '平台复核中', tone: 'blue' },
  notified: { label: '申辩期内', tone: 'orange' },
  appealed: { label: '已申辩，待平台裁定', tone: 'blue' },
  effective: { label: '已生效', tone: 'red' },
  rejected: { label: '已撤销', tone: 'gray' },
  withdrawn: { label: '已撤销', tone: 'gray' },
}

export const RECOVERY_KIND_LABEL: Record<PORecoveryKind, string> = {
  receivable: '记追偿应收（待你支付）',
  cash: '收到你的追偿款',
  deposit: '履约保证金抵扣',
  hold_offset: '暂挂的开放市场收入抵扣',
  round_off: '尾差抹零（不足一分）',
  withdrawn: '对账单重出，撤回未收回部分',
}

export const STATEMENT_STATUS: Record<POStatementStatus, { label: string; tone: Tone }> = {
  pending_confirm: { label: '待你确认', tone: 'orange' },
  confirmed: { label: '已确认，待开票', tone: 'blue' },
  disputed: { label: '有异议，平台处理中', tone: 'red' },
  invoiced: { label: '已登记发票，待付款', tone: 'blue' },
  paid: { label: '已付款', tone: 'green' },
  voided: { label: '已作废（已重出）', tone: 'gray' },
}

/** 距离期限还剩多久（已过返回 null） */
export function leftText(d: string | null | undefined): string | null {
  if (!d) return null
  const ms = new Date(d).getTime() - Date.now()
  if (ms <= 0) return null
  const h = Math.floor(ms / 3_600_000)
  return h >= 24 ? `还剩 ${Math.floor(h / 24)} 天 ${h % 24} 小时` : `还剩 ${Math.max(h, 0)} 小时`
}

/** 文件对象键 → 显示名 */
export const fileName = (key: string) => key.split('/').pop() ?? key
/** 自己上传的文件可预览（键里带文件 ID） */
export function fileUrl(key: string): string | null {
  const m = /(fil_[a-z0-9]+)/i.exec(key)
  return m ? `/api/console/files/${m[1]}` : null
}
