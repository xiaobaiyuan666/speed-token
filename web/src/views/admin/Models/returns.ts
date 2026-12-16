import type { ModelReturns } from '../../../api/market-returns'

export const returnScopes = {
  all: '全部模型',
  missed: '有未复购买家',
  changed: '仅在其他卖家复购',
  unresolved: '失败后未成交',
  small: '样本较少',
} as const
export type ReturnScope = keyof typeof returnScopes

export const smallSample = (buyers: number) => buyers > 0 && buyers < 5

// 同一个买家可能多次成交，按回到原挂牌、原卖家、其他卖家的顺序归入唯一一组。
export function returnGroups(row: ModelReturns) {
  return {
    original: row.same_listing,
    alternative: row.same_seller - row.same_listing,
    changed: row.returned - row.same_seller,
    missed: row.buyers - row.returned,
    unresolved: row.interrupted - row.recovered,
  }
}

export function returnRows(rows: ModelReturns[], scope: ReturnScope, search: string) {
  const term = search.trim().toLowerCase()
  return rows.filter(r => !term || r.model_code.toLowerCase().includes(term) || r.display_name.toLowerCase().includes(term))
    .map(r => ({ ...r, ...returnGroups(r) }))
    .filter(r => scope === 'all' || (scope === 'small' ? smallSample(r.buyers) || smallSample(r.interrupted) : r[scope] > 0))
    .sort((a, b) => {
      const key = scope === 'all' || scope === 'small' ? 'buyers' : scope
      return b[key] - a[key] || b.buyers - a.buyers || b.interrupted - a.interrupted || a.model_code.localeCompare(b.model_code)
    })
}
