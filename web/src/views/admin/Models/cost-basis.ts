/**
 * 模型目录的「成本基准价」（上游中转按美元标准价 × 倍率计费）。界面按「美元 / 百万 tokens」输入，
 * 提交时换成微美元整数（不经过浮点）；四项都可以留空（= 未填，成本显示「未知」），填了任一项时来源、日期必填。
 * 文件末尾是「模型价格表 › 成本基准价不一致」的「按价格表更新」。
 */
import type { EnginePriceDiff, ModelInput } from '@/api/admin/models'

export const COST_BASIS_KEYS = ['in', 'out', 'cache_read', 'cache_write'] as const
export type CostBasisKey = (typeof COST_BASIS_KEYS)[number]

export const COST_BASIS_LABELS: Record<CostBasisKey, string> = { in: '输入', out: '输出', cache_read: '缓存读', cache_write: '缓存写' }

export interface CostBasisForm {
  in: string
  out: string
  cache_read: string
  cache_write: string
  source: string
  /** YYYY-MM-DD */
  date: string
}

export interface CostBasisValues {
  cost_basis_usd_in_micros: number | null
  cost_basis_usd_out_micros: number | null
  cost_basis_usd_cache_read_micros: number | null
  cost_basis_usd_cache_write_micros: number | null
  cost_basis_source: string | null
  cost_basis_date: string | null
}

type CostBasisSource = Partial<CostBasisValues> | null | undefined

const MICRO = 1_000_000n
/** 单价上限：10 万美元 / 百万 tokens，防止把微美元当美元填 */
const MAX_MICROS = 100_000n * MICRO

/** 微美元整数 → 美元字符串（去掉末尾 0）；null / undefined → '' */
export function usdMicrosToInput(v: number | null | undefined): string {
  if (v === null || v === undefined) return ''
  const m = BigInt(v)
  const int = m / MICRO
  const frac = (m % MICRO).toString().padStart(6, '0').replace(/0+$/, '')
  return frac ? `${int}.${frac}` : `${int}`
}

/** 美元字符串 → 微美元整数；最多 6 位小数，不能为负；空串 → null；非法返回 undefined */
export function usdInputToMicros(s: string): number | null | undefined {
  const t = s.trim().replace(/,/g, '')
  if (!t) return null
  const m = /^(\d{1,9})(?:\.(\d{1,6}))?$/.exec(t)
  if (!m) return undefined
  const v = BigInt(m[1]) * MICRO + BigInt((m[2] ?? '').padEnd(6, '0'))
  if (v > MAX_MICROS) return undefined
  return Number(v)
}

export function costBasisForm(m: CostBasisSource): CostBasisForm {
  return {
    in: usdMicrosToInput(m?.cost_basis_usd_in_micros),
    out: usdMicrosToInput(m?.cost_basis_usd_out_micros),
    cache_read: usdMicrosToInput(m?.cost_basis_usd_cache_read_micros),
    cache_write: usdMicrosToInput(m?.cost_basis_usd_cache_write_micros),
    source: m?.cost_basis_source ?? '',
    date: m?.cost_basis_date ?? '',
  }
}

/** 校验并换成接口字段。errors 的键：cb_in / cb_out / cb_cache_read / cb_cache_write / cb_source / cb_date */
export function parseCostBasis(f: CostBasisForm): { values: CostBasisValues | null; errors: Record<string, string> } {
  const errors: Record<string, string> = {}
  const nums = {} as Record<CostBasisKey, number | null>
  for (const k of COST_BASIS_KEYS) {
    const v = usdInputToMicros(f[k])
    if (v === undefined) errors[`cb_${k}`] = `成本基准价（${COST_BASIS_LABELS[k]}）须为非负数，最多 6 位小数，单位美元 / 百万 tokens`
    else nums[k] = v
  }
  const source = f.source.trim()
  const date = f.date.trim()
  if (source.length > 200) errors.cb_source = '来源最长 200 字'
  if (date && !/^\d{4}-\d{2}-\d{2}$/.test(date)) errors.cb_date = '日期格式为 YYYY-MM-DD'
  const any = COST_BASIS_KEYS.some((k) => nums[k] !== null && nums[k] !== undefined)
  if (any && !source) errors.cb_source = '填写了成本基准价时，来源必填'
  if (any && !date) errors.cb_date = '填写了成本基准价时，日期必填'
  if (Object.keys(errors).length) return { values: null, errors }
  return {
    values: {
      cost_basis_usd_in_micros: nums.in,
      cost_basis_usd_out_micros: nums.out,
      cost_basis_usd_cache_read_micros: nums.cache_read,
      cost_basis_usd_cache_write_micros: nums.cache_write,
      cost_basis_source: source || null,
      cost_basis_date: date || null,
    },
    errors,
  }
}

/*
 * 「按价格表更新」：把目录模型的成本基准价改成系统内置模型价格表的值。
 * 价格表没写的项（null）保留目录原值；来源记为「系统内置的模型价格表 v<版本>」，日期为当天。
 * 这里只生成 PATCH 内容与「旧值 → 新值」核对行，由人确认后提交，不自动修改。
 */
const BASIS_FIELDS = [
  'cost_basis_usd_in_micros',
  'cost_basis_usd_out_micros',
  'cost_basis_usd_cache_read_micros',
  'cost_basis_usd_cache_write_micros',
] as const

export const usdText = (v: number | null | undefined) => (v === null || v === undefined ? '—' : `$${usdMicrosToInput(v)}`)

/** 更新后的四项：价格表有值取价格表，没有保留目录原值 */
export function nextCostBasis(d: EnginePriceDiff): (number | null)[] {
  return BASIS_FIELDS.map((_, i) => d.engine_usd_micros[i] ?? d.catalog_usd_micros[i] ?? null)
}

/** 核对行：只列会变化的项，如「输入 $3 → $2.5」 */
export function diffChanges(d: EnginePriceDiff): { label: string; from: string; to: string }[] {
  const next = nextCostBasis(d)
  const out: { label: string; from: string; to: string }[] = []
  COST_BASIS_KEYS.forEach((k, i) => {
    const before = d.catalog_usd_micros[i] ?? null
    if (before !== next[i]) out.push({ label: COST_BASIS_LABELS[k], from: usdText(before), to: usdText(next[i]) })
  })
  return out
}

/** PATCH /admin/models/:code 的请求体 */
export function costBasisPatch(d: EnginePriceDiff, engineVersion: string, today: string): ModelInput {
  const next = nextCostBasis(d)
  const body: ModelInput = {
    cost_basis_source: `系统内置的模型价格表 v${engineVersion}`,
    cost_basis_date: today,
    reason: `按系统内置的模型价格表更新成本基准价：${diffChanges(d).map((c) => `${c.label} ${c.from} → ${c.to}`).join('；')}`,
  }
  BASIS_FIELDS.forEach((f, i) => {
    body[f] = next[i]
  })
  return body
}
