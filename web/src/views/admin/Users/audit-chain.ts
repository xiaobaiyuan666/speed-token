/** 审计哈希链面板的文案与小工具，纯函数，web/tests/audit-chain.test.ts 覆盖。 */
import type { AuditChainBreakKind, AuditChainDay, AuditChainVerify, AuditRootStorage } from '@/api/admin/audit-chain'

export const BREAK_KIND_LABEL: Record<AuditChainBreakKind, string> = {
  hash_mismatch: '内容被修改',
  prev_mismatch: '记录衔接异常',
  gap: '记录缺失',
}

export const STORAGE_LABEL: Record<AuditRootStorage, { label: string; color: string }> = {
  ok: { label: '一致', color: 'green' },
  mismatch: { label: '不一致', color: 'red' },
  missing: { label: '存档文件缺失', color: 'red' },
  not_published: { label: '未存档', color: 'orange' },
  unavailable: { label: '未比对', color: 'gray' },
  not_computed: { label: '当天未结束', color: 'gray' },
}

/** 校验区间最长天数（与服务端 audit.MaxVerifyDays 一致）。 */
export const MAX_VERIFY_DAYS = 92

/** 北京日期 YYYY-MM-DD，offsetDays 为相对今天的偏移。 */
export function bjDay(offsetDays = 0, now: Date = new Date()): string {
  return new Date(now.getTime() + 8 * 3600_000 + offsetDays * 86400_000).toISOString().slice(0, 10)
}

/** 区间天数（含两端）；格式不对返回 0。 */
export function rangeDays(from: string, to: string): number {
  const re = /^\d{4}-\d{2}-\d{2}$/
  if (!re.test(from) || !re.test(to)) return 0
  const d = (Date.parse(`${to}T00:00:00Z`) - Date.parse(`${from}T00:00:00Z`)) / 86400_000
  return d < 0 ? 0 : d + 1
}

/** 校验区间的前端预检；返回错误文案，没问题返回空串。 */
export function checkRange(from: string, to: string): string {
  if (!from || !to) return '请选择校验区间'
  const n = rangeDays(from, to)
  if (n === 0) return '结束日期不能早于开始日期'
  if (n > MAX_VERIFY_DAYS) return `一次最多校验 ${MAX_VERIFY_DAYS} 天`
  return ''
}

/** 结论一句话。 */
export function verifySummary(v: AuditChainVerify): string {
  if (v.ok) {
    const pend = v.unsealed_in_range > 0 ? `；另有 ${v.unsealed_in_range} 条新记录尚未存证` : ''
    return `校验通过：${v.from} 至 ${v.to} 共 ${v.rows_checked} 条审计记录，未发现修改或删除${pend}`
  }
  const parts: string[] = []
  const by: Partial<Record<AuditChainBreakKind, number>> = {}
  for (const b of v.breaks) by[b.kind] = (by[b.kind] ?? 0) + 1
  for (const k of Object.keys(BREAK_KIND_LABEL) as AuditChainBreakKind[]) {
    if (by[k]) parts.push(`${BREAK_KIND_LABEL[k]} ${by[k]} 处`)
  }
  const badDays = v.days.filter((d: AuditChainDay) => !d.ok).map((d) => d.day)
  if (badDays.length) parts.push(`校验值不一致的日期：${badDays.join('、')}`)
  return `校验未通过：${parts.join('；')}${v.breaks_truncated ? '（仅列出前 50 处）' : ''}`
}

/** 长哈希缩写：前 10 位 … 后 6 位。 */
export function shortHash(h: string | null | undefined): string {
  if (!h) return '—'
  return h.length <= 20 ? h : `${h.slice(0, 10)}…${h.slice(-6)}`
}
