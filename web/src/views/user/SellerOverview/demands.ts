import type { DemandCandidate, SellerDemand, SellerDemandOffer } from '../../../api/console/sell-demands'

export function canRespond(item: SellerDemand, frozen: boolean, asOf: string) {
  return !frozen && !item.offer?.active && item.offer?.inactive_reason !== 'ended' && Date.parse(item.expires_at) > Date.parse(asOf)
}

export function offerStatus(offer: SellerDemandOffer) {
  if (offer.active) return '已回应'
  switch (offer.inactive_reason) {
    case 'paused': return '挂牌已停售'
    case 'price_changed': return '原价已失效'
    case 'unavailable': return '挂牌暂不可用'
    case 'ended': return '求购已结束'
    default: return '报价失效'
  }
}

// 两项单价分别比较，不用综合单价代替买家的上限。最终资格以提交时的服务端校验为准。
export function eligibleCandidates(item: SellerDemand, rows: DemandCandidate[]) {
  const within = (price: number, limit: number) => Number.isSafeInteger(price) && price >= 0 && price <= limit
  return rows.filter(row => row.short_code && row.price_id &&
    within(row.price_in_micros_per_m, item.max_in_micros_per_m) &&
    (item.kind === 'embedding' || item.kind === 'rerank' || within(row.price_out_micros_per_m, item.max_out_micros_per_m)))
}

export function demandPage(page: number, total: number, size: number) {
  return Math.min(page, Math.max(1, Math.ceil(total / size)))
}

// 已回应可能在后续页，连同失效的报价一起由服务端筛选后再分页。
export function demandQuery(page: number, size: number, model: string, mine: boolean, ready = false, stale = false) {
  return { page, page_size: size, model: model.trim(), mine: mine || stale ? 1 : undefined,
    ...(ready ? { ready: 1 } : {}), ...(stale ? { stale: 1 } : {}) }
}
