import type { MarketAmounts, MarketSegment } from '@/api/admin/market-cash'

export function reasonLabel(reason: string): string {
  switch (reason) {
    case 'record': return '成交资料缺失或不一致'
    case 'related': return '自买或已确认关联'
    case 'pending': return '关联待复核'
    case 'refund': return '退回金额异常'
    case 'debt': return '欠费暂挂或核销'
    default: return '待核对'
  }
}

function line(label: string, spent: number, returned: number) {
  return { label, spent, returned, net: spent - returned }
}

/** 现金合计只含充值和卖出转入。所有金额维持微元精度。 */
export function funds(row: MarketAmounts) {
  const recharge = line('充值', row.recharge_micros, row.recharge_returned_micros)
  const transfer = line('卖出转入', row.transfer_micros, row.transfer_returned_micros)
  const gift = line('赠金', row.gift_micros, row.gift_returned_micros)
  const cash = line('现金合计', recharge.spent + transfer.spent, recharge.returned + transfer.returned)
  return { cash, gift, rows: [recharge, transfer, cash, gift], transferRatio: cash.net > 0 ? transfer.net / cash.net : null }
}

/** 单个自然日没有观察复购的机会。 */
export function repeatRate(segment: MarketSegment, from: string, to: string) {
  return from !== to && segment.cash_buyers > 0 ? segment.repeat_buyers / segment.cash_buyers : null
}
