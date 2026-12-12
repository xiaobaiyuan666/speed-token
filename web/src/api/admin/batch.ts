/**
 * 管理端低风险批量操作的公共类型：一次最多 50 条，逐条处理、逐条给结果（server/internal/platform/batch）。
 */
export interface BatchItem {
  id: string
  ok: boolean
  code?: string
  message?: string
}
export interface BatchResult {
  items: BatchItem[]
  ok: number
  failed: number
  /** 资金类批量另给合计金额（微元） */
  total_micros?: number
}
export const BATCH_MAX = 50
