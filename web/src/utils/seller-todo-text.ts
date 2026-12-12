/**
 * 卖家待办的文案与主按钮（草图 6.3「需要你处理」每条一个主按钮直接办）。
 * 纯函数，卖家概览、顶栏「待办 N」下拉共用。
 */
export interface SellerTodoLike {
  type: string
  count: number
  ref?: string
  days_left?: number
  amount_micros?: number
}

function yuan(m?: number): string {
  if (m === undefined || m === null) return ''
  return '¥' + (m / 1_000_000).toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
}
const left = (t: SellerTodoLike) => (t.days_left === undefined ? '' : t.days_left <= 0 ? '今天到期' : `还剩 ${t.days_left} 天`)

export function sellerTodoText(t: SellerTodoLike): string {
  switch (t.type) {
    case 'listings_rejected':
      return `${t.count} 个挂牌验真或审核未通过，待修改`
    case 'listings_degraded':
      return `${t.count} 个挂牌处于降权`
    case 'listings_paused_by_platform':
      return `${t.count} 个挂牌被系统或平台暂停`
    case 'statements_pending_confirm':
      return `${t.count} 张对账单待确认，第 7 天起视为确认`
    case 'settlement_returned':
      return t.ref ? `结算申请 ${t.ref} 被退回` : `${t.count} 个结算申请被退回`
    case 'settlement_invoice_pending':
      return `${t.ref ? `结算申请 ${t.ref}` : `${t.count} 个结算申请`}待上传发票，${left(t)}，过期自动取消`
    case 'kyc_expiring':
      return `实名证件${left(t)}到期，到期当天起挂牌全部暂停，提前更新不影响在售`
    case 'disputes_to_reply':
      return `${t.ref ? `争议 ${t.ref}` : `${t.count} 笔争议`}待回应，${left(t)}`
    case 'po_to_confirm':
      return `${t.count} 张平台采购单待确认（7 天内不确认自动取消）`
    case 'po_deductions_appeal':
      return `${t.count} 笔平台采购扣款在申辩期内${t.days_left !== undefined ? `，${left(t)}` : ''}`
    case 'po_statements_confirm':
      return `${t.count} 张采购对账单待确认（逾期视为确认）${t.days_left !== undefined ? `，${left(t)}` : ''}`
    case 'po_statements_to_invoice':
      return `${t.count} 张采购对账单已确认，待开增值税专票（平台收到查验后付款）`
    case 'po_recovery_open':
      return `${t.count} 笔平台采购追偿款未结清 ${yuan(t.amount_micros)}（开放市场收入相应暂挂）`
    case 'listings_need_more':
      return `${t.count} 个挂牌审核要求补充资料`
    case 'kyc_need_more':
      return '实名审核要求补充资料'
    case 'settle_available':
      return `${t.count} 张对账单已锁定，可申请结算 ${yuan(t.amount_micros)}`
    case 'payout_account_missing':
      return '尚未添加收款账户，请在首次结算前添加并完成核验'
    case 'payout_account_failed':
      return `${t.count} 个收款账户核验没通过，结算前要处理`
    case 'supplier_app_returned':
      return '平台供应商申请被退回，补充后重新提交'
    case 'po_invoice_rejected':
      return `${t.count} 张采购发票被驳回，请重新上传`
    case 'trust_appeal_decided':
      return `${t.count} 个申诉有结论了`
    case 'listings_above_cap':
      return `${t.count} 个挂牌价高于新的限价上限，${left(t)}，到期仍超出会自动暂停`
    case 'price_rule_attention':
      return `${t.count} 个挂牌的自动调价待确认`
    case 'case_appeal_pending':
      return `${t.count} 条认定程序待查看并申诉，${left(t)}`
  }
  return `${t.count} 项待处理`
}

/** 主按钮文字（点了就是打开 target，target 已经指向要办的那一张或那一个列表） */
export const SELLER_TODO_ACTION: Record<string, string> = {
  listings_rejected: '修改',
  listings_degraded: '查看质量报告',
  listings_paused_by_platform: '查看原因',
  statements_pending_confirm: '确认对账单',
  settlement_returned: '重新上传发票',
  settlement_invoice_pending: '上传发票',
  kyc_expiring: '更新证件',
  disputes_to_reply: '回应',
  po_to_confirm: '确认',
  po_deductions_appeal: '确认或申辩',
  po_statements_confirm: '确认',
  po_statements_to_invoice: '查看并开票',
  po_recovery_open: '查看追偿',
  listings_need_more: '补充资料',
  kyc_need_more: '补充资料',
  settle_available: '申请结算',
  payout_account_failed: '处理收款账户',
  payout_account_missing: '添加收款账户',
  supplier_app_returned: '补充资料',
  po_invoice_rejected: '重新上传',
  trust_appeal_decided: '查看结论',
  listings_above_cap: '降到上限',
  price_rule_attention: '确认',
  case_appeal_pending: '查看并申诉',
}
