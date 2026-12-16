/* 卖家中心的子页面与菜单映射。匹配时同时检查路径和相关查询参数。 */
import type { MenuItem } from './menus'

/** 分栏里的一项：path 是点了去的地址；match 是算作这一项的地址前缀（缺省 [path]） */
export interface SectionTab extends Omit<MenuItem, 'icon'> {
  match?: string[]
  /**
   * 地址参数也要对上才算这一项（/sell/grade?tab=appeals 算「争议与申诉 › 质量申诉」，不带参数的 /sell/grade 仍算「我的等级」）。
   * 点这一项时也带上这些参数。
   */
  query?: Record<string, string>
  /** 只给企业实名（「成为平台供应商」：个人卖家办不了） */
  enterpriseOnly?: boolean
  /** 平台自营身份下不显示 */
  hideSelfOperated?: boolean
}

export interface Section {
  /** 侧栏里高亮的菜单 */
  menu: string
  tabs: SectionTab[]
}

/** 地址参数（只用到字符串值） */
export type QueryLike = Record<string, unknown>

/**
 * 卖家中心的分栏：同一菜单下的几个页面，在内容区顶部显示成一排分栏，页面和地址都不变。
 * 只剩一项能显示时不显示分栏。
 */
export const SELLER_SECTIONS: Section[] = [
  {
    menu: '/sell/listings',
    // 上架资产、资产详情、编辑资产都算「我的挂牌」，不另显示分栏（上架入口在我的挂牌页头）
    tabs: [
      { path: '/sell/listings', title: '我的挂牌', sellGated: true, match: ['/sell/listings', '/sell/new', '/sell/assets/'] },
      { path: '/sell/platforms', title: '上游平台', sellGated: true, match: ['/sell/platforms'] },
    ],
  },
  {
    menu: '/sell/statements',
    tabs: [
      { path: '/sell/statements', title: '收入与结算', sellGated: true, match: ['/sell/statements', '/sell/income'] },
      { path: '/sell/quality', title: '成交明细', sellGated: true, query: { tab: 'logs' } },
      // 平台采购（采购单、质量扣款、采购对账单）是收入的一种，从「卖家资料」移到这里，地址不变
      { path: '/sell/purchase-orders', title: '平台采购', sellGated: true, supplier: 'only', match: ['/sell/purchase-orders', '/sell/po-'] },
    ],
  },
  {
    menu: '/sell/quality',
    tabs: [
      { path: '/sell/quality', title: '质量报告', sellGated: true },
      { path: '/sell/grade', title: '我的等级', sellGated: true },
      { path: '/sell/analytics', title: '经营分析', sellGated: true },
    ],
  },
  {
    // 第二步：菜单「争议」改「争议与申诉」，四处申诉入口归到这一栏（原地址照常可用）
    menu: '/sell/disputes',
    tabs: [
      { path: '/sell/disputes', title: '收到的争议', sellGated: true, badge: 'disputes' },
      // 认定程序：只在有过记录时显示（stores/seller-todos hasCases），带待申诉角标
      { path: '/sell/cases', title: '认定程序', onlyWith: 'cases', badge: 'cases' },
      // 对验真、抽检、成功率、等级等结论的申诉：页面仍是「我的等级」的「我的申诉」页签
      { path: '/sell/grade', title: '质量申诉', sellGated: true, query: { tab: 'appeals' } },
      // 对系统自动结论（自动驳回、自动暂停等）申请人工复核：与「账号 › 人工复核申请」同一份内容
      { path: '/sell/auto-reviews', title: '人工复核申请' },
    ],
  },
  {
    menu: '/sell/profile',
    tabs: [
      { path: '/sell/profile', title: '卖家资料' },
      { path: '/sell/supplier', title: '成为平台供应商', sellGated: true, supplier: 'not', enterpriseOnly: true, hideSelfOperated: true },
      { path: '/sell/supplier', title: '供应商资料', sellGated: true, supplier: 'only' },
    ],
  },
]

const pathMatches = (t: SectionTab, path: string) =>
  (t.match ?? [t.path]).some((m) => (m.endsWith('/') || m.endsWith('-') ? path.startsWith(m) : path === m || path.startsWith(m + '/')))

const queryMatches = (t: SectionTab, query: QueryLike) => !!t.query && Object.entries(t.query).every(([k, v]) => query[k] === v)

/**
 * 当前地址属于哪个分栏、哪一项（不属于任何分栏返回 null）。
 * 带参数的项（query）参数对上时优先；参数对不上时不算这一项。
 * 同一地址可能对应两项（/sell/supplier：非供应商是「成为平台供应商」，供应商是「供应商资料」），按 isSupplier 选对的那一项。
 */
export function sectionOf(path: string, isSupplier = false, query: QueryLike = {}): { section: Section; tab: SectionTab } | null {
  for (const section of SELLER_SECTIONS) {
    const tab = section.tabs.find((t) => t.query && pathMatches(t, path) && queryMatches(t, query))
    if (tab) return { section, tab }
  }
  for (const section of SELLER_SECTIONS) {
    const hits = section.tabs.filter((t) => !t.query && pathMatches(t, path))
    if (!hits.length) continue
    const tab = hits.find((t) => !t.supplier || (t.supplier === 'only') === isSupplier) ?? hits[0]
    return { section, tab }
  }
  return null
}

/** 卖家中心侧栏该高亮哪个菜单：属于分栏的按分栏，其余照路由 meta.menu 或地址 */
export function sellerMenuOf(path: string, metaMenu?: string, query: QueryLike = {}): string {
  return sectionOf(path, false, query)?.section.menu ?? metaMenu ?? path
}

/** 分栏里的一项在当前身份下能不能显示（当前页总会显示，由 SectionTabs 另判） */
export function tabVisible(t: SectionTab, ctx: { isSupplier: boolean; hasCases: boolean; kycLevel: number; selfOperated: boolean }): boolean {
  if (t.supplier && (t.supplier === 'only') !== ctx.isSupplier) return false
  if (t.onlyWith === 'cases' && !ctx.hasCases) return false
  if (t.enterpriseOnly && ctx.kycLevel !== 2) return false
  if (t.hideSelfOperated && ctx.selfOperated) return false
  return true
}
