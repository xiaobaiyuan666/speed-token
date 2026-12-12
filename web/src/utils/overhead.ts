/**
 * 附加提示词的展示文案。卖家上游（中转）每次请求固定注入的输入 token 由平台验真实测（V17），挂牌选择由谁承担：
 * - seller「纯净计费」：计费时扣除实测附加量，买家只按自己的 token 付费；
 * - buyer「附加提示词由买家承担」：附加量计入买家费用，挂牌公示「每次附加约 N 输入 token · 每次约 ¥x」；默认智能路由不选中。
 * 附加量按请求内容可能在几档之间跳，平台测分布：展示「每次附加约 min～max token」，max − min 足够大时标「附加量不固定」；
 * 计费扣减上限、核对、余额预检用 max，比价用中位数。
 * 「每次约 ¥x」= 中位数 ×（命中比例 × 缓存读价 +（1 − 命中比例）× 输入价），另显示「最高 ¥y」= max × 输入价；只是展示折算，不是按次计价。
 */
import type { Micro, OverheadBearer } from '@/api/types'
import { EMPTY, formatMoney, formatTime, formatTokens, formatTokensShort } from './format'

export const OVERHEAD_BEARER_LABEL: Record<OverheadBearer, string> = {
  seller: '纯净计费',
  buyer: '附加提示词由买家承担',
}

/** 选项说明（第 2 步、修改配置） */
export const OVERHEAD_BEARER_HELP: Record<OverheadBearer, string> = {
  seller: '推荐。平台按实测扣除你的上游每次注入的附加提示词，买家只按自己的 token 付费，你的挂牌参与默认智能路由。',
  buyer:
    '附加提示词计入买家费用，报价表公示「每次附加约 N 输入 token · 每次约 ¥x」。默认智能路由不会选中你的挂牌（买家打开「允许附加提示词的挂牌」或用「模型名@短码」指定才会成交）；每次多出的输入也会占用你声明的 TPM。',
}

/** 每次固定成本：微元 → 「¥0.264」（最多 4 位小数，去掉末尾 0，至少 2 位） */
export function formatPerRequest(v: Micro | null | undefined): string {
  if (v === null || v === undefined) return EMPTY
  const s = formatMoney(v, 4)
  if (s === EMPTY) return s
  return s.replace(/(\.\d\d\d?)0+$/, '$1').replace(/(\.\d\d)0$/, '$1')
}

/** 实测附加量：null = 未实测；0 = 纯净；否则「约 22,000 token」 */
export function formatOverheadTokens(n: number | null | undefined): string {
  if (n === null || n === undefined) return '未实测'
  if (n === 0) return '0（无附加）'
  return `约 ${formatTokens(n)} token`
}

/**
 * 附加量区间：min 与 max 相同或缺省时「22,000」，否则「4,100～22,860」。short 时用 K 简写（报价表）。
 */
export function overheadSpan(min: number | null | undefined, max: number | null | undefined, short = false): string {
  if (max === null || max === undefined) return EMPTY
  const f = short ? (n: number) => formatTokensShort(n) : formatTokens
  if (min === null || min === undefined || min >= max) return f(max)
  return `${f(min)}～${f(max)}`
}

/** 实测附加量分布：null = 未实测；0 = 纯净；否则「约 4,100～22,860 token（不固定）」 */
export function formatOverheadDist(min: number | null | undefined, max: number | null | undefined, unstable?: boolean): string {
  if (max === null || max === undefined) return '未实测'
  if (max === 0) return '0（无附加）'
  return `约 ${overheadSpan(min, max)} token${unstable ? '（不固定）' : ''}`
}

/** 「每次约 ¥0.005（最高 ¥0.046）」：期望值与全价上限相同或缺上限时只写期望值 */
export function perRequestText(expected: Micro | null | undefined, maxMicros?: Micro | null): string {
  if (expected === null || expected === undefined) return EMPTY
  const e = `每次约 ${formatPerRequest(expected)}`
  if (maxMicros === null || maxMicros === undefined || String(maxMicros) === String(expected)) return e
  return `${e}（最高 ${formatPerRequest(maxMicros)}）`
}

/**
 * 附加部分缓存命中说明「附加部分约 96% 命中上游缓存（按买家实际流量）」；未知为空串。
 * 买家流量样本不足时是估算：探活样本（「按平台定时探测估算」）或验真第一次请求（「按验真估算」）。
 */
export function cacheHitText(ppm: number | null | undefined, source?: string | null): string {
  if (ppm === null || ppm === undefined) return ''
  const pct = Math.round(ppm / 10_000)
  const from = source === 'traffic' ? '按买家实际流量' : source === 'liveness' ? '买家流量不足，按平台定时探测估算' : '买家流量不足，按验真估算'
  return `附加部分约 ${pct}% 命中上游缓存（${from}）`
}

/** 附加量分布（报价表行、挂牌 DTO 共用的字段形状） */
export interface OverheadDistLike {
  min?: number | null
  max?: number | null
  unstable?: boolean
}

/**
 * 挂牌的附加提示词标签（报价表）：
 * seller →「纯净计费」；buyer →「每次附加约 min～max 输入 token · 每次约 ¥x（最高 ¥y）」（未实测或为 0 时只写「附加提示词由买家承担」）。
 */
export function overheadTag(
  bearer: OverheadBearer | null | undefined,
  dist: OverheadDistLike,
  costMicros: Micro | null | undefined,
  costMaxMicros?: Micro | null,
): string {
  if (bearer !== 'buyer') return OVERHEAD_BEARER_LABEL.seller
  if (!dist.max) return OVERHEAD_BEARER_LABEL.buyer
  const cost = costMicros !== null && costMicros !== undefined ? ` · ${perRequestText(costMicros, costMaxMicros)}` : ''
  return `每次附加约 ${overheadSpan(dist.min, dist.max)} 输入 token${cost}${dist.unstable ? ' · 附加量不固定' : ''}`
}

/** 「附加量不固定」的说明（报价表悬停、挂牌详情、审核抽屉） */
export const OVERHEAD_UNSTABLE_HELP =
  '附加量不固定：上游按请求内容注入不同长度的附加提示词。计费扣减与计量核对按上限计，比价按中位数计；实际每次的附加量在区间内变化。'


/** 公示中的承担方式变更：「2026-11-13 15:00 起附加提示词计入」 */
export function pendingBearerText(pending: OverheadBearer | null | undefined, at: string | null | undefined): string {
  if (!pending || !at) return ''
  return pending === 'buyer' ? `${formatTime(at, 'YYYY-MM-DD HH:mm')} 起附加提示词计入` : `${formatTime(at, 'YYYY-MM-DD HH:mm')} 起改为纯净计费`
}

/**
 * 调用日志里的附加提示词说明：seller「已扣除附加 N（不计费）」，buyer「含附加 N」；没有附加量时为空串。
 */
export function logOverheadText(bearer: OverheadBearer | null | undefined, tokens: number | null | undefined): string {
  if (!tokens || !bearer) return ''
  return bearer === 'seller' ? `已扣除附加 ${formatTokens(tokens)}（不计费）` : `含附加 ${formatTokens(tokens)}`
}
