/**
 * 总览「交易感」口径：较官方参考价省下多少。
 * 后端给 ref_cost（按官方参考价估算的同量成本，只算计费成功且模型有参考价的调用）与 ref_base（这批调用的实付）；
 * 省下 = ref_cost − ref_base，比例 = 省下 ÷ ref_cost。为负时如实写「多付」，不隐藏。
 * 用词照「官方参考价」，不写「官方价」；不用「最低」「最省」等绝对化说法。
 */
import { formatMoney } from '@/utils/format'
import { savingPpmText } from '@/utils/discount'

export interface Saving {
  /** 省下的微元（负 = 多付） */
  saved: number
  /** 省下占参考成本的 ppm（负 = 多付）；参考成本为 0 时 null */
  ppm: number | null
}

export function savingOf(refCost: number | null | undefined, paid: number | null | undefined): Saving | null {
  if (refCost == null || paid == null || refCost <= 0) return null
  const saved = refCost - paid
  return { saved, ppm: Math.round((saved / refCost) * 1_000_000) }
}

/**
 * 「3.3 折」「多付 5%」「持平」（全站比价写法统一为「X 折」）。
 * 折扣 = 实付 ÷ 官方参考价估算 × 10，向上取整到 0.1 折（与 utils/discount.ts 同口径，不比实际更优惠）；
 * 低于 1 折视为参考价待复核（TR-41），不显示；不到 1% 的差写「持平」；没有可比的为空串。
 */
export function savingPctText(s: Saving | null): string {
  return s ? savingPpmText(s.ppm) : ''
}

/** 「¥318.20」或「多付 ¥12.00」 */
export function savingMoneyText(s: Saving | null): string {
  if (!s) return '—'
  return s.saved >= 0 ? formatMoney(s.saved) : `多付 ${formatMoney(-s.saved)}`
}

export const SAVING_HELP =
  '节省金额 = 按官方参考价估算的费用 − 实付金额。仅统计计费成功的调用，结果仅供参考。'

/** 来源标签文字：自营优先 */
export function sourceText(selfOperated: boolean, source: string | null | undefined): string {
  if (selfOperated) return '自营'
  if (source === 'official') return '官方直连'
  if (source === 'relay') return '中转'
  return ''
}
