import type { PublicListingDetail } from '@/api/market'
import type { Storefront, StoreOffer } from '@/api/storefront'

export function filterOffers(items: StoreOffer[], text: string, featured: boolean) {
  const query = text.trim().toLowerCase()
  return items.filter(item => (!featured || item.featured) &&
    (!query || (item.model_code + '@' + item.short_code).toLowerCase().includes(query)))
}

export function rateHint(h: Storefront['history']) {
  if (!h.requests) return '暂无请求'
  if (h.requests <= h.limited) return '全部限流'
  if (h.requests - h.limited < Math.max(1, h.min_samples) || h.success_rate_ppm == null) return '样本不足'
  return ''
}

export function unavailable(item: StoreOffer) {
  if (item.mine) return '本人挂牌'
  if (item.price_in_micros_per_m == null || (item.kind === 'chat' && item.price_out_micros_per_m == null)) return '暂无现价'
  return item.can_buy ? '' : '暂不可用'
}

// 详情与行情之间的比价由 selectionIssue 负责。此处另核对买家在店铺里看到的卖家、单价和附加费用承担方式。
type Current = Pick<PublicListingDetail, 'seller_ref' | 'short_code' | 'model_code' | 'prices' | 'overhead_bearer' | 'verify_status' | 'source_tag'>
export function matchesStore(sellerRef: string, item: StoreOffer, d: Current) {
  const current = d.prices.filter(p => p.current && !p.scheduled)
  return !unavailable(item) && sellerRef === d.seller_ref && d.short_code === item.short_code && d.model_code === item.model_code &&
    item.source_tag === d.source_tag && item.overhead_bearer === d.overhead_bearer && item.verify_status === d.verify_status && current.length === 1 &&
    item.price_in_micros_per_m === current[0].price_in_micros_per_m &&
    (item.kind !== 'chat' || item.price_out_micros_per_m === current[0].price_out_micros_per_m)
}
