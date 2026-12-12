/**
 * 余额不足时自动转入卖出收入的纯函数：表单校验、规则摘要、最近一次结果文案。
 * 与后端 server/internal/wallet/auto_transfer.go 的 validateAutoRule、planAutoAmount 同口径；金额一律微元整数。
 * 不引入其他模块，方便 node 测试（web/tests/auto-transfer.test.ts）。
 */

export interface AutoTransferForm {
  threshold_micros: number
  amount_micros: number
  daily_max_micros: number
}

export type AutoResult = 'done' | 'review' | 'skipped' | 'blocked'

/** 单项上限 100 万元（与后端 autoValueMax 一致，防误填） */
export const AUTO_VALUE_MAX = 1_000_000_000_000

/** ¥1,234.56（到分，四舍五入；只用于本模块文案） */
export function yuan(micros: number): string {
  const neg = micros < 0
  const cents = Math.round(Math.abs(micros) / 10_000)
  const int = Math.floor(cents / 100).toLocaleString('en-US')
  const frac = String(cents % 100).padStart(2, '0')
  return `${neg ? '-' : ''}¥${int}.${frac}`
}

/** 表单校验，返回第一条中文错误；通过返回空串。只在开启时校验（关闭时照样保存当前值，但不拦） */
export function validateAutoForm(f: AutoTransferForm, minMicros: number): string {
  const items: [string, number][] = [
    ['触发阈值', f.threshold_micros],
    ['每次转入金额', f.amount_micros],
    ['每天上限', f.daily_max_micros],
  ]
  for (const [name, v] of items) {
    if (!Number.isFinite(v) || v <= 0 || !Number.isInteger(v) || v % 10_000 !== 0) return `${name}必须为正，且是 1 分的整数倍`
    if (v > AUTO_VALUE_MAX) return `${name}过大`
  }
  if (f.amount_micros < minMicros) return `每次转入金额不能低于单笔下限 ${yuan(minMicros)}`
  if (f.daily_max_micros < f.amount_micros) return '每天上限不能低于每次转入金额'
  return ''
}

/** 实际生效的每天上限：本人设置与平台随时转单日上限（手动、自动合计）取小 */
export function effectiveDailyMax(dailyMax: number, platformDailyMax: number): number {
  return platformDailyMax > 0 ? Math.min(dailyMax, platformDailyMax) : dailyMax
}

/** 规则一句话摘要 */
export function autoSummary(f: AutoTransferForm, platformDailyMax: number): string {
  const eff = effectiveDailyMax(f.daily_max_micros, platformDailyMax)
  const capNote = eff < f.daily_max_micros ? `（受平台单日转入上限 ${yuan(platformDailyMax)} 限制，含手动转入）` : ''
  return `充值余额低于 ${yuan(f.threshold_micros)} 时，每次最多转入 ${yuan(f.amount_micros)}，每天最多 ${yuan(eff)}${capNote}`
}

/** 最近一次结果的标签与说明 */
export function autoResultText(
  result: AutoResult | null | undefined,
  message?: string | null,
  transferNo?: string | null,
): { label: string; color: 'green' | 'orange' | 'gray' | 'red'; text: string } | null {
  switch (result) {
    case 'done':
      return { label: '已转入', color: 'green', text: transferNo ? `转入单号 ${transferNo}` : '' }
    case 'review':
      return { label: '转人工复核', color: 'orange', text: message || '复核结果会通过站内信通知你' }
    case 'skipped':
      return { label: '未转入', color: 'gray', text: message || '' }
    case 'blocked':
      return { label: '不能转入', color: 'red', text: message || '' }
    default:
      return null
  }
}
