import type { OverviewListing } from '@/api/console/overview'
import type { QualityItem } from '@/api/console/sell-reports'
import type { QuoteRow } from '@/api/market'

/** 概览只比较行情的综合单价。逐条报价的总价与差额由市场试算计算。 */
export interface Verdict {
  text: string
  tone: 'ok' | 'warn' | 'flat' | 'none'
}

export function priceVerdict(
  mine: { in: number; out: number; shortCode?: string | null },
  market: { in: number | null; out: number | null; listing?: string | null; sellerCount?: number } | null,
  w: { in: number; out: number },
): Verdict {
  if (market?.sellerCount === 1) return { text: '仅 1 家在售', tone: 'none' }
  if (!market || market.in == null || market.out == null) return { text: '—', tone: 'none' }
  const minC = market.in * w.in + market.out * w.out
  const myC = mine.in * w.in + mine.out * w.out
  // 行情和卖家挂牌分别读取。价格刚变更时，避免把不一致的快照报成持平。
  if (myC < minC || (mine.shortCode && market.listing === mine.shortCode && myC !== minC)) return { text: '—', tone: 'none' }
  if (mine.shortCode && market.listing === mine.shortCode) return { text: '最低价 ✓', tone: 'ok' }
  if (myC === minC) return { text: '和最低价持平', tone: 'flat' }
  if (minC === 0) return { text: '高于最低价', tone: 'warn' }
  const pct = Math.floor(((myC - minC) / minC) * 100 + 1e-9)
  return pct < 1 ? { text: '高出不到 1%', tone: 'flat' } : { text: `比最低贵 ${pct}%`, tone: 'warn' }
}

export interface ListedOffer {
  id: string
  short: string
  model: string
  name: string
  asset?: string
  price: OverviewListing['price']
}

type OfferFields = 'status' | 'asset_id' | 'asset_name' | 'short_code' | 'model_code'
type OverviewOffer = Pick<OverviewListing, OfferFields | 'id' | 'price'>
type ReportOffer = Pick<QualityItem, OfferFields | 'listing_id'>

// 概览只拉一页挂牌。质量报告覆盖全部在售挂牌，管理入口也按它标出的自有资产生成。
export function listedOffers(listings: OverviewOffer[], report: ReportOffer[] | undefined, selfOperated: boolean): ListedOffer[] {
  if (!report?.length) {
    return listings.filter(l => l.status === 'listed' && l.short_code).map(l => ({
      id: l.id, short: l.short_code!, model: l.model_code, name: l.asset_name,
      asset: selfOperated ? undefined : l.asset_id, price: l.price,
    }))
  }
  const page = new Map(listings.map(l => [l.id, l]))
  return report.filter(q => q.status === 'listed' && q.short_code).map(q => {
    const l = page.get(q.listing_id)
    return {
      id: q.listing_id, short: q.short_code, model: q.model_code, name: q.asset_name,
      asset: q.asset_id,
      price: l?.status === 'listed' && l.short_code === q.short_code && l.model_code === q.model_code ? l.price : null,
    }
  })
}

type Comparable = Pick<QuoteRow, 'listing_id' | 'short_code' | 'model_param' | 'mine' | 'can_buy' | 'seller_fold_key'>

// 按短码与挂牌 ID 双重核对。仅排除被比的一条会把同卖家分组当作竞争对手。
export function comparisonPool<T extends Comparable>(offers: ListedOffer[], target: ListedOffer, rows: T[]) {
  const mine = rows.find(r => r.listing_id === target.id && r.short_code === target.short &&
    r.model_param === target.model + '@' + target.short && r.mine === true)
  if (!mine) return null
  const ids = new Set(offers.map(o => o.id))
  const peers = rows.filter(q =>
    q.mine === false && q.can_buy && !ids.has(q.listing_id) && q.model_param === target.model + '@' + q.short_code &&
    (!mine.seller_fold_key || q.seller_fold_key !== mine.seller_fold_key))
  return { mine, peers }
}

export function positionTarget(o: ListedOffer) {
  return o.asset ? { path: '/sell/assets/' + encodeURIComponent(o.asset), query: { listing_id: o.id, action: 'price' } } : null
}
