import type { AdminOverview, TradeCall, TradeOwnership, TradePage, TradeSeller, TradeView } from '../../../api/admin/overview'

// 工作台「今天」复用最近 7 天的响应，明细也必须只查最后一天。
export function todayBoard(week: AdminOverview): AdminOverview | null {
  return week.today_cards ? { ...week, range: 'today', from: week.to, cards: week.today_cards } : null
}

export function reportChanged(data: AdminOverview, view: TradeView, owner: TradeOwnership | '', rows: TradePage<TradeSeller>) {
  if (owner) return false
  return view === 'active' ? data.cards.active_sellers !== rows.total : data.cards.gross_micros !== rows.gross_micros
}

// 不从模型或卖家推断采购单。保留原始时间精度，与用量 ID 一起定位记录。
export function purchaseCostLink(purchase: NonNullable<TradeCall['purchase']>, requestTime: string) {
  return {
    name: 'admin-procurement-detail',
    params: { id: purchase.order_id },
    query: { costs: '1', usage_id: purchase.usage_id, request_time: requestTime },
  }
}
