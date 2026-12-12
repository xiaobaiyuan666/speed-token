/**
 * 高频审核队列的批量通过：上架审核、实名审核按原有的单条通过接口逐条调用，逐条给结果，
 * 结果形状与后端批量接口一致（api/admin/batch.ts BatchResult），由 components/BatchModal.vue 展示失败原因。
 * 纯函数（能否批量通过的判定、逐条执行），不依赖 store，便于 node --test。
 */
import type { BatchResult } from '../api/admin/batch'

/** 逐条执行；fn 抛错时记为失败并带上原因，不中断后面的 */
export async function runEach(ids: string[], fn: (id: string) => Promise<unknown>, reason: (e: unknown) => string): Promise<BatchResult> {
  const items: BatchResult['items'] = []
  for (const id of ids) {
    try {
      await fn(id)
      items.push({ id, ok: true })
    } catch (e) {
      items.push({ id, ok: false, message: reason(e) })
    }
  }
  const ok = items.filter((x) => x.ok).length
  return { items, ok, failed: items.length - ok }
}

/** 先把不符合批量条件的挑出来记为失败（写明原因），其余逐条执行 */
export async function runEachEligible<T>(
  rows: T[],
  idOf: (r: T) => string,
  blocker: (r: T) => string,
  fn: (id: string) => Promise<unknown>,
  reason: (e: unknown) => string,
): Promise<BatchResult> {
  const blocked = rows.filter((r) => blocker(r)).map((r) => ({ id: idOf(r), ok: false, message: blocker(r) }))
  const r = await runEach(rows.filter((x) => !blocker(x)).map(idOf), fn, reason)
  const items = [...blocked, ...r.items]
  return { items, ok: r.ok, failed: items.length - r.ok }
}

/** 上架审核：能否批量通过（返回不能的原因；空串 = 可以） */
export function reviewBatchBlocker(r: { status: string; can_approve: boolean; approve_block_reason?: string | null; risk_tags?: string[]; report?: { gray_flag?: boolean } | null }): string {
  if (r.status !== 'pending') return '不在待审核状态'
  if (!r.can_approve) return r.approve_block_reason || '验真未通过，请逐单审核'
  if (r.report?.gray_flag || r.risk_tags?.includes('gray')) return '验真结果存疑，请逐条审核'
  return ''
}

/** 实名审核：只有自动核验逐项一致、没有关联命中的待审核单可以批量通过 */
export function kycBatchBlocker(r: {
  status: string
  provider_result: string
  related_hits?: unknown[]
  verify_detail?: { checks?: { match: boolean }[]; operator?: { match: boolean } } | null
}): string {
  if (r.status !== 'pending') return '不在待审核状态'
  if (r.provider_result !== 'passed') return '自动核验未通过或未核验，请逐单审核'
  if (r.related_hits?.length) return '有关联检查命中，请逐单审核'
  const d = r.verify_detail
  if (!d || d.checks?.some((c) => !c.match)) return '核验比对不一致，请逐单审核'
  if (d.operator && !d.operator.match) return '经办人不是法定代表人本人，请逐单审核'
  return ''
}
