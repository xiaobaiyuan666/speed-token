/**
 * 买家侧「卖家 · 分组」展示（5.4）。
 * 报价表、快速购买、模型对比、Playground 的卖家显示同一口径：seller_name（卖家昵称 → 上游平台名 → 资产名），
 * 上游平台的分组挂牌再接「 · 分组名」。报价表按 seller_fold_key 把同一卖家的行放在一起，超过 1 行时可折叠。
 * 本文件只有纯函数（node 单测 tests/seller-group.test.ts）。
 */

/** 卖家显示要用的字段（QuoteRow / PublicListingDetail / TrustReport 的子集；旧缓存可能缺新字段） */
export interface SellerGroupFields {
  asset_name: string
  seller_display_name?: string
  seller_name?: string
  group_name?: string | null
}

/** 卖家名：seller_name → seller_display_name → asset_name */
export function sellerName(q: SellerGroupFields): string {
  return q.seller_name || q.seller_display_name || q.asset_name
}

/** 「卖家名 · 分组名」；非平台挂牌只有卖家名 */
export function sellerGroupLabel(q: SellerGroupFields): string {
  const name = sellerName(q)
  const g = q.group_name?.trim()
  return g ? `${name} · ${g}` : name
}

/** 买家侧标签（正式术语，实施） */
export const SELLER_GROUP_TITLE = '卖家 · 分组'
export const GROUP_NOTE_LABEL = '分组说明（卖家自述）'
export const GROUP_NOTE_HELP = '由卖家自行填写，平台未核实；以验真与实测数据为准。'
/** 暂停原因 upstream_cost 在买家侧的状态文案 */
export const UPSTREAM_COST_PAUSED_TEXT = '卖家调价中，暂停服务'
/** 路由配置「排除卖家」的说明小字 */
export const EXCLUDE_SELLER_HELP = '排除该卖家的全部挂牌（含其全部分组）'

/** 买家侧挂牌状态文案：upstream_cost 暂停给「卖家调价中，暂停服务」，其他暂停为「已暂停」 */
export function buyerPauseText(status: string, pauseReason: string | null | undefined): string {
  if (status !== 'paused') return ''
  return pauseReason === 'upstream_cost' ? UPSTREAM_COST_PAUSED_TEXT : '已暂停'
}

/* ---------------- 报价表按卖家折叠 ---------------- */

export interface FoldableRow {
  short_code: string
  seller_fold_key?: string
}

export function supplyText(row: { listing_count: number; seller_count?: number }) {
  const sellers = row.seller_count == null ? '' : row.seller_count + ' 家 · '
  return sellers + row.listing_count + ' 份报价'
}

/** 旧报价缓存可能没有分组键，无法确定卖家数量时只报份数。 */
export function quoteSupplyText(items: readonly FoldableRow[]) {
  const sellers = items.length && items.every(q => q.seller_fold_key)
    ? new Set(items.map(q => q.seller_fold_key)).size
    : undefined
  return supplyText({ listing_count: items.length, seller_count: sellers })
}

export interface FoldMeta {
  /** 折叠键（旧缓存没有 seller_fold_key 时按短码各自成组） */
  key: string
  /** 本组第一行（当前排序下的第一行；默认排序即最低价一行） */
  head: boolean
  /** 本组行数（筛选后） */
  size: number
  /** 本组当前是否展开 */
  expanded: boolean
  /** 展开时的非第一行 */
  child: boolean
}

export function foldKeyOf(r: FoldableRow): string {
  return r.seller_fold_key || `#${r.short_code}`
}

/**
 * 把同一卖家的行放在一起：组的位置 = 该卖家在 list 里第一次出现的位置，组内保持 list 的顺序。
 * 超过 1 行的组默认只显示第一行（当前排序下最靠前的一行，默认排序即最低价），expanded 里的组显示全部。
 * keep（如当前选中的短码）所在的组即使收起也显示该行，避免选中的挂牌被藏起来。
 */
export function foldBySeller<T extends FoldableRow>(
  list: readonly T[],
  expanded: ReadonlySet<string>,
  keep?: string | null,
): { row: T; meta: FoldMeta }[] {
  const groups = new Map<string, T[]>()
  for (const r of list) {
    const k = foldKeyOf(r)
    const g = groups.get(k)
    if (g) g.push(r)
    else groups.set(k, [r])
  }
  const out: { row: T; meta: FoldMeta }[] = []
  for (const [key, rows] of groups) {
    const open = rows.length > 1 && expanded.has(key)
    rows.forEach((row, i) => {
      if (i > 0 && !open && row.short_code !== keep) return
      out.push({ row, meta: { key, head: i === 0, size: rows.length, expanded: open, child: i > 0 } })
    })
  }
  return out
}

/** 展开 / 收起一组，返回新集合 */
export function toggleFold(expanded: ReadonlySet<string>, key: string): Set<string> {
  const s = new Set(expanded)
  if (s.has(key)) s.delete(key)
  else s.add(key)
  return s
}

/** 第一行上的折叠按钮文案；单行组为空 */
export function foldToggleText(m: FoldMeta): string {
  if (!m.head || m.size <= 1) return ''
  return m.expanded ? '收起同一卖家的其他挂牌' : `展开同一卖家的其他挂牌（${m.size - 1}）`
}
