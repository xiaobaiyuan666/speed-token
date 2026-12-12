/**
 * 「只用官方直连」相关的纯逻辑（node --test 直接引用，只引类型）。
 * 全站有没有官方直连挂牌用行情表 GET /api/market/ticker 已有的 official_count 判断（composables/official.ts）。
 */
import type { Ticker } from '@/api/market'

export const NO_OFFICIAL_TEXT = '当前暂无官方直连挂牌'

/** 行情表里官方直连挂牌数：优先 summary.official_count，旧接口没有时按各模型相加；读不到返回 null */
export function officialListingCount(t: Pick<Ticker, 'summary' | 'items'> | null | undefined): number | null {
  if (!t) return null
  const n = t.summary?.official_count
  if (typeof n === 'number') return n
  if (!Array.isArray(t.items)) return null
  return t.items.reduce((s, r) => s + (r.official_count || 0), 0)
}

/**
 * 「只用官方直连」开关能不能打开：全站没有官方直连挂牌时置灰；已经开着的不置灰（要能关掉）。
 * none 为 false（有挂牌或读不到）时不挡。
 */
export function officialSwitchDisabled(on: boolean, none: boolean): boolean {
  return none && !on
}
