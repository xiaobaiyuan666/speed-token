/**
 * 挂牌「数据政策」的展示文案与表单换算。
 * 字段见 api/types.ts DataPolicy：每一项 null = 未声明，整个政策 null = 全部未声明（买家端显示「未声明」）。
 * 这是卖家的自我声明，平台无法核实：买家端文案一律写「卖家声明」，不写成平台保证。
 */
import type { DataPolicy, DataPolicyInput, DataRegion, DataRetention, ISOTime } from '@/api/types'
import { formatTime } from './format'

export const UNDECLARED = '未声明'

export const RETENTION_LABEL: Record<DataRetention, string> = { none: '不留存', temporary: '临时留存', stored: '长期留存' }
export const REGION_LABEL: Record<DataRegion, string> = { domestic: '境内', overseas: '境外' }
export const TRAINING_LABEL = { true: '用于训练', false: '不用于训练' } as const

/** 是否一项都没有声明 */
export function isEmptyPolicy(p: DataPolicy | DataPolicyInput | null | undefined): boolean {
  if (!p) return true
  return (['retention', 'retention_days', 'training', 'region', 'policy_url', 'note'] as const).every((k) => p[k] === null || p[k] === undefined || p[k] === '')
}

export function retentionText(p: DataPolicy | null | undefined): string {
  if (!p?.retention) return UNDECLARED
  const base = RETENTION_LABEL[p.retention] ?? p.retention
  return p.retention !== 'none' && p.retention_days ? `${base} ${p.retention_days} 天` : base
}
export function trainingText(p: DataPolicy | null | undefined): string {
  if (p?.training === null || p?.training === undefined) return UNDECLARED
  return p.training ? TRAINING_LABEL.true : TRAINING_LABEL.false
}
export function regionText(p: DataPolicy | null | undefined): string {
  if (!p?.region) return UNDECLARED
  return `存储在${REGION_LABEL[p.region] ?? p.region}`
}

/**
 * 报价表一格里的短句：声明了的项用「·」连起来，全部未声明为「未声明」。
 * 例：「不留存 · 不用于训练 · 境内」「留存 30 天 · 训练未声明」。
 */
export function policyBrief(p: DataPolicy | null | undefined): string {
  if (isEmptyPolicy(p)) return UNDECLARED
  const parts: string[] = []
  parts.push(p!.retention ? retentionText(p) : '留存未声明')
  parts.push(p!.training === null || p!.training === undefined ? '训练未声明' : trainingText(p))
  if (p!.region) parts.push(REGION_LABEL[p!.region])
  return parts.join(' · ')
}

/** 公示中的变更说明：「11-15 10:00 起改为：留存 30 天 · 用于训练」 */
export function pendingPolicyText(pending: DataPolicy | null | undefined, at: ISOTime | null | undefined): string {
  if (!pending || !at) return ''
  const when = formatTime(at, 'MM-DD HH:mm')
  return isEmptyPolicy(pending) ? `${when} 起撤回全部声明（变为未声明）` : `${when} 起改为：${policyBrief(pending)}`
}

/* ---------------- 卖家表单 ---------------- */

/** 表单状态：下拉用 '' 表示「未声明」 */
export interface DataPolicyForm {
  retention: '' | DataRetention
  retention_days: number | undefined
  training: '' | 'yes' | 'no'
  region: '' | DataRegion
  policy_url: string
  note: string
}

export function emptyPolicyForm(): DataPolicyForm {
  return { retention: '', retention_days: undefined, training: '', region: '', policy_url: '', note: '' }
}

/** 接口值 → 表单（有公示中的变更时以公示值为准，卖家看到的是自己最后提交的） */
export function policyToForm(p: DataPolicy | DataPolicyInput | null | undefined): DataPolicyForm {
  const f = emptyPolicyForm()
  if (!p) return f
  f.retention = p.retention ?? ''
  f.retention_days = p.retention_days ?? undefined
  f.training = p.training === true ? 'yes' : p.training === false ? 'no' : ''
  f.region = p.region ?? ''
  f.policy_url = p.policy_url ?? ''
  f.note = p.note ?? ''
  return f
}

/** 表单 → 请求体；全部未声明返回 null（后端按「撤回全部声明 / 未声明」处理） */
export function formToPolicy(f: DataPolicyForm): DataPolicy | null {
  const p: DataPolicy = {
    retention: f.retention || null,
    retention_days: f.retention && f.retention !== 'none' && f.retention_days ? Math.round(f.retention_days) : null,
    training: f.training === 'yes' ? true : f.training === 'no' ? false : null,
    region: f.region || null,
    policy_url: f.policy_url.trim() || null,
    note: f.note.trim() || null,
  }
  return isEmptyPolicy(p) ? null : p
}

/** 两份政策是否相同（规范化后比较；null 与全部未声明相同） */
export function samePolicy(a: DataPolicy | DataPolicyInput | null | undefined, b: DataPolicy | DataPolicyInput | null | undefined): boolean {
  const n = (p: DataPolicy | DataPolicyInput | null | undefined) => JSON.stringify(formToPolicy(policyToForm(p)))
  return n(a) === n(b)
}

/** 前端先校验一遍（与后端 datapolicy.Validate 同规则），返回第一条错误；空串 = 通过 */
export function checkPolicyForm(f: DataPolicyForm): string {
  if (f.retention_days !== undefined && f.retention_days !== null && f.retention && f.retention !== 'none') {
    if (!Number.isInteger(f.retention_days) || f.retention_days < 1 || f.retention_days > 3650) return '留存天数须是 1～3650 的整数'
  }
  const u = f.policy_url.trim()
  if (u) {
    let ok = false
    try {
      const x = new URL(u)
      ok = x.protocol === 'https:' && !!x.hostname && !x.username && !x.password
    } catch {
      ok = false
    }
    if (!ok || u.length > 500) return '政策链接须是 https 开头、不超过 500 字符的网址'
  }
  if ([...f.note.trim()].length > 200) return '补充说明不超过 200 字'
  return ''
}

/** 卖家端的说明（上架页、修改配置共用） */
export const DATA_POLICY_HELP =
  '选填，按你（及你的上游）对买家请求内容的实际处理方式如实声明，买家在报价表里看得到；不填的项显示「未声明」。官方直连挂牌可填厂商的数据政策链接。' +
  '在售、暂停的挂牌改成对买家更不利的声明（撤回已声明的留存 / 训练 / 地域、留存变长、改为用于训练、境内改境外）要先公示（与涨价公示期相同，默认 24 小时）再生效，公示期内改回原值即撤销；其他改动立即生效。'
