import type { ModelSupply } from '@/api/admin/models'

export const supplyScopes = { all: '全部供给', none: '暂无已验真报价', single: '单一卖家', multiple: '多个卖家', review: '验真待核查' }
export type SupplyScope = keyof typeof supplyScopes

export function supplyScope(row: ModelSupply): 'none' | 'single' | 'multiple' {
  if (row.verified_sellers === 0) return 'none'
  return row.verified_sellers === 1 ? 'single' : 'multiple'
}

export function hasSignal(row: ModelSupply) {
  return row.buyers > 0 || row.watchers > 0
}

// 分母固定为全部启用模型。筛选某一组时不重新计算覆盖率。
export function supplySummary(rows: ModelSupply[]) {
  const multiple = rows.filter(r => supplyScope(r) === 'multiple').length
  const gaps = rows.filter(r => !r.verified_sellers && hasSignal(r)).length
  return { multiple, gaps, coverage: rows.length ? (100 * multiple / rows.length).toFixed(1) + '%' : '—' }
}

// 两类记录可能来自同一账号。优先看有记录、供给少的模型，再分别按扣费和自选排序。
export function supplyOrder(a: ModelSupply, b: ModelSupply) {
  return Number(hasSignal(b)) - Number(hasSignal(a))
    || Math.min(a.verified_sellers, 2) - Math.min(b.verified_sellers, 2)
    || b.buyers - a.buyers || b.watchers - a.watchers
    || a.model_code.localeCompare(b.model_code)
}

export function filterSupply(rows: ModelSupply[], scope: SupplyScope, onlySignal: boolean, search: string) {
  const term = search.trim().toLowerCase()
  return rows.filter(row => (scope === 'all' || supplyScope(row) === scope || (scope === 'review' && row.quotes > row.verified_quotes))
    && (!onlySignal || hasSignal(row))
    && (!term || row.model_code.toLowerCase().includes(term) || row.display_name.toLowerCase().includes(term)))
}

export function reviewLink(row: Pick<ModelSupply, 'model_code'>, tab: 'listed' | 'pending' | 'paused') {
  return { path: '/admin/reviews', query: { tab, model: row.model_code } }
}

export function marketLink(row: Pick<ModelSupply, 'model_code'>) {
  return { name: 'model-detail', params: { modelCode: row.model_code }, query: { view: 'market' } }
}
