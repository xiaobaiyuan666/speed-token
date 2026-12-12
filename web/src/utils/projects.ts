/**
 * 买家「项目」的纯函数：表单校验与提交体、预算进度、策略摘要、用量页跳转参数。页面与 node 测试共用。
 * 周期、阈值、金额的口径与 Key 周期额度一致（utils/keyBudget.ts；后端 keyquota）：北京时间切分，周从周一起，阈值按 ppm 传。
 */
// 不 import keyBudget.ts：node --test 原生去类型要求相对路径带扩展名，而 vue-tsc 不允许带 .ts；这里自带几个同口径的小函数。

export type QuotaPeriod = 'none' | 'day' | 'week' | 'month'

export interface Progress {
  /** 0–100（超过按 100 封顶） */
  percent: number
  /** 原始比例（可能 > 1） */
  ratio: number
  status: 'normal' | 'warning' | 'danger'
}

/** 元（最多 2 位小数）→ 微元；不合法返回 null（同 keyBudget.yuanToMicros） */
export function yuanToMicros(s: string): bigint | null {
  const t = s.trim().replace(/,/g, '')
  if (!/^\d+(\.\d{1,2})?$/.test(t)) return null
  const [i, f = ''] = t.split('.')
  return BigInt(i) * 1_000_000n + BigInt((f + '00').slice(0, 2)) * 10_000n
}

const ppmToPercents = (ppm: readonly number[] | null | undefined): number[] => (ppm ?? []).map((v) => Math.round(v / 10_000))
const percentsToPPM = (pcts: readonly number[]): number[] => [...new Set(pcts.map((p) => Math.round(p)))].sort((a, b) => a - b).map((p) => p * 10_000)

/** 已用 / 上限的进度（同 keyBudget.usageProgress）：达到最低预警阈值 warning，≥ 100% danger */
function usageProgress(used: number, limit: number, thresholdsPPM: readonly number[]): Progress | null {
  const l = BigInt(limit)
  if (l <= 0n) return null
  const ratioPPM = Number((BigInt(used) * 1_000_000n) / l)
  const ratio = ratioPPM / 1_000_000
  const warnAt = thresholdsPPM.length ? Math.min(...thresholdsPPM) : 800_000
  const status = ratioPPM >= 1_000_000 ? 'danger' : ratioPPM >= warnAt ? 'warning' : 'normal'
  return { percent: Math.min(100, Math.floor(ratio * 1000) / 10), ratio, status }
}

/** 用量页「项目」筛选的「未分组」值（后端 project_id=none） */
export const UNASSIGNED = 'none'

export const NAME_MAX = 40
export const NOTE_MAX = 200

export interface ProjectForm {
  name: string
  note: string
  period: QuotaPeriod
  limitYuan: string
  /** 预警阈值（百分比） */
  thresholds: number[]
  officialOnly: boolean
  selfOnly: boolean
  /** 允许的模型；空数组 = 不限 */
  models: string[]
}

export const blankProjectForm = (): ProjectForm => ({
  name: '',
  note: '',
  period: 'none',
  limitYuan: '',
  thresholds: [80, 100],
  officialOnly: false,
  selfOnly: false,
  models: [],
})

/** 从项目回填表单 */
export function formFromProject(p: {
  name: string
  note: string | null
  budget: { period: QuotaPeriod; limit_micros: number | null; alert_thresholds_ppm: number[] }
  official_only: boolean
  self_only: boolean
  model_scope: string[] | null
}): ProjectForm {
  const lim = p.budget.limit_micros
  return {
    name: p.name,
    note: p.note ?? '',
    period: p.budget.period,
    limitYuan: lim == null ? '' : yuanText(lim),
    thresholds: ppmToPercents(p.budget.alert_thresholds_ppm),
    officialOnly: p.official_only,
    selfOnly: p.self_only,
    models: [...(p.model_scope ?? [])],
  }
}

/** 微元 → 输入框里的元（去掉末尾 0） */
function yuanText(m: number): string {
  const s = (m / 1_000_000).toFixed(2)
  return s.replace(/\.?0+$/, '')
}

/** 表单校验：返回字段 → 错误文案；空对象 = 通过 */
export function validateProject(f: ProjectForm): Record<string, string> {
  const e: Record<string, string> = {}
  const name = f.name.trim()
  if (!name) e.name = '请填写项目名称'
  else if ([...name].length > NAME_MAX) e.name = `项目名称最长 ${NAME_MAX} 字`
  if ([...f.note.trim()].length > NOTE_MAX) e.note = `备注最长 ${NOTE_MAX} 字`
  if (f.period !== 'none') {
    if (!f.limitYuan.trim()) e.limit = '请填写每周期预算'
    else {
      const m = yuanToMicros(f.limitYuan)
      if (m === null) e.limit = '金额格式不对（最多两位小数）'
      else if (m <= 0n) e.limit = '预算必须大于 0'
    }
  }
  if (f.thresholds.length > 5) e.thresholds = '预警阈值最多 5 个'
  return e
}

/** 表单 → 新建的提交体（修改用 projectPatch 只提交改动的字段） */
export function projectPayload(f: ProjectForm) {
  const lim = f.period === 'none' ? null : yuanToMicros(f.limitYuan)
  return {
    name: f.name.trim(),
    note: f.note.trim() || null,
    budget_period: f.period,
    budget_limit_micros: lim === null ? null : Number(lim),
    alert_thresholds_ppm: percentsToPPM(f.thresholds),
    official_only: f.officialOnly,
    self_only: f.selfOnly,
    model_scope: f.models.length ? [...new Set(f.models)] : null,
  }
}

/**
 * 修改时的提交体：只带与原项目相比改动过的字段。后端对出现的 model_scope 会逐个校验模型目录，
 * 整体提交时只要范围里有一个模型被下架，改名、调预算都会失败，所以没改的字段不发。预算周期与金额一起判断、一起提交。
 * 什么都没改返回空对象。
 */
export function projectPatch(f: ProjectForm, original: ProjectForm): Partial<ReturnType<typeof projectPayload>> {
  const next = projectPayload(f)
  const prev = projectPayload(original)
  const out: Record<string, unknown> = {}
  const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b)
  for (const k of Object.keys(next) as (keyof typeof next)[]) {
    if (k === 'budget_period' || k === 'budget_limit_micros') continue
    if (!same(next[k], prev[k])) out[k] = next[k]
  }
  if (next.budget_period !== prev.budget_period || next.budget_limit_micros !== prev.budget_limit_micros) {
    out.budget_period = next.budget_period
    out.budget_limit_micros = next.budget_limit_micros
  }
  return out as Partial<ReturnType<typeof projectPayload>>
}

/** 预算进度（不设预算为 null）：达到最低预警阈值 warning，用满 danger */
export function budgetProgress(b: { period: string; limit_micros: number | null; used_micros: number; alert_thresholds_ppm: number[] }): Progress | null {
  if (b.period === 'none' || b.limit_micros == null) return null
  return usageProgress(b.used_micros, b.limit_micros, b.alert_thresholds_ppm)
}

/** 策略摘要：「只用官方直连 · 只用自营 · 限 3 个模型」；都没设返回「不限」 */
export function policyText(p: { official_only: boolean; self_only: boolean; model_scope: string[] | null }): string {
  const parts: string[] = []
  if (p.official_only) parts.push('只用官方直连')
  if (p.self_only) parts.push('只用自营')
  if (p.model_scope && p.model_scope.length) parts.push(`限 ${p.model_scope.length} 个模型`)
  return parts.length ? parts.join(' · ') : '不限'
}

/** 归档前检查：还有启用中的 Key 时返回提示（与后端 409 同口径），可以归档返回空串 */
export function archiveBlocker(p: { name: string; enabled_key_count: number }): string {
  return p.enabled_key_count > 0 ? `项目「${p.name}」里还有 ${p.enabled_key_count} 把启用中的 API Key：请先移到其他项目或停用，再归档` : ''
}

/** 用量页筛选值 → 接口参数 project_id（logs、usage、导出同名） */
export function projectQuery(v: string | null | undefined): { project_id?: string } {
  const t = (v ?? '').trim()
  return t ? { project_id: t } : {}
}

/** 项目页「查看用量」跳到用量明细（近 7 天、按项目筛选） */
export function usageLink(projectId: string | null): { path: string; query: Record<string, string> } {
  return { path: '/buy/usage', query: { project_id: projectId ?? UNASSIGNED, range: '7d' } }
}

/** Key 列表里项目列的显示名 */
export function projectName(id: string | null | undefined, names: ReadonlyMap<string, string>): string {
  if (!id) return '未分组'
  return names.get(id) ?? '（已归档的项目）'
}
