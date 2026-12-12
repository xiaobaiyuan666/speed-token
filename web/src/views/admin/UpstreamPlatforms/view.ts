/**
 * 管理端「上游平台」页的纯函数：倍率、单价、净利润率、待确认项、读取失败的文字。不依赖 Vue 与接口，便于 node --test（tests/ux2-supply.test.ts）。
 */
import type { SelfOpPausedItem, UpstreamPendingItem } from '../../../api/admin/upstream'

const SYNC_FAIL_TEXT: Record<string, string> = { not_read: '未读取', unsupported: '上游不支持', shape_changed: '返回格式异常' }

/** ppm 倍率 → 「×0.8」；null 显示「—」 */
export function multText(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined) return '—'
  return '×' + String(Number((ppm / 1_000_000).toFixed(4)))
}

/** 微元 / 百万 token → 「¥12.34」；null 显示「—」 */
export function perMText(micros: number | null | undefined): string {
  if (micros === null || micros === undefined) return '—'
  return '¥' + (micros / 1_000_000).toFixed(micros % 10_000 === 0 ? 2 : 4)
}

/** 净利润率 ppm → 「12.5%」；null 显示「—」 */
export function marginText(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined) return '—'
  return `${(ppm / 10_000).toFixed(1)}%`
}

export const PENDING_KIND_TEXT: Record<UpstreamPendingItem['kind'], string> = {
  anomaly: '降幅异常待确认',
  need_seller: '改价待确认',
}

/** 读取失败的状态文字（未读取 / 上游不支持 / 返回格式异常） */
export const syncFailText = (state: string): string => SYNC_FAIL_TEXT[state] ?? state

/** 「进入托管账号处理」的地址：带上卖家 ID，托管账号页直接打开该账号的两步验证弹窗 */
export const managedEnterTarget = (sellerID: string): string => `/admin/managed-accounts?enter=${encodeURIComponent(sellerID)}`

/** 已暂停多久（「3 天 5 小时」「4 小时」「35 分钟」） */
export function pausedForText(pausedAt: string, now: number = Date.now()): string {
  const mins = Math.max(0, Math.floor((now - new Date(pausedAt).getTime()) / 60_000))
  if (mins < 60) return `${mins} 分钟`
  const h = Math.floor(mins / 60)
  if (h < 24) return `${h} 小时`
  const d = Math.floor(h / 24)
  return h % 24 ? `${d} 天 ${h % 24} 小时` : `${d} 天`
}

const RETEST_ERROR_TEXT: Record<string, string> = {
  ttft_exceeded: '首字超时',
  bad_response: '上游回包异常',
  timeout: '请求超时',
  upstream_error: '上游报错',
  connect_failed: '连接失败',
}

/** 自动重测状态一句话（正在验真 / 已转人工 / 已停止 / 第 N 次、下次时间） */
export function retestStateText(it: SelfOpPausedItem, fmt: (iso: string) => string): string {
  if (it.last_running) return '验真进行中'
  if (it.retest_human_reason) return `已转人工：${it.retest_human_reason}`
  if (!it.retest_next_at) return it.retest_attempts ? `已停止自动重测（已试 ${it.retest_attempts} 次），需手动重新验真` : '没有自动重测，需手动重新验真'
  return `自动重测第 ${it.retest_attempts + 1} 次，${fmt(it.retest_next_at)} 进行`
}

/** 暂停后最近一次验真结论 */
export function lastVerifyText(it: SelfOpPausedItem): string {
  if (it.last_verdict === null) return it.last_running ? '进行中' : '暂停后还没有验真'
  if (it.last_verdict === 1) return '通过'
  if (it.last_verdict === 3) return '灰区'
  return it.last_error ? `未通过：${RETEST_ERROR_TEXT[it.last_error] ?? '其他原因'}` : '未通过'
}

/** 微元 → 「¥1.23」（盈亏用，保留两位；负数带负号） */
export function yuanText(micros: number | null | undefined): string {
  if (micros === null || micros === undefined) return '—'
  const v = micros / 1_000_000
  return (v < 0 ? '-¥' : '¥') + Math.abs(v).toFixed(2)
}
