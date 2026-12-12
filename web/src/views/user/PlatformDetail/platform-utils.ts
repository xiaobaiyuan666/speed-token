/**
 * 上游平台详情与资产详情「成本与同步」页签的纯函数：状态文案、按建议价改价的三种情况、改价结果文案。
 * 三种情况与后端 upcost.DecidePending(auto=false) 同一判定：
 *   1. 没有待生效版本：正常提交；
 *   2. 有待生效涨价，建议价四项都 ≤ 当前价：作为降价提交，同时撤销待生效的涨价；
 *   3. 有待生效涨价，建议价有任一项高于当前价：默认保留原涨价、不提交；卖家可选择重新提交（撤销原涨价，重新公示）。
 */
import type { ApplyResult, ChangeOutcome, ChangeSource, CostListing, PlatformStatus, Price4, SyncMode, SyncState } from '@/api/console/sell-platforms'

/** ISO 时间 → 本地「MM-DD HH:mm」（与 formatTime(v, 'MM-DD HH:mm') 同样式；这里不引 dayjs，便于 node --test） */
export function shortTime(iso: string | null | undefined): string {
  if (!iso) return ''
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const z = (n: number) => String(n).padStart(2, '0')
  return `${z(d.getMonth() + 1)}-${z(d.getDate())} ${z(d.getHours())}:${z(d.getMinutes())}`
}

export const SYNC_MODE_TEXT: Record<SyncMode, string> = { auto: '自动跟随', notify: '仅提醒', off: '关闭' }

/** 成本同步三档的说明小字 */
export const SYNC_MODE_HELP: Record<SyncMode, string> = {
  auto: '上游倍率变化后，系统按「成本 ×（1 + 加价比例）÷（1 − 服务费率）」代为改价：涨价立即提交并照常公示；降价在新成本稳定 6 小时后提交，低于模型限价下限时转为由你确认。',
  notify: '上游倍率变化后只发消息，附新成本与建议售价，由你点「按建议价改价」。',
  off: '不读取上游倍率、用量与余额。',
}

export const COST_SOURCE_TEXT: Record<ChangeSource, string> = {
  billing_api: '倍率接口',
  published: '导入时公布',
  seller: '卖家填写',
  reset: '恢复同步值',
}

export const SYNC_STATE_TEXT: Record<SyncState, string> = {
  pending: '待读取',
  ok: '正常',
  not_read: '未读取',
  unsupported: '上游不支持',
  shape_changed: '返回格式异常',
}
export const SYNC_STATE_COLOR: Record<SyncState, string> = { pending: 'gray', ok: 'green', not_read: 'orange', unsupported: 'gray', shape_changed: 'red' }

export const OUTCOME_TEXT: Record<ChangeOutcome, string> = {
  notified: '已通知',
  repriced: '已按上游成本自动调价',
  paused: '已暂停挂牌',
  resumed: '已恢复挂牌',
  need_seller: '待卖家确认',
  partial: '部分完成',
}

export const PLATFORM_STATUS: Record<PlatformStatus, { label: string; color: string }> = {
  draft: { label: '导入中', color: 'gray' },
  active: { label: '正常', color: 'green' },
  paused: { label: '已整体暂停', color: 'orange' },
}

export type PendingCase = 'normal' | 'decrease' | 'keep'

const KEYS = ['price_in_micros_per_m', 'price_out_micros_per_m', 'price_cache_read_micros_per_m', 'price_cache_write_micros_per_m'] as const

/** 四项都 ≤ 对应项 */
export const allLE = (a: Price4, b: Price4) => KEYS.every((k) => a[k] <= b[k])

/** 按建议价改价属于哪种情况（DecidePending auto=false）；没有当前价时按「正常提交」 */
export function pendingCase(target: Price4, current: Price4 | null, pending: Price4 | null | undefined): PendingCase {
  if (!pending) return 'normal'
  if (current && allLE(target, current)) return 'decrease'
  return 'keep'
}

/** 三种情况的说明（noticeHours：涨价公示小时数） */
export function pendingCaseText(c: PendingCase, noticeHours = 72): string {
  if (c === 'decrease') return '建议价四项都不高于当前价：将作为降价提交，下一个整分钟生效，同时撤销待生效的涨价。'
  if (c === 'keep') return `已有待生效的涨价，建议价有高于当前价的项：默认保留原涨价，不重新提交。再次提交会撤销原涨价，重新公示 ${noticeHours} 小时。`
  return `按建议价提交改价：降价下一个整分钟生效；任一项上涨按涨价处理，公示 ${noticeHours} 小时后生效。计入每 24 小时改价次数。`
}

/** 挂牌行的按建议价改价情况；没有建议价返回 null */
export function listingCase(l: Pick<CostListing, 'suggest' | 'current' | 'pending_increase'>): PendingCase | null {
  if (!l.suggest) return null
  return pendingCase(l.suggest, l.current, l.pending_increase?.prices ?? null)
}

/** 建议价与当前价完全相同 */
export function samePrice(a: Price4 | null | undefined, b: Price4 | null | undefined): boolean {
  return !!a && !!b && KEYS.every((k) => a[k] === b[k])
}

export const APPLY_REASON_TEXT: Record<string, string> = {
  cost_unknown: '成本未知，无法给出建议价',
  same_price: '建议价与当前价相同',
  no_quota: '今日改价次数已用完',
  not_live: '挂牌不在可改价的状态',
  po_listing: '平台采购挂牌不参与改价',
}

/** 一条改价结果的说明 */
export function applyResultText(r: ApplyResult): string {
  if (r.action === 'kept_pending') return '保留原待生效涨价，未重新提交'
  if (r.action === 'skipped') return `未提交：${(r.reason && APPLY_REASON_TEXT[r.reason]) || r.reason || '不需要改价'}`
  const at = r.version ? shortTime(r.version.effective_from) : ''
  if (r.kind === 'increase') return `已提交涨价，公示后${at ? ` ${at} ` : ''}生效`
  return `已提交降价${at ? `，${at} 生效` : ''}`
}

/** 一批结果的汇总：「已提交 2 个，保留原涨价 1 个，未提交 1 个」 */
export function applySummary(rs: ApplyResult[]): string {
  const n = (a: ApplyResult['action']) => rs.filter((r) => r.action === a).length
  const parts: string[] = []
  if (n('submitted')) parts.push(`已提交 ${n('submitted')} 个`)
  if (n('kept_pending')) parts.push(`保留原涨价 ${n('kept_pending')} 个`)
  if (n('skipped')) parts.push(`未提交 ${n('skipped')} 个`)
  return parts.join('，') || '没有需要改价的挂牌'
}

/** 改价预览的变动方向 */
export const REPRICE_KIND_TEXT: Record<string, { label: string; color: string }> = {
  decrease: { label: '降价', color: 'green' },
  increase: { label: '涨价', color: 'orange' },
  same: { label: '不变', color: 'gray' },
  unknown: { label: '成本未知', color: 'gray' },
}

/* ------------------------- 定价方式 ------------------------- */

/**
 * 一条挂牌只显示一个「定价方式」：手动 / 跟随上游成本 / 跟随本站最低价 / 跟随指导价。
 * 判定与后端一致（「设了自动调价规则的挂牌不自动跟随」）：
 *   1. 自动调价规则启用 → 规则的方式（market 跟随本站最低价、guide 跟随指导价）；
 *   2. 否则挂牌开着「跟随上游成本」且所属上游平台成本同步为「自动跟随」→ 跟随上游成本；
 *   3. 其余为手动。开着跟随但平台只提醒 / 关闭、或规则已暂停时，note 写明为什么没有自动改价。
 */
export type PricingModeKey = 'manual' | 'upstream' | 'market' | 'guide'

export const PRICING_MODE_TEXT: Record<PricingModeKey, string> = {
  manual: '手动',
  upstream: '跟随上游成本',
  market: '跟随本站最低价',
  guide: '跟随指导价',
}

/** 价格旁「由 xx 自动维护」 */
export const PRICING_MODE_BY: Record<PricingModeKey, string> = {
  manual: '',
  upstream: '由系统按上游倍率自动维护',
  market: '由自动调价规则每天维护',
  guide: '由自动调价规则每天维护',
}

export interface PricingModeInput {
  rule?: { mode: 'market' | 'guide'; enabled: boolean } | null
  /** 挂牌的「跟随上游成本」开关；不是上游平台的资产传 null / 不传 */
  follow?: boolean | null
  /** 所属上游平台的成本同步方式；读不到传 null（按自动跟随处理：同步是内置规则） */
  syncMode?: SyncMode | null
}

/**
 * 成本页签里一条挂牌的调价规则：资产详情传来的 rules 里有这条就用它；
 * rules 没传、读取失败（空对象）或缺这条时按挂牌行的 price_rule_enabled 兜底（方式未知按「跟随本站最低价」），不显示成「手动」。
 */
export function costListingRule(
  rules: Record<string, { mode: 'market' | 'guide'; enabled: boolean }> | undefined,
  listingId: string,
  priceRuleEnabled: boolean | null | undefined,
): { mode: 'market' | 'guide'; enabled: boolean } | null {
  const r = rules?.[listingId]
  if (r) return r
  return priceRuleEnabled ? { mode: 'market', enabled: true } : null
}

export interface PricingMode {
  key: PricingModeKey
  label: string
  /** 「由 xx 自动维护」；手动为空串 */
  by: string
  /** 补充说明（为什么设了却没有自动改价）；没有为空串 */
  note: string
}

export function pricingMode(x: PricingModeInput): PricingMode {
  const mk = (key: PricingModeKey, note = ''): PricingMode => ({ key, label: PRICING_MODE_TEXT[key], by: PRICING_MODE_BY[key], note })
  if (x.rule?.enabled) return mk(x.rule.mode, x.follow ? '已设自动调价规则，上游成本变化时只提醒、不自动跟随' : '')
  if (x.follow) {
    if (!x.syncMode || x.syncMode === 'auto') return mk('upstream')
    return mk('manual', `已开跟随上游成本，但上游平台的成本同步为「${SYNC_MODE_TEXT[x.syncMode]}」，不会自动改价`)
  }
  return mk('manual', x.rule && !x.rule.enabled ? '自动调价规则已暂停' : '')
}

/** 今日剩余改价次数，区分系统用掉的（系统代调照旧计入每 24 小时次数） */
export function changesLeftText(left: number, bySystem?: number | null): string {
  const sys = bySystem ?? 0
  return sys > 0 ? `今日剩余 ${left} 次（系统自动改价已用 ${sys} 次）` : `今日剩余 ${left} 次`
}

/** 平台的 balance_alert_usd 入参：空串 = null（不提醒） */
export const alertInput = (s: string): string | null => (s.trim() ? s.trim() : null)
