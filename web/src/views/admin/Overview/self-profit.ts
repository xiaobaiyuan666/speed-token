/**
 * 经营数据卡片的自营毛利与服务费卡：纯函数，不依赖 Vue 与接口，便于 node --test（tests/ux2-supply.test.ts）。
 * - 「平台服务费」只来自第三方成交：区间内没有第三方成交（third_party_gross_micros = 0）时不显示这张卡；
 * - 「自营毛利」= 自营成交额 − 按挂牌成本算出的上游成本：区间内有自营成交时显示，脚注写毛利率，悬停写算法与未计入的成交额。
 * - 成本已知的成交额为 0（自营挂牌成本全部未知）时金额显示「—」（不是 ¥0.00），悬停按原因说明成本未知；
 *   没有生效的平台默认服务费率时另提示（自营挂牌已按 0 费率计算成本）。
 */
import type { AdminOverviewCards } from '../../../api/admin/overview'

type Cards = Pick<AdminOverviewCards, 'third_party_gross_micros'> &
  Partial<Pick<AdminOverviewCards, 'self_gross_micros' | 'self_costed_gross_micros' | 'self_cost_micros' | 'self_profit_micros' | 'self_margin_ppm' | 'self_cost_unknown_gross_micros' | 'self_cost_unknown_by_reason' | 'self_no_fee_rule'>>

/** 是否显示「平台服务费」卡：有第三方成交才显示（金额为 null 时由调用方按无权限处理） */
export const showFeeCard = (c: Cards): boolean => (c.third_party_gross_micros ?? 0) > 0

/** 是否显示「自营毛利」卡：后端给了字段且区间内有自营成交 */
export const showSelfProfit = (c: Cards): boolean => c.self_profit_micros !== undefined && c.self_profit_micros !== null && (c.self_gross_micros ?? 0) > 0

/** 毛利率文字：12.5%；算不出（成本都未知）为「—」 */
export function marginPct(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined) return '—'
  return `${(ppm / 10_000).toFixed(1)}%`
}

/** 成本是否全部未知（成本已知的成交额为 0）：金额显示「—」 */
export const selfCostAllUnknown = (c: Cards): boolean => (c.self_costed_gross_micros ?? 0) <= 0

/** 卡片金额：成本全部未知时为 null（Money 显示「—」） */
export const selfProfitValue = (c: Cards): number | null => (selfCostAllUnknown(c) ? null : c.self_profit_micros ?? null)

/** 卡片脚注 */
export function selfProfitFoot(c: Cards): string {
  if (selfCostAllUnknown(c)) return '成本未知，暂无法计算'
  return `毛利率 ${marginPct(c.self_margin_ppm)}`
}

const UNKNOWN_REASON_TEXT: Record<'not_upstream' | 'po_item' | 'no_basis', string> = {
  not_upstream: '挂牌不属于上游平台',
  po_item: '平台采购挂牌',
  no_basis: '模型没有成本基准价',
}

/** 成本未知的原因；后端给了分列时带金额，否则列出全部可能原因 */
function unknownReasons(c: Cards, yuan: (micros: number) => string): string {
  const by = c.self_cost_unknown_by_reason
  if (by) {
    const xs = (Object.keys(UNKNOWN_REASON_TEXT) as (keyof typeof UNKNOWN_REASON_TEXT)[])
      .filter((k) => (by[k] ?? 0) > 0)
      .map((k) => `${UNKNOWN_REASON_TEXT[k]} ${yuan(by[k] ?? 0)}`)
    if (xs.length) return xs.join('；')
  }
  return Object.values(UNKNOWN_REASON_TEXT).join('、')
}

/** 悬停说明；yuan 把微元格式成「¥1,234.00」 */
export function selfProfitTip(c: Cards, yuan: (micros: number) => string): string {
  const parts: string[] = []
  if (selfCostAllUnknown(c)) {
    parts.push(`自营成交额 ${yuan(c.self_gross_micros ?? 0)} 的挂牌成本都未知（${unknownReasons(c, yuan)}），暂无法计算毛利。`)
  } else {
    parts.push(`自营成交额 ${yuan(c.self_costed_gross_micros ?? 0)} − 上游成本 ${yuan(c.self_cost_micros ?? 0)}（按挂牌当前成本单价估算），毛利率 ${marginPct(c.self_margin_ppm)}。`)
    if ((c.self_cost_unknown_gross_micros ?? 0) > 0) {
      parts.push(`另有自营成交额 ${yuan(c.self_cost_unknown_gross_micros ?? 0)} 的挂牌成本未知（${unknownReasons(c, yuan)}），未计入毛利。`)
    }
  }
  if (c.self_no_fee_rule) parts.push('当前没有生效的平台默认服务费率（模型与价格 › 服务费率），自营挂牌已按 0 费率计算成本。')
  return parts.join('')
}
