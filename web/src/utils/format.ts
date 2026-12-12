/**
 * 通用格式化：时间、数字、百分比、token 数、延迟、金额（微元）。
 * 统一金额、成交量和首字延迟的显示单位。
 * 金额一律是 BIGINT 微元（1 元 = 1,000,000 微元），只用整数（BigInt）运算，不用浮点。
 */
import { trimYuanDigits } from './money-trim'
import dayjs from 'dayjs'
import relativeTime from 'dayjs/plugin/relativeTime'
import 'dayjs/locale/zh-cn'

dayjs.extend(relativeTime)
dayjs.locale('zh-cn')

export const EMPTY = '—'

type TimeInput = string | number | Date | null | undefined

/** 时间：默认 `YYYY-MM-DD HH:mm:ss`。空值返回「—」。 */
export function formatTime(v: TimeInput, fmt = 'YYYY-MM-DD HH:mm:ss'): string {
  if (v === null || v === undefined || v === '') return EMPTY
  const d = dayjs(v)
  return d.isValid() ? d.format(fmt) : EMPTY
}

export const formatDate = (v: TimeInput) => formatTime(v, 'YYYY-MM-DD')
export const formatDateTimeShort = (v: TimeInput) => formatTime(v, 'MM-DD HH:mm')
export const formatClock = (v: TimeInput) => formatTime(v, 'HH:mm:ss')

/** 相对时间：「3 小时前」。用于验真徽章等。 */
export function formatFromNow(v: TimeInput): string {
  if (v === null || v === undefined || v === '') return EMPTY
  const d = dayjs(v)
  return d.isValid() ? d.fromNow() : EMPTY
}

/** 千分位整数或小数。digits 为小数位数（默认 0）。 */
export function formatNumber(v: number | null | undefined, digits = 0): string {
  if (v === null || v === undefined || Number.isNaN(v)) return EMPTY
  return v.toLocaleString('en-US', { minimumFractionDigits: digits, maximumFractionDigits: digits })
}

/**
 * 百分比。ratio 为 0~1 的比例（如 0.993 → 99.3%）。
 * 样本不足时后端返回 null，显示「—」，不显示 100%。
 */
export function formatPercent(ratio: number | null | undefined, digits = 1): string {
  if (ratio === null || ratio === undefined || Number.isNaN(ratio)) return EMPTY
  return `${(ratio * 100).toFixed(digits)}%`
}

/** 费率：ppm（百万分比，5% = 50,000）→「5%」，最多 2 位小数。 */
export function formatPpm(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined) return EMPTY
  const pct = ppm / 10000
  return `${Number.isInteger(pct) ? pct : pct.toFixed(2).replace(/0+$/, '').replace(/\.$/, '')}%`
}

/** token 数（完整）：千分位，如 12,345。 */
export function formatTokens(n: number | null | undefined): string {
  return formatNumber(n, 0)
}

/**
 * token 数（简写）：大于等于 1M 显示「1,682.6M」，大于等于 1K 显示「12.3K」，否则原值。
 * 行情表「24h 成交量」用 unit: 'M' 固定以 M 为单位（示例「531.0M」）。
 */
export function formatTokensShort(n: number | null | undefined, unit?: 'M' | 'K'): string {
  if (n === null || n === undefined || Number.isNaN(n)) return EMPTY
  if (unit === 'M' || (!unit && Math.abs(n) >= 1_000_000)) return `${formatNumber(n / 1_000_000, 1)}M`
  if (unit === 'K' || (!unit && Math.abs(n) >= 1_000)) return `${formatNumber(n / 1_000, 1)}K`
  return formatNumber(n, 0)
}

/** 延迟：毫秒 →「0.62s」；小于 1 秒也用秒，两位小数（「首字延迟」）。 */
export function formatLatency(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || Number.isNaN(ms)) return EMPTY
  return `${(ms / 1000).toFixed(2)}s`
}

/** 耗时：毫秒 →「1,234 ms」。 */
export function formatMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined) return EMPTY
  return `${formatNumber(ms, 0)} ms`
}

/* 金额（微元）                                                         */

export type MicroInput = number | string | bigint | null | undefined

export const MICRO_PER_YUAN = 1_000_000n

/** 把接口返回的微元（number / 数字字符串 / bigint）转成 BigInt；无法解析返回 null。 */
export function toMicro(v: MicroInput): bigint | null {
  if (v === null || v === undefined || v === '') return null
  try {
    if (typeof v === 'bigint') return v
    if (typeof v === 'number') {
      if (!Number.isFinite(v)) return null
      return BigInt(Math.round(v))
    }
    return BigInt(v.trim())
  } catch {
    return null
  }
}

function groupThousands(intPart: string): string {
  return intPart.replace(/\B(?=(\d{3})+(?!\d))/g, ',')
}

/**
 * 微元 → 元字符串（不带 ¥、不带符号），四舍五入（远离零）到 digits 位小数，千分位。
 * digits 取 0~6。例：microToYuan(1286400000) = "1,286.40"；microToYuan(123, 6) = "0.000123"。
 */
export function microToYuan(v: MicroInput, digits = 2, thousands = true): string {
  const m = toMicro(v)
  if (m === null) return EMPTY
  const d = Math.min(6, Math.max(0, Math.trunc(digits)))
  const neg = m < 0n
  let abs = neg ? -m : m
  const unit = 10n ** BigInt(6 - d) // 保留 d 位时的最小单位（微元）
  if (unit > 1n) abs = ((abs + unit / 2n) / unit) * unit
  const yuan = abs / MICRO_PER_YUAN
  const frac = abs % MICRO_PER_YUAN
  const intStr = thousands ? groupThousands(yuan.toString()) : yuan.toString()
  const fracStr = d > 0 ? '.' + frac.toString().padStart(6, '0').slice(0, d) : ''
  const isZero = abs === 0n
  return `${neg && !isZero ? '-' : ''}${intStr}${fracStr}`
}

/** 带「¥」的金额：「¥1,286.40」/「-¥3.20」。 */
export function formatMoney(v: MicroInput, digits = 2): string {
  const s = microToYuan(v, digits)
  if (s === EMPTY) return EMPTY
  return s.startsWith('-') ? `-¥${s.slice(1)}` : `¥${s}`
}

/**
 * 精确金额（元字符串，不带 ¥）：按 6 位算、至少保留 2 位小数，多余的末尾 0 去掉。
 * 例：1000000 → "1.00"；1234500 → "1.2345"；123 → "0.000123"。用于弹窗、抽屉里的核对金额，避免「¥1.000000」。
 */
export function microToYuanTrim(v: MicroInput, thousands = true): string {
  const s = microToYuan(v, 6, thousands)
  if (s === EMPTY) return EMPTY
  return trimYuanDigits(s)
}

/** 带「¥」的精确金额：「¥1.00」「¥0.000123」「-¥3.2」→「-¥3.20」。 */
export function formatMoneyTrim(v: MicroInput): string {
  const s = microToYuanTrim(v)
  if (s === EMPTY) return EMPTY
  return s.startsWith('-') ? `-¥${s.slice(1)}` : `¥${s}`
}

/**
 * 单价：微元 / 百万 token → 元数字串。展示保留 2 位；有更多有效位时统一显示 4 位。
 * 卖家最多填 4 位小数，即单价最小粒度 100 微元 / 百万 token。
 */
export function microToUnitPrice(v: MicroInput): string {
  const m = toMicro(v)
  if (m === null) return EMPTY
  const abs = m < 0n ? -m : m
  // 1 分 = 10,000 微元；0.001 元 = 1,000 微元
  // 只有 2 位和 4 位两种（原来还有 3 位，同一列里 0.13 / 0.133 / 0.1328 三种长度参差）；不四舍五入掉真实价格
  const digits = abs % 10_000n === 0n ? 2 : 4
  return microToYuan(m, digits)
}

/** 元（用户输入的字符串，如「12.5」）→ 微元 BigInt；最多 6 位小数，非法输入返回 null。 */
export function yuanToMicro(input: string): bigint | null {
  const s = input.trim().replace(/,/g, '')
  const match = /^(-)?(\d+)(?:\.(\d{0,6}))?$/.exec(s)
  if (!match) return null
  const [, sign, int, frac = ''] = match
  const v = BigInt(int) * MICRO_PER_YUAN + BigInt(frac.padEnd(6, '0') || '0')
  return sign ? -v : v
}

/** 脱敏手机号：13812345678 → 138****5678。 */
export function maskPhone(phone: string | null | undefined): string {
  if (!phone) return EMPTY
  return phone.length >= 11 ? `${phone.slice(0, 3)}****${phone.slice(-4)}` : phone
}
