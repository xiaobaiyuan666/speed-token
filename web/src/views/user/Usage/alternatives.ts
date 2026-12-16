import type { AlternativeReport, UnavailableListing } from '../../../api/console/usage-compare'
import type { QuoteRow } from '../../../api/market'

export const reasonLabel: Record<UnavailableListing['reason'], string> = {
  paused: '已暂停', delisted: '已下架', unverified: '验真待确认', unpriced: '暂无生效价格', offline: '已停止供应',
}

export function originIssue(source: UnavailableListing, report: AlternativeReport) {
  const current = report.items[0]
  if (report.items.length !== 1 || current?.short_code !== source.short_code || current.model_code !== source.model_code ||
    current.reason !== source.reason || current.seller_fold_key !== source.seller_fold_key ||
    current.calls !== source.calls || current.last_used !== source.last_used)
    return '原报价状态或近期使用记录已变更，请返回总览刷新。'
  return ''
}

type Seller = Pick<QuoteRow, 'seller_fold_key'>
type Offer = Seller & Pick<QuoteRow, 'short_code' | 'mine' | 'can_buy' | 'quality_tier' | 'verify_status'>

export function sellerRelation(source: UnavailableListing, q: Seller) {
  if (!source.seller_fold_key || !q.seller_fold_key) return '卖家待确认'
  return q.seller_fold_key === source.seller_fold_key ? '同一卖家' : '其他卖家'
}

export function eligibleAlternatives<T extends Offer>(source: UnavailableListing, report: AlternativeReport, offers: T[]) {
  if (originIssue(source, report)) return []
  const current = new Set(report.eligible)
  return offers.filter(q => current.has(q.short_code) && q.short_code !== source.short_code && !q.mine && q.can_buy &&
    q.verify_status === 'verified' && q.quality_tier === 'normal')
}

// 比价已按总价升序排列。同组保留原顺序，缺失卖家标识时不能推断是其他卖家。
export function preferPeers<T extends { quote: Seller }>(source: UnavailableListing, rows: T[]) {
  return rows.slice().sort((a, b) => Number(sellerRelation(source, b.quote) === '其他卖家') -
    Number(sellerRelation(source, a.quote) === '其他卖家'))
}
