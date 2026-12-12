/**
 * 勾选的请求属于多个卖家时按卖家自动分组，一次确认为每个卖家各建一笔争议（共用理由与证据）。
 * 分组键优先用 seller_id；旧接口没有时退回卖家展示名（展示名相同的不同卖家会被后端拒，结果里逐笔显示原因）。
 */
export interface GroupTarget {
  request_id: string
  seller_id?: string | null
  seller_name?: string | null
  cost_micros?: number
}

export interface SellerGroup<T extends GroupTarget> {
  key: string
  seller: string
  targets: T[]
  total: number
}

/** 一笔争议最多 50 个请求（后端 maxRequestIDs）；同一卖家超过的按 50 个一组拆开 */
export const MAX_PER_DISPUTE = 50

export function groupBySeller<T extends GroupTarget>(targets: T[]): SellerGroup<T>[] {
  const m = new Map<string, SellerGroup<T>>()
  for (const t of targets) {
    const key = t.seller_id || (t.seller_name ? `name:${t.seller_name}` : 'unknown')
    let g = m.get(key)
    if (!g) {
      g = { key, seller: t.seller_name || '未知卖家', targets: [], total: 0 }
      m.set(key, g)
    }
    g.targets.push(t)
    g.total += t.cost_micros ?? 0
  }
  const out: SellerGroup<T>[] = []
  for (const g of m.values()) {
    if (g.targets.length <= MAX_PER_DISPUTE) {
      out.push(g)
      continue
    }
    for (let i = 0; i < g.targets.length; i += MAX_PER_DISPUTE) {
      const part = g.targets.slice(i, i + MAX_PER_DISPUTE)
      out.push({ key: `${g.key}#${i / MAX_PER_DISPUTE}`, seller: g.seller, targets: part, total: part.reduce((s, t) => s + (t.cost_micros ?? 0), 0) })
    }
  }
  return out
}
