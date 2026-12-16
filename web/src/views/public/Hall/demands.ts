import type { BuyerDemand, DemandAlternative, DemandInput, DemandOffer } from '../../../api/console/buy-demands'
import type { CallLog } from '../../../api/console/usage'
import type { QuoteRow } from '../../../api/market'

// 输入与小数部分分开换算，避免浮点数直接乘百万导致上限少一微元。
function toMicros(raw: string) {
  const value = raw.trim().replace(/^\./, '0.')
  if (!/^\d+(\.\d{0,6})?$/.test(value)) return null
  const [whole, fraction = ''] = value.split('.')
  const micros = Number(whole + fraction.padEnd(6, '0'))
  return micros > 0 && micros <= 1_000_000_000_000 ? micros : null
}

export function demandInput(model: string, kind: BuyerDemand['kind'], input: string, output: string): DemandInput | null {
  const maxIn = toMicros(input)
  const maxOut = kind === 'chat' ? toMicros(output) : 0
  if (!model || maxIn == null || maxOut == null) return null
  return { model_code: model, max_in_micros_per_m: maxIn, max_out_micros_per_m: maxOut }
}

type Quote = Pick<QuoteRow, 'short_code' | 'seller_ref' | 'price_in_micros_per_m' | 'price_out_micros_per_m' |
  'mine' | 'can_buy' | 'overhead_bearer' | 'verify_status'>

export function offerSummary(d: BuyerDemand) {
  if (d.state !== 'open') return `${d.offers.length} 家响应`
  if (!d.offers.length) return '等待卖家响应'
  const valid = d.offers.filter(o => o.active).length
  if (valid) return `${valid} / ${d.offers.length} 家报价有效`
  return d.offers.length === 1 ? '报价已失效' : `${d.offers.length} 家报价均已失效`
}

export function inactiveText(offer: DemandOffer) {
  switch (offer.inactive_reason) {
    case 'price_changed': return '原价已失效'
    case 'paused': return '挂牌已停售'
    case 'ended': return '需求已结束'
    default: return '供给暂不可用'
  }
}

type AlternativeQuote = Quote & Pick<QuoteRow, 'model_param' | 'price_cache_read_micros_per_m' | 'price_cache_write_micros_per_m' | 'cache_supported'>

// 市场在售价和卖家响应分开展示。缓存行情只补充品质等信息，单价须与服务端复核过的在售价一致。
export function comparableAlternatives<T extends AlternativeQuote>(d: BuyerDemand, quotes: readonly T[]) {
  if (d.state !== 'open' || !d.alternatives) return []
  const unique = new Map<string, T | null>()
  for (const q of quotes) unique.set(q.short_code, unique.has(q.short_code) ? null : q)
  const rows: T[] = []
  for (const a of d.alternatives.items) {
    const q = unique.get(a.short_code)
    if (!q || q.mine || !q.can_buy || q.verify_status !== 'verified' || q.overhead_bearer !== 'seller' ||
        q.model_param !== d.model_code + '@' + a.short_code || !a.seller_ref || q.seller_ref !== a.seller_ref ||
        q.price_in_micros_per_m !== a.price_in_micros_per_m || a.price_in_micros_per_m > d.max_in_micros_per_m ||
        q.price_out_micros_per_m !== a.price_out_micros_per_m || (d.kind === 'chat' && a.price_out_micros_per_m > d.max_out_micros_per_m) ||
        q.cache_supported !== (a.price_cache_read_micros_per_m != null) ||
        q.price_cache_read_micros_per_m !== a.price_cache_read_micros_per_m ||
        q.price_cache_write_micros_per_m !== a.price_cache_write_micros_per_m ||
        d.offers.some(o => o.active && o.short_code === a.short_code)) continue
    rows.push(q)
  }
  return rows
}

export function sameAlternative(a: DemandAlternative, b?: DemandAlternative) {
  return !!b && !!a.effective_from && a.effective_from === b.effective_from && a.seller_ref === b.seller_ref &&
    a.short_code === b.short_code && a.price_in_micros_per_m === b.price_in_micros_per_m &&
    a.price_out_micros_per_m === b.price_out_micros_per_m &&
    a.price_cache_read_micros_per_m === b.price_cache_read_micros_per_m &&
    a.price_cache_write_micros_per_m === b.price_cache_write_micros_per_m
}

// 响应绑定卖家提交的报价版本。即使同一短码又降价，也必须回到新响应确认。
export function offerIssue(current: BuyerDemand, selected: DemandOffer, quotes: readonly Quote[]): string {
  if (current.state !== 'open') return '需求已结束，请重新发布。'
  const offer = current.offers.find(item => item.id === selected.id && item.short_code === selected.short_code)
  const chat = current.kind === 'chat'
  if (!selected.active || !offer?.active || offer.seller_ref !== selected.seller_ref ||
      offer.price_in_micros_per_m !== selected.price_in_micros_per_m ||
      (chat && offer.price_out_micros_per_m !== selected.price_out_micros_per_m) ||
      offer.price_in_micros_per_m > current.max_in_micros_per_m ||
      (chat && offer.price_out_micros_per_m > current.max_out_micros_per_m)) return '原报价已变更或失效，请查看最新响应。'
  const matching = quotes.filter(row => row.short_code === offer.short_code)
  const quote = matching[0]
  if (matching.length !== 1 || !quote?.can_buy || quote.mine || quote.verify_status !== 'verified' || quote.overhead_bearer === 'buyer' ||
      (quote.seller_ref && offer.seller_ref && quote.seller_ref !== offer.seller_ref) ||
      quote.price_in_micros_per_m !== offer.price_in_micros_per_m ||
      (chat && quote.price_out_micros_per_m !== offer.price_out_micros_per_m)) return '行情与响应不一致，请稍后刷新。'
  return ''
}

// 保留行情的完整定价与实测字段，只让当前需求中仍有效的响应参与排名。
export function comparableOffers<T extends Quote & Pick<QuoteRow, 'model_param'>>(d: BuyerDemand, quotes: readonly T[]) {
  const rows: T[] = []
  for (const offer of d.offers) {
    if (offerIssue(d, offer, quotes)) continue
    const row = quotes.find(q => q.short_code === offer.short_code)
    if (row?.model_param === d.model_code + '@' + offer.short_code) rows.push(row)
  }
  return rows
}

type Log = Pick<CallLog, 'model_code' | 'call_type' | 'billing_state' | 'success' | 'usage_source'>
export function matchesUsage(d: Pick<BuyerDemand, 'model_code' | 'kind'>, row: Log) {
  if (d.model_code !== row.model_code || !row.success) return false
  const billed = (row.billing_state === 'charged' && row.usage_source === 'upstream') ||
    (row.billing_state === 'charged_platform' && row.usage_source === 'platform')
  if (!billed) return false
  if (d.kind === 'chat') return ['chat', 'messages', 'responses'].includes(row.call_type)
  return row.call_type === (d.kind === 'embedding' ? 'embeddings' : 'rerank')
}
