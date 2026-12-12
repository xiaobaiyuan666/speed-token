/**
 * 钱包「余额偏低」提示的纯函数：后端 low_balance_models 已按调用次数降序，
 * 这里只做汇总文案与每行「差多少」。
 */

export interface LowBalanceItem {
  model_code: string
  display_name?: string
  threshold_micros: number
  available_micros: number
}

/** 汇总一句：「claude-sonnet-4、gpt-4o 等 3 个模型」；最多点名 2 个；空列表返回空串 */
export function lowBalanceSummary(list: readonly LowBalanceItem[] | null | undefined, named = 2): string {
  if (!list || list.length === 0) return ''
  const names = list.slice(0, named).map((m) => m.display_name || m.model_code).join('、')
  return list.length > named ? `${names} 等 ${list.length} 个模型` : names
}

/** 距该模型低余额阈值还差的金额（微元，不为负） */
export function shortfallMicros(m: LowBalanceItem): number {
  return Math.max(0, m.threshold_micros - m.available_micros)
}
