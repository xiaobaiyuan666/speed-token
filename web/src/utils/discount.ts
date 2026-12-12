/**
 * 「X 折」：全站与官方参考价比较时的统一写法，代替原「省 N%」。
 *
 * 折扣 = 比价综合单价 ÷ 官方参考价综合单价 × 10，保留 1 位小数，**向上取整**（3.21 → 3.3 折）：
 * 与「省 x%」向下取整同方向，显示的折扣不会比实际更优惠。不低于官方价（向上取整后 ≥ 10 折）、没有参考价时不显示；最低 0.1 折。
 * 后端行情表、模型详情、报价表、实时价格页都直接给 discount_tenths（单位 0.1 折，口径同此处，server/internal/market/price_hourly.go）；
 * 旧缓存没有这个字段时，用 save_vs_ref_ppm 换算（省的比例向下取整过，换算出来的折扣只会偏高、不会偏低）。
 * 页面另要求参考价有来源、采集日期与汇率依据（utils/legal.ts refPriceBasis）才显示折扣和划线价。
 */

export interface CompositeWeights {
  in: number
  out: number
}

export const DEFAULT_WEIGHTS: CompositeWeights = { in: 3, out: 1 }

/** 综合单价（与后端 Weights.Composite 同口径：四舍五入到整数微元） */
export function compositeOf(priceIn: number, priceOut: number, w: CompositeWeights = DEFAULT_WEIGHTS): number {
  const den = w.in + w.out
  if (!(den > 0)) return 0
  return Math.floor((w.in * priceIn + w.out * priceOut + Math.floor(den / 2)) / den)
}

/** 由官方参考综合价与比价综合单价算折扣（0.1 折）；不显示时 null */
export function discountFromComposite(refComposite: number, cmpComposite: number): number | null {
  if (!(refComposite > 0) || !(cmpComposite >= 0) || !Number.isFinite(cmpComposite)) return null
  // 整数运算向上取整，避免 0.32 × 100 这类浮点误差
  const v = Math.floor((cmpComposite * 100 + refComposite - 1) / refComposite)
  if (v >= 100) return null
  return Math.max(v, 1)
}

/** 由一对参考价与一对实际价算折扣（0.1 折）；参考价任一项为 0 时 null */
export function discountTenths(
  refIn: number | null | undefined,
  refOut: number | null | undefined,
  priceIn: number | null | undefined,
  priceOut: number | null | undefined,
  w: CompositeWeights = DEFAULT_WEIGHTS,
): number | null {
  if (!refIn || !refOut || refIn <= 0 || refOut <= 0) return null
  if (priceIn == null || priceOut == null) return null
  return discountFromComposite(compositeOf(refIn, refOut, w), compositeOf(priceIn, priceOut, w))
}

/** 旧接口只给 save_vs_ref_ppm 时的换算：折扣 = (1 − 省的比例) × 100，向上取整 */
export function discountFromSavePpm(ppm: number | null | undefined): number | null {
  if (ppm == null || !(ppm > 0) || ppm > 1_000_000) return null
  return discountFromComposite(1_000_000, 1_000_000 - ppm)
}

/** 行（ticker / 报价行 / 卡片）上的折扣：优先 discount_tenths，字段缺省（旧缓存）时回退到 save_vs_ref_ppm */
export function rowDiscount(row: { discount_tenths?: number | null; save_vs_ref_ppm?: number | null } | null | undefined): number | null {
  if (!row) return null
  const t = row.discount_tenths
  if (typeof t === 'number') return t >= 1 && t < 100 ? Math.floor(t) : null
  // 后端给了 null（明确不显示）就不回退；只有字段缺省（旧缓存）才按省的比例换算
  if (t === null) return null
  return discountFromSavePpm(row.save_vs_ref_ppm)
}

/** 32 →「3.2 折」，30 →「3 折」；null / 不合法 → 空串（页面不显示，或显示「—」） */
export function discountText(tenths: number | null | undefined): string {
  if (tenths == null || !Number.isFinite(tenths) || tenths < 1 || tenths >= 100) return ''
  const t = Math.floor(tenths)
  return t % 10 === 0 ? `${t / 10} 折` : `${Math.floor(t / 10)}.${t % 10} 折`
}

/**
 * 参考价复核线：折扣低于 1 折（10 = 1 折）多半是官方参考价填错（像虚标原价），
 * 管理员核对并改正参考价之前，页面不显示折扣角标和划线价。「X 折」本身的算法与 4 位小数显示口径不变。
 */
export const REF_REVIEW_BELOW_TENTHS = 10

/** 折扣低于复核线时 true：此时把参考价当作「待人工复核」，不拿来展示和比较 */
export function needsRefReview(tenths: number | null | undefined): boolean {
  return tenths != null && Number.isFinite(tenths) && tenths < REF_REVIEW_BELOW_TENTHS
}

/** 悬停说明（与「X 折」角标、列标题同用） */
export const DISCOUNT_HELP =
  '折扣 = 在售价格的综合单价 ÷ 官方参考价的综合单价 × 10，保留 1 位小数（向上取整）；不低于官方参考价时不显示；低于 1 折的需人工复核参考价，复核前不显示。综合单价按输入价、输出价加权（与排序口径相同），附加提示词由买家承担的渠道含每次附加费用。'

/**
 * 买家自己账单上的比价（用量明细、总览）：ppm = 较官方参考价估算省下的比例（负 = 多付）。
 * 省的写「X 折」（同 discountFromSavePpm 口径）；低于 1 折视为参考价待复核（TR-41），不显示；
 * 差不到 1% 写「持平」，多付写「多付 N%」；没有可比的为空串。
 */
export function savingPpmText(ppm: number | null | undefined): string {
  if (ppm == null || !Number.isFinite(ppm)) return ''
  const pct = Math.floor(Math.abs(ppm) / 10_000)
  if (pct < 1) return '持平'
  if (ppm < 0) return `多付 ${pct}%`
  const t = discountFromSavePpm(ppm)
  return needsRefReview(t) ? '' : discountText(t)
}
