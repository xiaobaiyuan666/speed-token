/**
 * 挂牌列表「最近抽检」列的文案：后端 last_sample 给结论与计量偏差（V4，已扣除附加提示词的口径）。
 * 纯函数，web/tests/admin-sample.test.ts 覆盖。
 */

export interface LastSampleLike {
  verdict: string
  in_deviation_ppm: number | null
  out_deviation_ppm: number | null
}

/** 带符号的偏差百分比：12000 → +1.2%，-5000 → -0.5%，0 → 0%，空 → — */
export function deviationPct(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined || !Number.isFinite(ppm)) return '—'
  if (ppm === 0) return '0%'
  const v = Math.round(ppm / 1000) / 10
  if (v === 0) return ppm > 0 ? '<+0.1%' : '>-0.1%'
  return `${v > 0 ? '+' : ''}${v}%`
}

/** 「计量偏差 输入 +1.2% / 输出 -0.5%」；这次抽检没测计量组时写「本次未测计量」 */
export function sampleMeterText(s: LastSampleLike | null | undefined): string {
  if (!s) return ''
  if (s.in_deviation_ppm === null && s.out_deviation_ppm === null) return '本次未测计量'
  return `计量偏差 输入 ${deviationPct(s.in_deviation_ppm)} / 输出 ${deviationPct(s.out_deviation_ppm)}`
}
