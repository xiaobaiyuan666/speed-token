/**
 * 系统设置的值怎么给人看、怎么填：
 * - 显示：开关显示开 / 关；*_ppm 显示百分比；说明里写了金额（微元 / 元）的整数显示成元。
 * - 填写：金额类按「元」填（最多 2 位小数），比例类按「%」填（最多 4 位小数），提交时精确换算成微元 / ppm（整数，不经浮点乘法，
 *   超出精度的输入直接提示，不四舍五入）；其余整数照原样填。
 * - 说明文字：去掉方案编号、草稿措辞与键名，只留业务说明（完整原文与键名放「高级信息」）。
 * - 「常用」区：业务规则页顶部约 20 项最常改的设置。
 * - 修改原因：资金门槛类、复核类必填；其余选填，没填时按 DEFAULT_REASON 提交（后端要求原因，审计照记）。
 * 纯函数，不依赖其他模块（只有类型导入），便于 node --test。
 */
import type { SystemSetting } from '../api/admin/users'

/** 微元 → ¥1,234.56 */
function yuan(micros: number): string {
  const v = micros / 1_000_000
  return `¥${v.toLocaleString('en-US', { minimumFractionDigits: v % 1 === 0 ? 0 : 2, maximumFractionDigits: 2 })}`
}

export type SettingKind = 'bool' | 'int' | 'json'

export function settingKind(s: SystemSetting): SettingKind {
  const v = s.default_value ?? s.value
  return typeof v === 'boolean' ? 'bool' : typeof v === 'number' && Number.isInteger(v) ? 'int' : 'json'
}

const NOT_MONEY = /_(days|day|hours|hour|minutes|seconds|ms|mb|kb|n|count|max_days|workdays|samples|tokens|abs|floor|limit|rpm|tpm|ppm)$/
const MONEY_DESC = /微元|\d[\d,]*(\.\d+)?\s*万?元/

export function isMoneySetting(s: SystemSetting, v: unknown = s.value): boolean {
  return typeof v === 'number' && Number.isInteger(v) && v >= 10_000 && v % 10_000 === 0 && MONEY_DESC.test(s.description) && !NOT_MONEY.test(s.key)
}

/** 枚举类文本设置项的中文选项（编辑框用下拉，显示用中文名） */
export const SETTING_ENUMS: Record<string, { value: string; label: string }[]> = {
  content_safety_fail_mode: [
    { value: 'closed_input_open_output', label: '输入拦截、输出放行并告警' },
    { value: 'closed', label: '全部拦截' },
    { value: 'open', label: '全部放行并告警' },
  ],
  content_safety_image_policy: [
    { value: 'allow_unchecked', label: '仅检查文本' },
    { value: 'reject', label: '直接拒绝' },
  ],
  content_safety_guard_mode: [
    { value: 'off', label: '关闭' },
    { value: 'sample', label: '抽检' },
    { value: 'always', label: '全量' },
  ],
}

export function showSetting(s: SystemSetting, v: unknown = s.value): string {
  if (v === null || v === undefined) return '—'
  const opts = SETTING_ENUMS[s.key]
  if (opts && typeof v === 'string') return opts.find((o) => o.value === v)?.label ?? v
  if (typeof v === 'boolean') return v ? '开' : '关'
  if (typeof v === 'number') {
    if (s.key.endsWith('_ppm')) return `${+(v / 10_000).toFixed(4)}%`
    if (isMoneySetting(s, v)) return yuan(v)
    return v.toLocaleString('zh-CN')
  }
  if (typeof v === 'object') return JSON.stringify(v)
  return String(v)
}

/** 编辑时的单位：yuan 按元填、percent 按 % 填、none 原样填 */
export type SettingUnit = 'yuan' | 'percent' | 'none'

export function settingUnit(s: SystemSetting): SettingUnit {
  if (settingKind(s) !== 'int') return 'none'
  if (s.key.endsWith('_ppm')) return 'percent'
  if (isMoneySetting(s, s.default_value) || isMoneySetting(s, s.value)) return 'yuan'
  return 'none'
}

/** 编辑框旁的单位提示 */
export function unitHint(s: SystemSetting): string {
  const u = settingUnit(s)
  if (u === 'percent') return '按百分比填写，最多 4 位小数'
  if (u === 'yuan') return '按元填写，最多 2 位小数'
  return ''
}

/** 金额最多 2 位小数（设置里的金额都是整分）；比例最多 4 位小数（1 ppm = 0.0001%） */
export const YUAN_DECIMALS = 2
export const PERCENT_DECIMALS = 4

/** 整数 n 除以 10^scale 的精确十进制写法，去掉末尾的 0：(1234500, 6) → "1.2345" */
function scaledText(n: number, scale: number): string {
  const neg = n < 0
  const digits = String(Math.abs(Math.trunc(n))).padStart(scale + 1, '0')
  const int = digits.slice(0, digits.length - scale)
  const frac = digits.slice(digits.length - scale).replace(/0+$/, '')
  return `${neg ? '-' : ''}${int}${frac ? `.${frac}` : ''}`
}

/** 十进制文本 × 10^scale 的精确整数；小数位超过 maxDecimals、不是非负数或超出安全整数时返回 null */
function parseScaled(text: string, scale: number, maxDecimals: number): number | null {
  const t = text.trim().replace(/,/g, '')
  const m = new RegExp(`^(\\d+)(?:\\.(\\d{1,${maxDecimals}}))?$`).exec(t)
  if (!m) return null
  const big = BigInt(m[1]) * 10n ** BigInt(scale) + BigInt((m[2] ?? '').padEnd(scale, '0') || '0')
  if (big > BigInt(Number.MAX_SAFE_INTEGER)) return null
  return Number(big)
}

/** 微元 → 元的输入文本（精确）：500000000 → "500"，1234567 → "1.234567" */
export const microsToYuanText = (micros: number) => scaledText(micros, 6)
/** 元的输入文本 → 微元（精确，最多 2 位小数）；非法返回 null */
export const yuanTextToMicros = (text: string, maxDecimals = YUAN_DECIMALS) => parseScaled(text, 6, maxDecimals)
/** ppm → 百分比的输入文本（精确）：50000 → "5"，12345 → "1.2345" */
export const ppmToPercentText = (ppm: number) => scaledText(ppm, 4)
/** 百分比的输入文本 → ppm（精确，最多 4 位小数）；非法返回 null */
export const percentTextToPpm = (text: string) => parseScaled(text, 4, PERCENT_DECIMALS)

/** 编辑框的初始文字（按单位换算） */
export function toInputText(s: SystemSetting, v: unknown = s.value): string {
  if (typeof v !== 'number') return ''
  const u = settingUnit(s)
  if (u === 'yuan') return microsToYuanText(v)
  if (u === 'percent') return ppmToPercentText(v)
  return String(v)
}

/** 编辑框文字 → 提交的整数（微元 / ppm / 原数）；不合法时给出提示 */
export function fromInputText(s: SystemSetting, text: string): { value: number } | { error: string } {
  const u = settingUnit(s)
  if (!text.trim()) return { error: '请填写新值' }
  if (u === 'yuan') {
    const v = yuanTextToMicros(text)
    return v === null ? { error: '请填写不小于 0 的金额（元），最多 2 位小数' } : { value: v }
  }
  if (u === 'percent') {
    const v = percentTextToPpm(text)
    if (v === null) return { error: '请填写不小于 0 的百分比，最多 4 位小数' }
    if (v > 1_000_000) return { error: '百分比不能超过 100%' }
    return { value: v }
  }
  const t = text.trim()
  if (!/^-?\d+$/.test(t) || !Number.isSafeInteger(Number(t))) return { error: '请填写整数' }
  return { value: Number(t) }
}

/** 单位后缀（编辑框右侧） */
export const UNIT_SUFFIX: Record<SettingUnit, string> = { yuan: '元', percent: '%', none: '' }

/** 修改原因必填：复核类（requires_review）与资金门槛类（金额项） */
export function reasonRequired(s: SystemSetting): boolean {
  return s.requires_review || settingUnit(s) === 'yuan'
}

/** 选填原因没填时提交的默认原因（后端要求原因，审计照记） */
export const DEFAULT_REASON = '调整业务规则'

/** 兼容历史版本的设置说明，去掉单独、并列或带章节前缀的内部编号 */
const REF_TOKEN = String.raw`(?:\b0\d\s+)?\b(?:[DAZ]\d{1,3}|T-[A-Z]{1,2}\d{1,3})\b`
const REF_RE = new RegExp(`${REF_TOKEN}(?:\\s*[/、，,]\\s*${REF_TOKEN})*`, 'g')
const SECTION_RE = /\b0\d\s+\d+(?:\.\d+)+/g
const DRAFT_RE = /[，,]?\s*(?:比例为示意|示例|示意)/g
/** 整句去掉的草稿措辞 */
const DRAFT_CLAUSE = /待老板确认|工作假设|待确认/
/** 键名、表名之类的英文标识（含下划线），以及几处内部组件名 */
const IDENT_RE = /\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b/g
const HAS_IDENT = /\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b/
const INTERNAL_WORD = /\b(?:SpendLogs|ApplyPen\w*|buyer|seller)\b/

/**
 * 说明文字的界面写法：去掉编号与草稿措辞；认识的键名换成「中文名」，含其他英文标识的分句整句去掉（原文在「高级信息」）。
 * labelOf 给键名查中文名（业务规则页用当前设置列表）。
 */
export function cleanDescription(desc: string, labelOf?: (key: string) => string | undefined): string {
  let d = (desc ?? '').replace(REF_RE, '').replace(SECTION_RE, '').replace(DRAFT_RE, '').replace(/\s*\blisting\b\s*/g, '挂牌')
    .replace(/微元\s*[，,]\s*|[，,]\s*微元|（微元）|\(微元\)/g, '')
  d = d.replace(IDENT_RE, (k) => {
    const l = labelOf?.(k)
    return l ? `「${l}」` : k
  })
  const clauses = d
    .split(/[；;。]/)
    .map((c) =>
      c
        .replace(/[（(]\s*[）)]/g, '')
        .replace(/^[\s：:，,、/]+|[\s：:，,、/]+$/g, '')
        .trim(),
    )
    .filter((c) => c && !DRAFT_CLAUSE.test(c) && !HAS_IDENT.test(c) && !INTERNAL_WORD.test(c))
  return clauses.join('；')
}

/**
 * 业务规则页顶部「常用」区（约 20 项）：充值与余额、实名、退款、观察期与结算、上架免审、争议与服务费。
 * 不在当前设置列表里的键自动跳过。
 */
export const COMMON_SETTING_KEYS: string[] = [
  'recharge_min',
  'recharge_max_online',
  'first_recharge_max',
  'min_balance',
  'kyc_required_amount',
  'buy_requires_kyc',
  'refund_window_days',
  'refund_auto_max',
  'hold_days_default',
  'hold_days_max',
  'statement_day',
  'settle_min',
  'settle_review_threshold',
  'individual_settlement_enabled',
  'income_transfer_min',
  'income_transfer_daily_max',
  'dispute_window_days',
  'fee_min_rate_ppm',
  'offline_order_expire_days',
]

export function commonSettings(items: SystemSetting[]): SystemSetting[] {
  const by = new Map(items.map((s) => [s.key, s]))
  return COMMON_SETTING_KEYS.map((k) => by.get(k)).filter((s): s is SystemSetting => !!s)
}

/**
 * 设置项所属的功能模块（与 layouts/admin-menu.ts、后端 admin/modules.go 一致）。
 * 模块关着（收在「更多」里）时，业务规则页把它的参数集中放到页底折叠区「收在『更多』中的模块参数」：参数照常生效，只是收起显示。
 * - 平台采购与供应商：分组 procurement（po_*、supplier_*、auto_po_*、auto_supplier_*）；
 * - 会计分录：acct_*、auto_acct_*（同组的买家发票 invoice_* 属「发票管理」，不收）；
 * - 银行文件：bank_*、auto_bank_*（银行文件格式、导出保留、对账单匹配）。
 * 关联账户、违约认定目前没有单独的设置项。不属于这些模块的返回 null。
 */
export type SettingModule = 'procurement' | 'accounting' | 'bank_files' | 'account_links' | 'cases'

export function settingModule(s: Pick<SystemSetting, 'key' | 'group'>): SettingModule | null {
  if (s.group === 'procurement') return 'procurement'
  if (/^(auto_)?acct_/.test(s.key)) return 'accounting'
  if (/^(auto_)?bank_/.test(s.key)) return 'bank_files'
  return null
}

/** 按模块开关拆成正常显示与收起显示两部分（modules 里没有或为 false 的模块算关着） */
export function splitByModule<T extends Pick<SystemSetting, 'key' | 'group'>>(
  items: T[],
  modules: Partial<Record<SettingModule, boolean>>,
): { shown: T[]; folded: T[] } {
  const shown: T[] = []
  const folded: T[] = []
  for (const s of items) {
    const m = settingModule(s)
    if (m && !modules[m]) folded.push(s)
    else shown.push(s)
  }
  return { shown, folded }
}

/**
 * 基本信息页（单管理员模式）有未处理修改时的提示：点明是哪一项。
 * 后端只对本次保存里取值确有变化的项取代未处理的修改，取值不变的项跳过、原修改保留，所以提示要写清楚。
 */
export const PENDING_ITEM_LABELS: Record<string, string> = {
  operator_entity: '运营主体',
  offline_payee: '对公收款账户',
  platform_invoice_info: '平台开票信息',
  invoice_buyer_name: '采购发票购买方名称（随「名称」）',
  invoice_buyer_tax_id: '采购发票购买方税号（随「纳税人识别号」）',
}
export function supersedeNote(pendingKeys: string[]): string {
  if (!pendingKeys.length) return ''
  const names = pendingKeys.map((k) => `「${PENDING_ITEM_LABELS[k] ?? k}」`).join('、')
  return `${names}有未处理的修改。保存时改动了该项的，本次修改将取代未处理的修改；未改动的项保留原修改。`
}
