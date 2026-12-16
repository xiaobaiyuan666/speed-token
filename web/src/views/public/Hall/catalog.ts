import type { MarketCatalogRow } from '@/api/market'

interface ModelFilter {
  q: string
  vendor: string
  origin: string
}

export function matchesModel(row: MarketCatalogRow, f: ModelFilter): boolean {
  if ((f.vendor && row.vendor !== f.vendor) || (f.origin && row.origin !== f.origin)) return false
  const keyword = f.q.trim().toLowerCase()
  return !keyword || [row.model_code, row.display_name, row.vendor].some(value => value?.toLowerCase().includes(keyword))
}

interface CatalogFilter extends ModelFilter {
  watch: boolean
  quality: string
  official: boolean
}

export function shouldSearchCatalog(f: CatalogFilter, maxInMicro: number | null) {
  return !!(f.watch || f.q.trim()) && !f.quality && !f.official && maxInMicro === null
}

export interface CatalogMatch {
  code: string
  model?: MarketCatalogRow
}

/** 仅在搜索或查看自选时补充目录。按未筛选的行情排重，避免筛掉的在售模型重新出现。 */
export function catalogMatches(
  catalog: MarketCatalogRow[], ticker: MarketCatalogRow[], saved: string[],
  f: CatalogFilter, maxInMicro: number | null,
): CatalogMatch[] {
  if (!shouldSearchCatalog(f, maxInMicro)) return []
  const keyword = f.q.trim().toLowerCase()
  const listed = new Set(ticker.map(row => row.model_code))
  if (f.watch) {
    const byCode = new Map(catalog.map(row => [row.model_code, row]))
    return saved.filter(code => {
      if (listed.has(code)) return false
      const model = byCode.get(code)
      // 已停用的自选仍可移除，不提供失效的详情链接。
      return model ? matchesModel(model, f) : !f.vendor && !f.origin && code.toLowerCase().includes(keyword)
    }).map(code => ({ code, model: byCode.get(code) }))
  }
  return catalog.filter(row => !listed.has(row.model_code) && matchesModel(row, f))
    .sort((a, b) => Number(b.model_code.toLowerCase() === keyword) - Number(a.model_code.toLowerCase() === keyword))
    .map(model => ({ code: model.model_code, model }))
}
