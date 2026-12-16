import type { PurchaseCosts, PurchaseFocus } from '../../../api/admin/procurement'

/** 单独核对整单时无参数。从成交穿透时两项必须同时存在，避免失效链接静默展示另一种范围。 */
export function readPurchaseFocus(query: Record<string, unknown>): PurchaseFocus | undefined | null {
  const { usage_id, request_time } = query
  if (usage_id === undefined && request_time === undefined) return undefined
  if (typeof usage_id !== 'string' || !usage_id || typeof request_time !== 'string' || !request_time) return null
  return { usage_id, request_time }
}

export function purchaseDifferences(c: PurchaseCosts) {
  return [
    { label: '采购成本', source: '用量', recorded: c.usage_cost_micros, ledger: c.ledger_cost_micros },
    { label: '预付余额', source: '订单', recorded: c.order_prepay_balance_micros, ledger: c.ledger_prepay_balance_micros },
    { label: '应付余额', source: '订单', recorded: c.order_payable_balance_micros, ledger: c.ledger_payable_balance_micros },
  ].map(row => ({ ...row, delta: row.recorded - row.ledger }))
}

export function purchaseStatus(c: PurchaseCosts) {
  if (c.missing_cost_records || c.service_fee_records || purchaseDifferences(c).some(r => r.delta !== 0)) return '待核查'
  if (!c.records && !c.ledger_cost_micros) return '暂无采购调用'
  return '金额一致'
}
