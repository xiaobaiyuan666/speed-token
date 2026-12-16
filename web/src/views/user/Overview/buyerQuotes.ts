import type { BuyerPrice, BuyerQuote, InterruptedCharge, QuoteIssue, RepeatReport } from '../../../api/console/buyer-quotes'
import type { CallLogDetail } from '../../../api/console/usage'
import type { QuoteRow } from '../../../api/market'

// 消息只能定位本人列表中仍保留复购设置的那条置顶报价。
export function reminderQuote(items: BuyerQuote[], listing: string) {
  if (!/^lst_[0-9a-hjkmnp-tv-z]{13}$/.test(listing)) return
  return items.find(q => q.listing_id === listing && q.pinned && q.model_enabled && q.repeat_version && q.repeat_plan)
}

export const issueName: Record<QuoteIssue['outcome'], string> = {
  limited: '限流', service_errors: '服务异常', stream_errors: '流式中断',
  disconnected: '客户端断开', other: '未完整交付',
}

// 已有案件只引导查看进度，是否能发起争议仍以打开原单时的服务端校验为准。
export function chargeAction(charge: InterruptedCharge, now: number) {
  if (charge.dispute_id) return charge.dispute_active ? '争议处理中' : '争议已结束'
  if (charge.net_micros === '0') return '已全退'
  const deadline = Date.parse(charge.dispute_deadline ?? '')
  if (deadline <= now) return '争议期已过'
  return charge.can_check && deadline > now ? '可核对' : ''
}

// 旧接口未返回可比原单，沿用最近扣费并在取回详情后核对。新接口明确返回 null 时只提供手动比价。
export function comparisonCall(row: BuyerQuote) {
  const call = row.comparison_request !== undefined ? row.comparison_request
    : { request_id: row.request_id, request_time: row.last_paid }
  if (!call?.request_id || !call.request_time || !Number.isFinite(Date.parse(call.request_time))) return null
  return { request_id: call.request_id, request_time: call.request_time }
}

// 取更早的完整账单时不把当时的 Key 当作上次使用。跨挂牌选用始终留空。
export function comparisonKey(row: BuyerQuote, bill: Pick<CallLogDetail, 'request_id' | 'api_key_id'>) {
  if (bill.request_id !== row.request_id) return ''
  return row.last_key_id === undefined || bill.api_key_id === row.last_key_id ? bill.api_key_id ?? '' : ''
}

const fields = [
  ['price_in_micros_per_m', '输入'],
  ['price_out_micros_per_m', '输出'],
  ['price_cache_read_micros_per_m', '缓存读'],
  ['price_cache_write_micros_per_m', '缓存写'],
] as const

export function buyerRates({ current, previous, kind }: Pick<BuyerQuote, 'current' | 'previous' | 'kind'>) {
  return fields.flatMap(([key, label], index) => {
    if (kind !== 'chat' && index > 0) return []
    const old = previous?.[key]
    const now = current?.[key]
    if (old == null && now == null) return []
    const changed = !!current && !!previous && old !== now
    const trend = !changed || old == null || now == null ? '' : now > old ? 'up' : 'down'
    return [{ label, old, now, changed, trend }]
  })
}

type Offer = Pick<QuoteRow, 'listing_id' | 'model_param' | 'short_code' | 'seller_ref' | 'source_tag' |
  'mine' | 'can_buy' | 'cache_supported' | 'verify_status' | 'quality_tier' | 'price_id' | keyof BuyerPrice>

type Bill = Pick<CallLogDetail, 'request_id' | 'request_time' | 'model_code' | 'listing_id' | 'listing_short_code' |
  'cost_micros' | 'refund' | 'call_type' | 'success' | 'client_disconnected' | 'billing_state' | 'usage_source'>

// 同组重试的请求号可能相同，原单按实际成交的模型、挂牌和发生时间核对。
export function billIssue(row: BuyerQuote, d: Bill) {
  const call = comparisonCall(row)
  if (!call || !call.request_id || d.request_id !== call.request_id ||
    d.model_code !== row.model_code || d.listing_id !== row.listing_id || d.listing_short_code !== row.short_code ||
    Date.parse(d.request_time) !== Date.parse(call.request_time)) return '账单与所选原单不一致，请刷新常用报价。'
  if (!d.success || d.client_disconnected) return '所选调用未完整交付，请核对账单或手动比价。'
  if (!Number.isSafeInteger(d.cost_micros) || d.cost_micros <= 0) return '无法确认这笔账单的原扣费。'
  if (d.refund && d.refund.amount_micros >= d.cost_micros)
    return '这笔账单已全额退回，请刷新常用报价后选择其他账单。'
  if (d.billing_state === 'charged_estimated' || d.usage_source === 'estimated' || d.usage_source === 'platform_estimated')
    return '所选账单按估算用量扣费，无法还原实际用量。'
  if (!['charged', 'charged_platform'].includes(d.billing_state) || !['upstream', 'platform'].includes(d.usage_source))
    return '无法确认这笔账单的计费依据。'
  const kind = d.call_type === 'embeddings' ? 'embedding' : d.call_type === 'rerank' ? 'rerank' : 'chat'
  return row.kind === kind ? '' : '模型计费方式已变化，无法按原单试算。'
}

/** 原报价停供时仍能带入用量。同一短码不能指向多条挂牌或换成另一条。 */
export function comparableOffers<T extends Offer>(row: BuyerQuote, offers: T[]) {
  return verifiedOffers(row, offers, q => !!row.current && !row.reason &&
    q.seller_ref === row.seller_ref && q.source_tag === row.source_tag)
}

function verifiedOffers<T extends Offer>(row: BuyerQuote, offers: T[], isOriginal: (q: T) => boolean) {
  const seen = new Set<string>()
  const duplicates = new Set<string>()
  for (const q of offers) {
    if (seen.has(q.short_code)) duplicates.add(q.short_code)
    seen.add(q.short_code)
  }
  return offers.filter(q => {
    if (!q.listing_id || !q.short_code || duplicates.has(q.short_code) || q.model_param !== row.model_code + '@' + q.short_code ||
      !q.seller_ref || !q.source_tag || !q.can_buy || q.mine || q.verify_status !== 'verified' || q.quality_tier !== 'normal') return false
    if (q.overhead_bearer !== 'seller' && q.overhead_bearer !== 'buyer') return false
    if (q.cache_supported !== (q.price_cache_read_micros_per_m != null) ||
      q.cache_supported !== (q.price_cache_write_micros_per_m != null)) return false
    if (q.short_code !== row.short_code && q.listing_id !== row.listing_id) return true
    return q.listing_id === row.listing_id && q.short_code === row.short_code && isOriginal(q)
  })
}

// 复用前同时核对个人清单、实时供给与公开行情。停供、归属改变或缓存旧价均留在当前页。
export function reuseIssue(row: BuyerQuote, fresh: BuyerQuote | undefined, q: Offer | undefined) {
  if (!row.current || row.reason || !row.model_enabled || !fresh?.current || fresh.reason || !fresh.model_enabled ||
    !q || !q.can_buy || q.mine || q.verify_status !== 'verified' || q.quality_tier !== 'normal')
    return '暂时无法选用此报价，请刷新或比较其他报价。'
  if (!row.seller_ref || !row.source_tag || row.kind !== fresh.kind || row.model_code !== fresh.model_code ||
    row.short_code !== fresh.short_code || row.short_code !== q.short_code || row.listing_id !== fresh.listing_id ||
    row.listing_id !== q.listing_id || row.seller_ref !== fresh.seller_ref || row.seller_ref !== q.seller_ref ||
    row.source_tag !== fresh.source_tag || row.source_tag !== q.source_tag || q.model_param !== row.model_code + '@' + row.short_code)
    return '挂牌或来源已变化，请刷新后重新选择。'
  for (const price of [row.current, fresh.current]) {
    if (fields.some(([key]) => price[key] !== q[key]) || !price.overhead_bearer || price.overhead_bearer !== q.overhead_bearer ||
      q.cache_supported !== (price.price_cache_read_micros_per_m != null && price.price_cache_write_micros_per_m != null))
      return '报价或计费规则已变化，请刷新核对后再选用。'
  }
  return ''
}

// 档位以核对时的原挂牌为准，不能从公开行情缺失或版本不匹配推断降权。
export function repeatQualityNotice(report: RepeatReport) {
  if (!report.reference_price_id) return ''
  if (report.reference_quality_tier === 'degraded') return '原报价在售，当前已降权，暂不纳入同量试算'
  if (report.reference_quality_tier === 'fallback') return '原报价在售，当前为备用线路，暂不纳入同量试算'
  return ''
}

// 复购检查使用核对时点仍可选的挂牌。公开行情有短时缓存，价格版本和归属都需匹配。
export function repeatOffers<T extends Offer>(row: BuyerQuote, report: RepeatReport, offers: T[]) {
  const h = report.history
  if (h.model_code !== row.model_code || h.listing !== row.short_code || h.kind !== row.kind ||
    !report.last_paid.request_id || !Number.isFinite(Date.parse(report.last_paid.request_time)) ||
    (report.archived && !row.pinned)) return []
  const active = new Map(report.offers.map(o => [o.listing_id, o]))
  const seen = new Set<string>()
  const duplicates = new Set<string>()
  for (const q of offers) {
    if (seen.has(q.listing_id)) duplicates.add(q.listing_id)
    seen.add(q.listing_id)
  }
  return verifiedOffers(row, offers, q => !!active.get(q.listing_id)?.same_seller).filter(q => {
    const snapshot = active.get(q.listing_id)
    return !duplicates.has(q.listing_id) && snapshot && !!snapshot.price_id && q.price_id === snapshot.price_id &&
      snapshot.seller_ref === q.seller_ref && snapshot.overhead_bearer === q.overhead_bearer && snapshot.source_tag === q.source_tag
  })
}

// 试算已经按总价排序。原报价固定在首位，优先列出不同卖家的同量备选。
export function repeatChoices<T extends { quote: Pick<QuoteRow, 'listing_id' | 'seller_ref'> }>(
  original: string, report: RepeatReport, rows: T[],
) {
  const originalRow = rows.find(r => r.quote.listing_id === original)
  const others = new Set(report.offers.filter(q => !q.same_seller).map(q => q.listing_id))
  const sellers = new Set<string>()
  const distinct: T[] = [], rest: T[] = []
  for (const row of rows) {
    if (row === originalRow) continue
    const seller = row.quote.seller_ref
    if (seller && others.has(row.quote.listing_id) && !sellers.has(seller)) {
      sellers.add(seller)
      distinct.push(row)
    } else rest.push(row)
  }
  return { originalRow, otherSellers: sellers.size, rows: [...(originalRow ? [originalRow] : []), ...distinct, ...rest] }
}

// 金额和笔数相同，补录后的输入、缓存占比仍可能不同。分组顺序按最近请求固定。
export function sameRepeatHistory(old: RepeatReport, fresh: RepeatReport) {
  const a = old.history, b = fresh.history
  return old.repeat_version === fresh.repeat_version && old.reference_price_id === fresh.reference_price_id &&
    old.reference_quality_tier === fresh.reference_quality_tier &&
    old.last_paid.request_id === fresh.last_paid.request_id && old.last_paid.request_time === fresh.last_paid.request_time &&
    old.last_key_id === fresh.last_key_id && old.stream === fresh.stream && old.call_type === fresh.call_type &&
    !b.over_limit && a.from === b.from && a.to === b.to && a.cost_micros === b.cost_micros && a.calls === b.calls &&
    a.groups.length === b.groups.length && a.groups.every((group, i) => {
      const now = b.groups[i]
      return group.input === now.input && group.read === now.read && group.write === now.write &&
        group.output === now.output && group.calls === now.calls
    })
}
