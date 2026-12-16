import type { SellerRecord } from '@/api/trust'
import type { PublicListingDetail, QuoteRow } from '@/api/market'
import type { QuickBuyPanel } from '@/api/console/hall'

export function afterSaleText(d: SellerRecord['disputes']) {
  if (!d) return '暂无统计'
  if (d.decided === 0) return '暂无计入的结案'
  if (d.upheld == null) return `结案 ${d.decided} 笔 · 样本不足`
  return `结案 ${d.decided} 笔 · 成立 ${d.upheld} 笔`
}

type Offer = Pick<QuoteRow, 'listing_id' | 'model_param' | 'short_code' | 'can_buy' | 'mine' | 'seller_ref' | 'source_tag' |
  'price_in_micros_per_m' | 'price_out_micros_per_m' | 'price_cache_read_micros_per_m' |
  'price_cache_write_micros_per_m' | 'overhead_bearer' | 'per_request_overhead_micros' | 'per_request_overhead_max_micros'>
type Detail = Pick<PublicListingDetail, 'listing_id' | 'model_param' | 'short_code' | 'can_buy' | 'mine' | 'status' | 'prices' | 'seller_ref' | 'source_tag' |
  'overhead_bearer' | 'per_request_overhead_micros' | 'per_request_overhead_max_micros'>

export function sameOffer(q: Offer, detail: Detail) {
  return q.listing_id === detail.listing_id && q.short_code === detail.short_code && q.model_param === detail.model_param &&
    q.source_tag === detail.source_tag && (!q.seller_ref || q.seller_ref === detail.seller_ref)
}

// 只随浏览历史保留已核对的公开挂牌条款，不带需求、用量、账号或 Key 信息。
export function reviewedOffer(q: Offer & Pick<QuoteRow, 'cache_supported'>) {
  return {
    listing: q.listing_id, model: q.model_param, source: q.source_tag, seller: q.seller_ref ?? null,
    input: q.price_in_micros_per_m, output: q.price_out_micros_per_m, cache: q.cache_supported,
    read: q.price_cache_read_micros_per_m, write: q.price_cache_write_micros_per_m,
    overhead: q.overhead_bearer ?? 'seller', extra: q.per_request_overhead_micros ?? null,
    max: q.per_request_overhead_max_micros ?? null,
  }
}

export function offerChange(previous: unknown, next: ReturnType<typeof reviewedOffer>, price: (n: number) => string) {
  if (!previous || typeof previous !== 'object') return ''
  const old = previous as Partial<typeof next>
  if (old.listing !== next.listing || old.model !== next.model || old.source !== next.source || old.seller !== next.seller)
    return '原挂牌或来源已变化，请重新选择。'
  const changes: string[] = []
  for (const [key, label] of [['input', '输入'], ['output', '输出'], ['read', '缓存读'], ['write', '缓存写']] as const) {
    const a = old[key]
    const b = next[key]
    if (a !== b) changes.push(label + ' ' + (typeof a === 'number' ? price(a) : '—') + ' → ' + (b == null ? '—' : price(b)))
  }
  if (changes.length) return changes.join('，') + ' / 百万 Token。请核对现价后重新选用。'
  if (old.cache !== next.cache || old.overhead !== next.overhead || old.extra !== next.extra || old.max !== next.max)
    return '缓存或附加费用规则已变化，请重新选用。'
  return ''
}

export function panelIssue(q: Offer | null, listing: QuickBuyPanel['listing']) {
  if (!q || !listing || q.listing_id !== listing.listing_id || q.short_code !== listing.short_code ||
      q.source_tag !== listing.source_tag) return '接入信息与所选挂牌不一致，请刷新报价。'
  if (q.price_in_micros_per_m !== listing.price_in_micros_per_m || q.price_out_micros_per_m !== listing.price_out_micros_per_m ||
      (q.overhead_bearer ?? 'seller') !== (listing.overhead_bearer ?? 'seller') ||
      (q.per_request_overhead_micros ?? null) !== (listing.per_request_overhead_micros ?? null) ||
      (q.per_request_overhead_max_micros ?? null) !== (listing.per_request_overhead_max_micros ?? null)) return '接入价格与所选报价不一致，请刷新报价后核对。'
  return ''
}

// 模型页报价可能来自更早的缓存。变价或暂停时先刷新，不把新价套进旧的试算结果。
export function selectionIssue(q: Offer | undefined, d: Detail, now: number): string {
  if (!q || !sameOffer(q, d)) return '原报价已变更或下架'
  if (d.mine || q.mine) return '不能选用自己的报价'
  if (d.status !== 'listed' || !q.can_buy || !d.can_buy) return '这份报价暂不可用'
  const current = d.prices.filter(v => v.current && !v.scheduled)
  if (current.length !== 1) return '暂时无法确认现价'
  const p = current[0]
  if ((p.effective_to && Date.parse(p.effective_to) <= now) || d.prices.some(v => v.scheduled && Date.parse(v.effective_from) <= now))
    return '报价已到调价时间，请刷新'
  if (p.price_in_micros_per_m !== q.price_in_micros_per_m || p.price_out_micros_per_m !== q.price_out_micros_per_m ||
      p.price_cache_read_micros_per_m !== q.price_cache_read_micros_per_m || p.price_cache_write_micros_per_m !== q.price_cache_write_micros_per_m ||
      d.overhead_bearer !== q.overhead_bearer || d.per_request_overhead_micros !== q.per_request_overhead_micros ||
      d.per_request_overhead_max_micros !== q.per_request_overhead_max_micros) return '与列表报价不一致，请刷新后核对'
  return ''
}
