/**
 * 账单按项目拆分的纯函数：明细 CSV 地址、各项目消费占比、项目筛选选项。
 * 口径：按 usage_records.project_id（请求当时 Key 所属的项目）分组，未分组（project_id 为空）单列；
 * 退回、可开票金额与钱包流水（充值、退款）只按账号算，不拆到项目。
 */

/** 未分组的筛选值（与服务端 project_id=none 一致） */
export const UNASSIGNED = 'none'

export interface ProjectShareInput {
  project_id: string | null
  project_name: string
  consumed_micros: number
}

/** 月度明细 CSV 地址；projectId：prj_… 只看该项目，'none' 只看未分组，空 = 整月（含「按项目」一节）。 */
export function statementUrl(month: string, projectId?: string | null): string {
  const q = new URLSearchParams({ month })
  if (projectId) q.set('project_id', projectId)
  return `/api/console/billing/statement?${q.toString()}`
}

/** 各行消费占当月合计的百分比（保留 1 位；合计为 0 时都是 0）。 */
export function projectShares<T extends ProjectShareInput>(rows: T[]): (T & { share: number })[] {
  const total = rows.reduce((s, r) => s + Math.max(0, r.consumed_micros), 0)
  return rows.map((r) => ({ ...r, share: total > 0 ? Math.round((Math.max(0, r.consumed_micros) * 1000) / total) / 10 : 0 }))
}

/** 明细下载的项目筛选选项：「全部项目」+ 当月有消费的项目 + 未分组（有的话放最后）。 */
export function projectFilterOptions(rows: ProjectShareInput[]): { value: string; label: string }[] {
  const out = [{ value: '', label: '全部项目（整月）' }]
  let unassigned = false
  for (const r of rows) {
    if (r.project_id) out.push({ value: r.project_id, label: r.project_name })
    else unassigned = true
  }
  if (unassigned) out.push({ value: UNASSIGNED, label: '未分组' })
  return out
}
