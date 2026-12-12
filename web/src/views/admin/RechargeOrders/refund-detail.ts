/**
 * 退款详情与充值单筛选的小工具，抽出来便于测试。
 * - 近 30 天退款次数标橙：超过后端给的阈值（系统设置 refund_frequent_30d，默认 3）；后端没给时按 3。
 * - 等待期消费的统计区间说明：已重算 = 申请 → 重算；等待中驳回 = 申请 → 驳回、取消 = 申请 → 取消；还在等 = 申请 → 现在。
 * - 时间线圆点颜色按事件类型。
 * - 支付时间筛选：日期区间（YYYY-MM-DD，本地时区）→ paid_from / paid_to（RFC3339，结束日次日零点为开区间）。
 */

export const REFUND_30D_DEFAULT = 3

export function frequentRefund(n: number | null | undefined, threshold: number | null | undefined): boolean {
  const t = typeof threshold === 'number' && threshold >= 0 ? threshold : REFUND_30D_DEFAULT
  return (n ?? 0) > t
}

export function waitWindowLabel(status: string, settledAt: string | null | undefined): string {
  if (settledAt) return '申请 → 重算可退金额'
  // 驳回与取消分开写，驳回的不能说成取消
  if (status === 'rejected') return '申请 → 驳回'
  if (status === 'canceled') return '申请 → 取消'
  return '申请 → 现在（仍在等待在途结算）'
}

const TONE: Record<string, string> = {
  recharge: 'gray',
  apply: 'blue',
  keep_keys: 'blue',
  settled: 'blue',
  approve: 'blue',
  retry: 'orange',
  channel_failed: 'red',
  done: 'green',
  reject: 'red',
  cancel: 'gray',
}
export function eventTone(kind: string): string {
  return TONE[kind] ?? 'gray'
}

function dayStart(s: string, addDays = 0): Date | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(s)
  if (!m) return null
  return new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]) + addDays)
}

export function paidRangeQuery(range: (string | undefined)[] | null | undefined): { paid_from?: string; paid_to?: string } {
  if (!range || range.length < 2 || !range[0] || !range[1]) return {}
  const a = dayStart(range[0])
  const b = dayStart(range[1], 1)
  if (!a || !b) return {}
  return { paid_from: a.toISOString(), paid_to: b.toISOString() }
}
