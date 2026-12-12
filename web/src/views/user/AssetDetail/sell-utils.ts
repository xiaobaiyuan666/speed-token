/**
 * 共用的小工具。
 */
import { Message } from '@arco-design/web-vue'
import { isApiError } from '@/api/errors'
import type { SellHint } from '@/api/console/hall'
import type { SellerListing, VerificationReport } from '@/api/console/sell-listings'
import { PAUSE_REASON } from '@/utils/status'

const CJK = /[一-龥]/

/**
 * 错误提示：先按 api/errors 的中文映射；业务校验类错误（400/403/404/409/429）后端给的是可直接展示的中文原因
 * （如「只支持 https 地址」「同一个接口域名加同一个 Key 已挂在其他账号名下」），优先用它。
 */
export function errText(e: unknown): string {
  if (!isApiError(e)) return '操作失败，请稍后再试'
  const sm = e.serverMessage
  if (sm && CJK.test(sm) && [400, 403, 404, 409, 429, 503].includes(e.status)) {
    return e.requestId ? `${sm}（请求 ID：${e.requestId}）` : sm
  }
  return e.display
}

export function showErr(e: unknown) {
  Message.error(errText(e))
}

/** 后端小写状态码 → StatusTag 用的大写码 */
export const up = (s: string | null | undefined) => (s ? s.toUpperCase() : s)

export function pauseText(reason: string | null | undefined): string {
  if (!reason) return ''
  return (PAUSE_REASON as Record<string, string>)[reason] ?? reason
}

/** 不是卖家自己暂停的（系统、运营、风控） */
export const isSystemPaused = (l: SellerListing) => l.status === 'paused' && l.pause_reason !== 'seller'

/**
 * 卖家可直接「恢复」的暂停：自己暂停的；卖出能力冻结、账号禁用暂停的（解冻 / 启用后不自动恢复，由卖家自行恢复；
 * 冻结期间按钮由页面置灰，后端在 can_sell 恢复前回 409）。超限价暂停走「改价」。
 */
export const canSellerResume = (l: SellerListing) =>
  l.status === 'paused' && ['seller', 'seller_frozen', 'account_disabled'].includes(l.pause_reason ?? '')

/** 系统暂停中可由卖家「申请重新验真」的原因（冻结、禁用、超限价不行） */
export function canReverify(l: SellerListing): boolean {
  if (l.status === 'listed') return true
  if (l.status !== 'paused') return false
  // 平台采购联动的暂停（po_*）由采购单自动恢复，重新验真解不了；亏损暂停（upstream_cost）改价后恢复，也不走重新验真
  return !['seller', 'seller_frozen', 'account_disabled', 'price_cap', 'upstream_cost', 'po_exclusive', 'po_exhausted', 'po_supplier'].includes(l.pause_reason ?? '')
}

/* ------------------------- 价格输入 ------------------------- */

/** 价格输入框（元 / 百万 token，最多 4 位小数）→ 微元 / 百万 token；空或非法返回 null */
export function yuanToMpm(s: string | number | null | undefined): number | null {
  if (s === null || s === undefined) return null
  const t = String(s).trim().replace(/,/g, '')
  if (!t) return null
  const m = /^(\d+)(?:\.(\d{0,4}))?$/.exec(t)
  if (!m) return null
  const v = Number(m[1]) * 1_000_000 + Number((m[2] ?? '').padEnd(4, '0') || '0') * 100
  return Number.isSafeInteger(v) ? v : null
}

/** 微元 / 百万 token → 输入框里的元字符串（去掉多余的 0，至少 2 位） */
export function mpmToYuan(v: number | null | undefined): string {
  if (v === null || v === undefined) return ''
  const yuan = Math.trunc(v / 1_000_000)
  let frac = String(Math.round((v % 1_000_000) / 100)).padStart(4, '0')
  frac = frac.replace(/0+$/, '')
  if (frac.length < 2) frac = frac.padEnd(2, '0')
  return `${yuan}.${frac}`
}

export const PRICE_PATTERN = /^\d+(\.\d{0,4})?$/

/** 综合单价（与后端 pricing.Weights.Composite 一致：按权重加权平均） */
export function composite(hint: Pick<SellHint, 'composite_weights'> | null | undefined, pin: number, pout: number): number {
  const w = hint?.composite_weights ?? { in: 3, out: 1 }
  const sum = w.in + w.out || 1
  return Math.floor((w.in * pin + w.out * pout) / sum)
}

/** 参考价的 N% 并对齐到 100 微元步长 */
export function pctOf(v: number, pct: number): number {
  return Math.max(100, Math.round((v * pct) / 100 / 100) * 100)
}

export interface PriceCheck {
  error?: string
  warn?: string
  lowest?: boolean
}

/** 按「定价校验」检查一对价格（只校验输入、输出两项，同后端） */
export function checkPrice(hint: SellHint | null | undefined, pin: number | null, pout: number | null): PriceCheck {
  if (pin === null || pout === null) return { error: '请填写输入价和输出价（最多 4 位小数）' }
  if (pin <= 0 || pout <= 0) return { error: '价格不能为 0' }
  if (!hint) return {}
  if (pin > hint.cap.price_in_micros_per_m || pout > hint.cap.price_out_micros_per_m) {
    return { error: `不得高于限价上限（输入 ${mpmToYuan(hint.cap.price_in_micros_per_m)} / 输出 ${mpmToYuan(hint.cap.price_out_micros_per_m)}）` }
  }
  const r: PriceCheck = {}
  if (pin < hint.floor.price_in_micros_per_m || pout < hint.floor.price_out_micros_per_m) r.warn = '低于限价下限：将转人工审核并提高抽检频率'
  if (hint.market_min_composite_micros_per_m !== null && composite(hint, pin, pout) < hint.market_min_composite_micros_per_m) r.lowest = true
  if (hint.market_min_composite_micros_per_m === null) r.lowest = true
  return r
}

/* ------------------------- 文案 ------------------------- */

export const TRIGGER_TEXT: Record<string, string> = {
  listing: '上架',
  change: '换 Key / 改配置',
  sample: '持续抽检',
  manual: '卖家申请',
  dispute: '争议触发',
}

export function triggerText(r: Pick<VerificationReport, 'trigger' | 'requested_by'>): string {
  if (r.trigger === 'manual' && r.requested_by === 'operator') return '运营发起'
  return TRIGGER_TEXT[r.trigger] ?? r.trigger
}

export const VERSION_CHANGE_TEXT: Record<string, string> = {
  submit: '提交上架',
  key_change: '更换 Key',
  address_change: '修改接口地址',
  config_change: '修改配置（限速 / 上游模型名）',
  proxy_change: '更换出站代理',
}

export const REVIEW_TYPE_TEXT: Record<string, string> = {
  new: '新上架',
  config_change: '修改配置',
  key_change: '更换 Key',
  address_change: '修改接口地址',
  proxy_change: '更换出站代理',
}

export const REVIEW_STATUS_TEXT: Record<string, string> = {
  await_verify: '等待验真',
  pending: '待人工审核',
  need_more: '要求补充',
  approved: '审核通过',
  rejected: '已驳回',
  withdrawn: '已撤回',
}

export const VERIFY_TEXT: Record<string, string> = {
  none: '未验真',
  verified: '通过',
  rechecking: '复验中',
  suspended: '已暂停',
}

export const PROTOCOL_TEXT: Record<string, string> = { openai: 'OpenAI 兼容', anthropic: 'Anthropic 原生' }

export function verdictColor(v: string | null | undefined): string {
  if (v === 'pass') return 'green'
  if (v === 'fail') return 'red'
  if (v === 'gray') return 'orange'
  return 'gray'
}

/** ppm → 0~1 */
export const ppm = (v: number | null | undefined) => (v === null || v === undefined ? null : v / 1_000_000)

/** 对买家展示的说明：不含手机号、邮箱、微信号、网址 */
export function checkDisplayNote(s: string): string {
  const t = s.trim()
  if (!t) return ''
  if (t.length > 200) return '不超过 200 字'
  if (/1[3-9]\d{9}/.test(t)) return '不能包含手机号'
  if (/[\w.+-]+@[\w-]+\.[\w.]+/.test(t)) return '不能包含邮箱'
  if (/(微信|wechat|vx|v信|weixin)/i.test(t)) return '不能包含微信号'
  if (/(https?:\/\/|www\.|\.(com|cn|net|org|io)\b)/i.test(t)) return '不能包含网址'
  return ''
}
