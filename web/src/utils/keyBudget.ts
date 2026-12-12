/**
 * Key 周期额度、RPM / TPM、预警阈值的纯函数：表单校验、进度、重置时间文案。
 * 金额按微元整数（BigInt）运算；阈值按百万分比（ppm，80% = 800000）传后端。
 * 口径与后端 server/internal/apikey/budget.go、server/internal/keyquota/period.go 一致：周期按北京时间切分，
 * 周从周一 00:00 起；「已用」= 本周期已入账的调用费用。
 */

export type QuotaPeriod = 'none' | 'day' | 'week' | 'month'

export const PERIOD_OPTIONS: { value: QuotaPeriod; label: string }[] = [
  { value: 'none', label: '不设' },
  { value: 'day', label: '每天' },
  { value: 'week', label: '每周' },
  { value: 'month', label: '每月' },
]

export function periodLabel(p: QuotaPeriod | string | null | undefined): string {
  return PERIOD_OPTIONS.find((o) => o.value === p)?.label ?? '不设'
}

/** 周期额度输入框后缀随周期变化：元 / 天、元 / 周、元 / 月 */
export function periodSuffix(p: QuotaPeriod | string | null | undefined): string {
  const unit = p === 'day' ? '天' : p === 'week' ? '周' : p === 'month' ? '月' : '周期'
  return `元 / ${unit}`
}

/** 预警阈值候选（百分比） */
export const THRESHOLD_CHOICES = [50, 60, 70, 80, 90, 95, 100]
export const DEFAULT_THRESHOLDS = [80, 100]
export const MAX_THRESHOLDS = 5
export const RPM_MAX = 100_000
export const TPM_MAX = 100_000_000

/** 阈值下拉选项 = 固定候选 ∪ 这把 Key 现有的阈值（经接口设的 85% 等也能正常显示、保留） */
export function thresholdOptions(current: readonly number[] = []): { value: number; label: string }[] {
  const all = [...new Set([...THRESHOLD_CHOICES, ...current.filter((p) => Number.isInteger(p) && p >= 1 && p <= 100)])].sort((a, b) => a - b)
  return all.map((p) => ({ value: p, label: `${p}%` }))
}

/** TPM 低于这个值时在表单里提醒（单次输入超过 TPM 的请求永远过不了） */
export const TPM_LOW_WARN = 8000

export const ppmToPercents = (ppm: readonly number[] | null | undefined): number[] => (ppm ?? []).map((v) => Math.round(v / 10_000))

/** 百分比 → ppm：去重、升序 */
export function percentsToPPM(pcts: readonly number[]): number[] {
  return [...new Set(pcts.map((p) => Math.round(p)))].sort((a, b) => a - b).map((p) => p * 10_000)
}

export function thresholdText(ppm: readonly number[] | null | undefined): string {
  const p = ppmToPercents(ppm)
  return p.length ? p.map((x) => `${x}%`).join('、') : '不预警'
}

/** 元（最多 2 位小数）→ 微元；不合法返回 null */
export function yuanToMicros(s: string): bigint | null {
  const t = s.trim().replace(/,/g, '')
  if (!/^\d+(\.\d{1,2})?$/.test(t)) return null
  const [i, f = ''] = t.split('.')
  return BigInt(i) * 1_000_000n + BigInt((f + '00').slice(0, 2)) * 10_000n
}

/** 微元 → 表单里的元字符串（2 位小数、四舍五入、不带千分位；与 microToYuan(m, 2, false) 一致） */
export function microsToYuanInput(m: number | string | bigint | null | undefined): string {
  if (m == null || m === '') return ''
  let v = BigInt(m)
  const neg = v < 0n
  if (neg) v = -v
  v = ((v + 5_000n) / 10_000n) * 10_000n
  const frac = ((v % 1_000_000n) / 10_000n).toString().padStart(2, '0')
  return `${neg && v !== 0n ? '-' : ''}${v / 1_000_000n}.${frac}`
}

export interface BudgetForm {
  period: QuotaPeriod
  limitYuan: string
  rpm: number | null | undefined
  tpm: number | null | undefined
  thresholds: number[]
}

export interface BudgetCheckOpts {
  /** 平台单 Key 默认 RPM（gateway_key_rpm；0 / 缺省 = 不限）：自定义 RPM 不能高于它 */
  platformRpm?: number | null
  /** 编辑时这把 Key 现有的 RPM：没改动时不按平台默认校验（与后端一致，不让存量值挡住别的修改） */
  currentRpm?: number | null
}

/** 表单校验：返回字段 → 错误文案（空对象表示通过） */
export function validateBudget(f: BudgetForm, opts: BudgetCheckOpts = {}): Record<string, string> {
  const e: Record<string, string> = {}
  if (f.period !== 'none') {
    const m = yuanToMicros(f.limitYuan)
    if (!f.limitYuan.trim()) e.periodLimit = '请填写每周期额度'
    else if (m === null) e.periodLimit = '请输入金额，最多 2 位小数'
    else if (m <= 0n) e.periodLimit = '每周期额度需大于 0'
    else if (m > 100_000_000n * 1_000_000n) e.periodLimit = '每周期额度过大'
  }
  const intIn = (v: number | null | undefined, max: number) => v == null || (Number.isInteger(v) && v >= 1 && v <= max)
  if (!intIn(f.rpm, RPM_MAX)) e.rpm = `每分钟请求数取 1–${RPM_MAX.toLocaleString('en-US')} 的整数`
  else if (f.rpm != null && opts.platformRpm && opts.platformRpm > 0 && f.rpm > opts.platformRpm && f.rpm !== (opts.currentRpm ?? null))
    e.rpm = `每分钟请求数不能高于平台默认的 ${opts.platformRpm.toLocaleString('en-US')} 次`
  if (!intIn(f.tpm, TPM_MAX)) e.tpm = `每分钟 token 数取 1–${TPM_MAX.toLocaleString('en-US')} 的整数`
  const th = new Set(f.thresholds)
  if (th.size > MAX_THRESHOLDS) e.thresholds = `最多 ${MAX_THRESHOLDS} 个预警阈值`
  else if ([...th].some((p) => !Number.isInteger(p) || p < 1 || p > 100)) e.thresholds = '预警阈值取 1%～100% 的整数'
  return e
}

/** 后端请求体里的预算字段 */
export interface BudgetPayload {
  quota_period: QuotaPeriod
  period_limit_micros: number | null
  rpm_limit: number | null
  tpm_limit: number | null
  alert_thresholds_ppm: number[]
}

export function budgetPayload(f: BudgetForm): BudgetPayload {
  const m = f.period === 'none' ? null : yuanToMicros(f.limitYuan)
  return {
    quota_period: f.period,
    period_limit_micros: m === null ? null : Number(m),
    rpm_limit: f.rpm ?? null,
    tpm_limit: f.tpm ?? null,
    alert_thresholds_ppm: percentsToPPM(f.thresholds),
  }
}

/** 编辑时只提交变化的预算字段 */
export function budgetPatch(f: BudgetForm, cur: Partial<BudgetPayload>): Partial<BudgetPayload> {
  const next = budgetPayload(f)
  const out: Partial<BudgetPayload> = {}
  if (next.quota_period !== (cur.quota_period ?? 'none')) out.quota_period = next.quota_period
  // 输入框里仍是原值（按 2 位小数显示）时视为没改，不把经接口设的多位小数额度悄悄改成四舍五入后的值
  const limitUntouched = f.period !== 'none' && cur.period_limit_micros != null && f.limitYuan.trim() === microsToYuanInput(cur.period_limit_micros)
  if (!limitUntouched && next.period_limit_micros !== (cur.period_limit_micros ?? null)) out.period_limit_micros = next.period_limit_micros
  if (next.rpm_limit !== (cur.rpm_limit ?? null)) out.rpm_limit = next.rpm_limit
  if (next.tpm_limit !== (cur.tpm_limit ?? null)) out.tpm_limit = next.tpm_limit
  if (JSON.stringify(next.alert_thresholds_ppm) !== JSON.stringify([...(cur.alert_thresholds_ppm ?? [])].sort((a, b) => a - b)))
    out.alert_thresholds_ppm = next.alert_thresholds_ppm
  // 后端按「现值 + 本次改动」整体校验：只改周期、额度不变时不必带额度；改为「不设」时后端一并清掉额度
  return out
}

export interface Progress {
  /** 0–100（超过按 100 封顶） */
  percent: number
  /** 原始比例（可能 > 1） */
  ratio: number
  status: 'normal' | 'warning' | 'danger'
}

/** 已用 / 上限的进度：达到最低预警阈值为 warning，≥ 100% 为 danger */
export function usageProgress(used: number | string, limit: number | string | null | undefined, thresholdsPPM?: readonly number[]): Progress | null {
  if (limit == null) return null
  const l = BigInt(limit)
  if (l <= 0n) return null
  const u = BigInt(used)
  const ratioPPM = Number((u * 1_000_000n) / l)
  const ratio = ratioPPM / 1_000_000
  const warnAt = thresholdsPPM && thresholdsPPM.length ? Math.min(...thresholdsPPM) : 800_000
  const status = ratioPPM >= 1_000_000 ? 'danger' : ratioPPM >= warnAt ? 'warning' : 'normal'
  return { percent: Math.min(100, Math.floor(ratio * 1000) / 10), ratio, status }
}

/** 北京时间 MM-DD HH:mm（不依赖运行环境时区） */
export function beijingShort(iso: string): string {
  const d = new Date(new Date(iso).getTime() + 8 * 3600_000)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${p(d.getUTCMonth() + 1)}-${p(d.getUTCDate())} ${p(d.getUTCHours())}:${p(d.getUTCMinutes())}`
}

/** 重置时间文案：「11-19 00:00 重置（约 3 小时后）」 */
export function resetText(resetAt: string, now: Date = new Date()): string {
  const ms = new Date(resetAt).getTime() - now.getTime()
  let rel: string
  if (ms <= 0) rel = '即将'
  else if (ms < 3600_000) rel = `约 ${Math.max(1, Math.round(ms / 60_000))} 分钟后`
  else if (ms < 48 * 3600_000) rel = `约 ${Math.round(ms / 3600_000)} 小时后`
  else rel = `约 ${Math.round(ms / 86_400_000)} 天后`
  return `${beijingShort(resetAt)} 重置（${rel}）`
}

/** 限速摘要：「60 RPM · 10 万 TPM」；都不限返回空串 */
export function rateText(rpm: number | null | undefined, tpm: number | null | undefined): string {
  const fmt = (n: number) => (n >= 10_000 && n % 10_000 === 0 ? `${n / 10_000} 万` : n.toLocaleString('en-US'))
  const parts: string[] = []
  if (rpm != null) parts.push(`${fmt(rpm)} RPM`)
  if (tpm != null) parts.push(`${fmt(tpm)} TPM`)
  return parts.join(' · ')
}

/**
 * 编辑时新的周期额度不高于本周期已用（同一周期才比）——保存后到下次重置前该 Key 会一直被拒（403 key_quota_exceeded）。
 */
export function periodBelowUsed(
  f: Pick<BudgetForm, 'period' | 'limitYuan'>,
  cur: { quota_period?: string | null; period_usage?: { used_micros: number } | null } | null | undefined,
): boolean {
  if (!cur || f.period === 'none' || f.period !== cur.quota_period || !cur.period_usage) return false
  const m = yuanToMicros(f.limitYuan)
  return m !== null && m <= BigInt(cur.period_usage.used_micros)
}
