/**
 * 导入上游平台与上游平台详情共用的纯函数：十进制解析、建议售价与净利润率（与后端 pricing/upcost 同口径）、
 * 粘贴多行分组、余额与倍率展示。全部整数运算（BigInt），金额路径不出现浮点。
 * 单位：倍率、汇率、加价、费率是 ppm（1.2 → 1_200_000）；成本、价格是微元 / 百万 token；余额是纳美元。
 */
import type { Protocol } from '@/api/types'
import type { Cost4, GroupKeyRow, Price4, PreviewRow } from '@/api/console/sell-platforms'

export const UNIT = 1_000_000n
/** 价格最小步长 100 微元（= 0.0001 元，money.MinPriceStep） */
export const PRICE_STEP = 100n

/**
 * 十进制字符串 → 整数（value × scale），精确换算；小数位超过 scale 能表示的、负数、空串、指数写法都返回 null（同 upcost.ParseDecimal）。
 * parseDecimal('1.25', 1_000_000) = 1_250_000n
 */
export function parseDecimal(s: string | null | undefined, scale: number | bigint): bigint | null {
  const t = String(s ?? '').trim()
  const m = /^(\d+)(?:\.(\d+))?$/.exec(t)
  if (!m) return null
  const sc = BigInt(scale)
  const frac = m[2] ?? ''
  const den = 10n ** BigInt(frac.length)
  const num = BigInt(m[1] + frac) * sc
  if (num % den !== 0n) return null
  return num / den
}

/** 小数位数（非法输入返回 -1） */
function decimals(s: string): number {
  const m = /^\d+(?:\.(\d+))?$/.exec(s.trim())
  return m ? (m[1]?.length ?? 0) : -1
}

/** 充值汇率：> 0、≤ 100、最多 6 位小数；返回错误文字，空串为通过 */
export function checkFx(s: string): string {
  const t = s.trim()
  if (!t) return '请填写充值汇率'
  const d = decimals(t)
  if (d < 0) return '充值汇率只能填数字'
  if (d > 6) return '充值汇率最多 6 位小数'
  const v = parseDecimal(t, UNIT)!
  if (v <= 0n) return '充值汇率必须大于 0'
  if (v > 100n * UNIT) return '充值汇率不能超过 100'
  return ''
}

/** 加价比例（%）：0～1000、最多 4 位小数，必填 */
export function checkMarkup(s: string): string {
  const t = s.trim()
  if (!t) return '请填写加价比例'
  const d = decimals(t)
  if (d < 0) return '加价比例只能填数字'
  if (d > 4) return '加价比例最多 4 位小数'
  if (parseDecimal(t, UNIT)! > 1000n * UNIT) return '加价比例不能超过 1000%'
  return ''
}

/** 上游倍率：0 < x ≤ 100、最多 6 位小数；allowEmpty 时空串通过（导入时倍率可省） */
export function checkMult(s: string, allowEmpty = false): string {
  const t = s.trim()
  if (!t) return allowEmpty ? '' : '请填写倍率'
  const d = decimals(t)
  if (d < 0) return '倍率只能填数字'
  if (d > 6) return '倍率最多 6 位小数'
  const v = parseDecimal(t, UNIT)!
  if (v <= 0n || v > 100n * UNIT) return '倍率须大于 0、不超过 100'
  return ''
}

/** 余额提醒线（美元）：空 = 不提醒；最多 2 位小数 */
export function checkUsd(s: string): string {
  const t = s.trim()
  if (!t) return ''
  const d = decimals(t)
  if (d < 0) return '只能填数字'
  if (d > 2) return '最多 2 位小数'
  return ''
}

/** 加价百分比字符串 → ppm（10 → 100_000）；非法返回 null */
export const markupPctToPpm = (s: string): bigint | null => {
  const v = parseDecimal(s, UNIT) // 百分数 × 1e6
  return v === null ? null : v / 100n
}

const ceilDiv = (a: bigint, b: bigint) => (a + b - 1n) / b

/**
 * 目标价 = cost ×（Unit + markup）÷（Unit − fee），向上取整到 100 微元（upcost.TargetPrice）。
 * fee ≥ Unit 或 cost < 0 返回 null。
 */
export function targetPrice(cost: number | bigint, markupPpm: number | bigint, feePpm: number | bigint): bigint | null {
  const c = BigInt(cost)
  const m = BigInt(markupPpm)
  const f = BigInt(feePpm)
  if (f >= UNIT || c < 0n || m < 0n) return null
  const raw = ceilDiv(c * (UNIT + m), UNIT - f)
  return ceilDiv(raw, PRICE_STEP) * PRICE_STEP
}

export interface Suggestion {
  prices: Price4
  /** 缓存成本已知；false 时缓存两项为 0，由调用方沿用输入价或当前值 */
  cacheKnown: boolean
  /** 被限价截断的项 */
  capped: ('in' | 'out')[]
}

/**
 * 四项各自算目标价（upcost.Targets）；In/Out 超过 capIn/capOut（> 0 时）按上限。In、Out 成本未知返回 null。
 */
export function suggestPrices(c: Cost4, markupPpm: number | bigint, feePpm: number | bigint, capIn = 0, capOut = 0): Suggestion | null {
  if (c.in === null || c.out === null) return null
  let pin = targetPrice(c.in, markupPpm, feePpm)
  let pout = targetPrice(c.out, markupPpm, feePpm)
  if (pin === null || pout === null) return null
  const capped: ('in' | 'out')[] = []
  if (capIn > 0 && pin > BigInt(capIn)) {
    pin = BigInt(capIn)
    capped.push('in')
  }
  if (capOut > 0 && pout > BigInt(capOut)) {
    pout = BigInt(capOut)
    capped.push('out')
  }
  const cacheKnown = c.cache_read !== null && c.cache_write !== null
  const cr = cacheKnown ? targetPrice(c.cache_read!, markupPpm, feePpm) : 0n
  const cw = cacheKnown ? targetPrice(c.cache_write!, markupPpm, feePpm) : 0n
  return {
    prices: {
      price_in_micros_per_m: Number(pin),
      price_out_micros_per_m: Number(pout),
      price_cache_read_micros_per_m: Number(cr ?? 0n),
      price_cache_write_micros_per_m: Number(cw ?? 0n),
    },
    cacheKnown,
    capped,
  }
}

/** 净收入 = floor(price ×（Unit − fee）÷ Unit) */
export function netIncome(price: number | bigint, feePpm: number | bigint): bigint {
  return (BigInt(price) * (UNIT - BigInt(feePpm))) / UNIT
}

/** 净利润率（ppm）= floor((净收入 − 成本) × Unit ÷ 成本)；成本 ≤ 0 返回 null。向下取整到负无穷，同后端 big.Int Div。 */
export function marginPpm(price: number | bigint, cost: number | bigint | null, feePpm: number | bigint): number | null {
  if (cost === null) return null
  const c = BigInt(cost)
  if (c <= 0n) return null
  const n = (netIncome(price, feePpm) - c) * UNIT
  let q = n / c
  if (n < 0n && n % c !== 0n) q -= 1n
  return Number(q)
}

/**
 * 一行的净利润率：按输入、输出两项各自算，取较低的一项（界面显示「净利润率」，与后端 min_margin 同向保守）。
 */
export function rowMargin(pin: number | null, pout: number | null, c: Cost4, feePpm: number): number | null {
  if (pin === null || pout === null || c.in === null || c.out === null) return null
  const a = marginPpm(pin, c.in, feePpm)
  const b = marginPpm(pout, c.out, feePpm)
  if (a === null) return b
  if (b === null) return a
  return Math.min(a, b)
}

/** ppm → 十进制字符串，去掉末尾 0（1_200_000 → "1.2"；upcost.FormatDecimal） */
export function ppmDecimal(v: number | bigint | null | undefined): string {
  if (v === null || v === undefined) return '—'
  const b = BigInt(v)
  const neg = b < 0n
  const a = neg ? -b : b
  const int = a / UNIT
  const frac = String(a % UNIT).padStart(6, '0').replace(/0+$/, '')
  return `${neg ? '-' : ''}${int}${frac ? '.' + frac : ''}`
}

/** 净利润率 ppm → 「8.5%」（保留 1 位，向零截断） */
export function marginText(v: number | null | undefined): string {
  if (v === null || v === undefined) return '—'
  const tenths = Math.trunc(v / 1000) // 0.1% = 1000 ppm
  const sign = tenths < 0 ? '-' : ''
  const a = Math.abs(tenths)
  return `${sign}${Math.trunc(a / 10)}.${a % 10}%`
}

/** 纳美元 → 「$12.50」（向零截断到分） */
export function usdNanoText(v: number | null | undefined): string {
  if (v === null || v === undefined) return '—'
  const b = BigInt(v)
  const neg = b < 0n
  const cents = (neg ? -b : b) / 10_000_000n
  const int = (cents / 100n).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ',')
  return `${neg ? '-' : ''}$${int}.${String(cents % 100n).padStart(2, '0')}`
}

/** 纳美元 → 输入框里的美元字符串（去掉末尾 0）；null → 空串 */
export function usdNanoToInput(v: number | null | undefined): string {
  if (v === null || v === undefined) return ''
  const b = BigInt(v)
  const int = b / 1_000_000_000n
  const frac = String(b % 1_000_000_000n).padStart(9, '0').slice(0, 2).replace(/0+$/, '')
  return frac ? `${int}.${frac}` : String(int)
}

/** 预计可用时长：小时 → 「36 小时」「约 3 天」；null → 「—」 */
export function hoursLeftText(h: number | null | undefined): string {
  if (h === null || h === undefined) return '—'
  if (h < 1) return '不足 1 小时'
  if (h < 72) return `${Math.floor(h)} 小时`
  return `约 ${Math.floor(h / 24)} 天`
}

/* ------------------------- 粘贴多行分组（方式 A） ------------------------- */

export interface KeyRowForm extends GroupKeyRow {
  mult: string
  note: string
}

export const emptyKeyRow = (): KeyRowForm => ({ name: '', api_key: '', protocol: 'openai', mult: '', note: '' })

/** 分组名里带 claude 的默认 Anthropic 原生协议，其余 OpenAI 兼容（卖家可改） */
export const guessProtocol = (name: string): Protocol => (/claude/i.test(name) ? 'anthropic' : 'openai')

const looksLikeKey = (s: string) => /^(sk-|cr_|ak-)[\w-]{6,}$/i.test(s) || /^[A-Za-z0-9_-]{24,}$/.test(s)
const looksLikeMult = (s: string) => /^\d+(\.\d+)?$/.test(s)

/**
 * 把粘贴的多行文本拆成分组行。每行列顺序：分组名、Key、倍率（可省）、说明（可省）；列之间用 Tab（表格复制）或英文 / 中文逗号分隔，
 * 都没有时按空白分隔。只有一列且像 Key 时只填 Key。某列写 openai / anthropic 时当协议。空行跳过；最多 maxRows 行。
 */
export function parsePastedRows(text: string, maxRows = 30): KeyRowForm[] {
  const out: KeyRowForm[] = []
  for (const raw of text.split(/\r?\n/)) {
    const line = raw.trim()
    if (!line) continue
    let cols: string[]
    if (line.includes('\t')) cols = line.split('\t')
    else if (/[,，]/.test(line)) cols = line.split(/[,，]/)
    else cols = line.split(/\s+/)
    cols = cols.map((c) => c.trim())
    const row = emptyKeyRow()
    const proto = cols.findIndex((c) => /^(openai|anthropic)$/i.test(c))
    if (proto >= 0) {
      row.protocol = cols[proto].toLowerCase() as Protocol
      cols.splice(proto, 1)
    }
    if (cols.length === 1 && looksLikeKey(cols[0])) {
      row.api_key = cols[0]
    } else {
      // 第一列像 Key、第二列不像（「Key 分组名」）时对调
      if (cols.length >= 2 && looksLikeKey(cols[0]) && !looksLikeKey(cols[1])) [cols[0], cols[1]] = [cols[1], cols[0]]
      row.name = cols[0] ?? ''
      row.api_key = cols[1] ?? ''
      if (cols[2] && looksLikeMult(cols[2])) {
        row.mult = cols[2]
        row.note = cols.slice(3).join(' ')
      } else {
        row.note = cols.slice(2).join(' ')
      }
      if (proto < 0) row.protocol = guessProtocol(row.name)
    }
    out.push(row)
    if (out.length >= maxRows) break
  }
  return out
}

/** 方式 A 一行的前端校验（Key、分组名必填，倍率可省）；返回错误文字 */
export function checkKeyRow(r: KeyRowForm, all: KeyRowForm[]): string {
  const name = r.name.trim()
  if (!name) return '请填写分组名'
  if ([...name].length > 24) return '分组名不超过 24 个字'
  const key = r.api_key.trim()
  if (!key) return '请填写 Key'
  if (/\s/.test(key)) return 'Key 不能包含空格'
  if (all.filter((x) => x.api_key.trim() === key).length > 1) return 'Key 重复'
  if (all.filter((x) => x.name.trim() === name).length > 1) return '分组名重复'
  return checkMult(r.mult, true)
}

/* ------------------------- 文案 ------------------------- */

export const PLATFORM_TYPE_TEXT: Record<string, string> = { sub2api: 'Sub2API', newapi: 'new-api', generic: '通用 OpenAI 兼容' }

/** 导入预览的提示码（notes）→ 说明小字 */
export const PREVIEW_NOTE_TEXT: Record<string, string> = {
  long_context: '长上下文（超过 200K 输入）在部分上游按更高单价计费，这里的成本按标准单价估算，实际成本可能更高。',
  cache_write_1h: '1 小时缓存写入在部分上游按更高单价计费，这里按 5 分钟缓存写入价估算。',
}

/** 导入预览一行的提示码（warnings）→ 说明小字 */
export const PREVIEW_WARNING_TEXT: Record<string, string> = {
  below_floor: '建议售价低于模型限价下限：提交后转人工审核，并提高抽检频率',
  capped: '成本已超过模型限价，建议售价按限价上限给出，按此价售卖会亏损',
  cache_unknown: '缺少缓存成本基准价：默认不支持缓存计价（缓存 token 按输入价计费），可自行勾选并定价',
  cost_unknown: '目录缺少该模型的成本基准价，成本未知，请自行定价',
  image_or_per_call: '该模型不是按 token 计费的对话模型，成本估算仅供参考',
}

/** 目录模型（导入预览「对应平台模型」下拉的来源，取 GET /console/models?listable=true 的字段子集） */
export interface MapCatalogModel {
  model_code: string
  display_name: string
  vendor: string
  aliases?: string[]
  kind?: string
}
export interface MapOption {
  value: string
  label: string
}

/**
 * 导入预览里某一行「对应平台模型」的下拉选项（与后端 PUT model-map 同规则）：
 * Anthropic 协议的分组只列 Claude 系列；向量、重排模型只列给 OpenAI 协议；同一分组里已被其他上游模型占用的 model_code 不列（一个平台模型只能对应一个上游名）。
 * 按上游名与选项的相近程度排序（名称里含目录代码或别名的排前面），其余按代码排序。
 */
export function mapOptions(catalog: MapCatalogModel[], protocol: Protocol, rows: Pick<PreviewRow, 'upstream_model' | 'model_code'>[], upstream: string): MapOption[] {
  const taken = new Set(rows.filter((r) => r.upstream_model !== upstream && r.model_code).map((r) => r.model_code as string))
  const up = upstream.toLowerCase()
  const score = (m: MapCatalogModel) => (up.includes(m.model_code) || (m.aliases ?? []).some((a) => a && up.includes(a.toLowerCase())) ? 0 : 1)
  return catalog
    .filter((m) => !taken.has(m.model_code))
    .filter((m) => protocol !== 'anthropic' || m.vendor.toLowerCase() === 'anthropic' || m.model_code.startsWith('claude'))
    .filter((m) => protocol === 'openai' || (m.kind !== 'embedding' && m.kind !== 'rerank'))
    .sort((a, b) => score(a) - score(b) || a.model_code.localeCompare(b.model_code))
    .map((m) => ({ value: m.model_code, label: m.display_name && m.display_name !== m.model_code ? `${m.display_name}（${m.model_code}）` : m.model_code }))
}

/* ---------------- 导入向导第二、三步的默认选择 ---------------- */

/**
 * 第二步默认方式：只有平台能读取分组、且第一步识别结果明确支持（true）时才默认「读取分组」；
 * 从平台详情「新增分组」进来时识别结果未知（undefined），默认「粘贴 Key」（部分站点的访问令牌绑定设备，读取不可用）。
 */
export function defaultGroupMode(canReadGroups: boolean, groupReadSupported: boolean | undefined): 'key' | 'read' {
  return canReadGroups && groupReadSupported === true ? 'read' : 'key'
}

/**
 * 第三步是否默认勾选并展开该分组：本次第二步新建了分组时只选这些分组；
 * 没有本次新建的分组（从「待提交的分组」进来）时，选还没有在售、验真中、待审或暂停挂牌的分组。
 */
type FocusGroup = { asset_id: string; has_active_listings?: boolean; submitted_before?: boolean }

/** 分组是否提交过：有在售 / 验真中 / 待审 / 暂停的挂牌，或有挂牌提交过审核（已撤回回草稿、已下架、未通过的也算）。 */
export function groupSubmitted(g: { has_active_listings?: boolean; submitted_before?: boolean }): boolean {
  return !!g.has_active_listings || !!g.submitted_before
}

export function isFocusGroup(g: FocusGroup, createdIds: readonly string[]): boolean {
  return createdIds.length ? createdIds.includes(g.asset_id) : !groupSubmitted(g)
}

/** 把预览分组拆成「本次要提交的」与「其他分组」（保持原顺序）。 */
export function splitPreviewGroups<T extends FocusGroup>(groups: readonly T[], createdIds: readonly string[]): { focus: T[]; others: T[] } {
  const focus: T[] = []
  const others: T[] = []
  for (const g of groups) (isFocusGroup(g, createdIds) ? focus : others).push(g)
  return { focus, others }
}

/** 折叠栏标题：其他分组都已提交过时注明「已提交过」。 */
export function otherGroupsTitle(others: readonly { has_active_listings?: boolean; submitted_before?: boolean }[]): string {
  return others.every(groupSubmitted) ? `其他分组（${others.length} 个，已提交过）` : `其他分组（${others.length} 个）`
}

/**
 * 第三步「可上架名额」：在售挂牌上限按挂牌（模型）计数，验真中、待审核、已上架、已暂停都占名额，
 * 口径同后端 asset/quick.go submitAssetTx。need 只算没有在售挂牌的分组里勾选的行（这些一定是新挂牌）；
 * 已有在售挂牌的分组里勾的行可能是原样带上的已上架挂牌，前端分不清，不计入，由后端提交时校验。
 * limit 或 used 未知（资格接口没读到）时返回 null，不拦提交。
 */
export interface ListingQuota {
  limit: number
  used: number
  remaining: number
  need: number
  over: boolean
}
export function listingQuota(
  limit: number | null | undefined,
  used: number | null | undefined,
  checkedByGroup: readonly { has_active_listings?: boolean; checked: number }[],
): ListingQuota | null {
  if (limit == null || used == null) return null
  const remaining = Math.max(0, limit - used)
  const need = checkedByGroup.reduce((n, g) => n + (g.has_active_listings ? 0 : g.checked), 0)
  return { limit, used, remaining, need, over: need > remaining }
}
