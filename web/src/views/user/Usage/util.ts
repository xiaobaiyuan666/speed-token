/**
 * 「我的买入」四个页面（–）共用的小工具，只给这几个页面用。
 */
import { isApiError } from '@/api/errors'
import { getTicker } from '@/api/market'
import { getRouting } from '@/api/console/routing'
import { getQuickBuy } from '@/api/console/hall'
import { listCatalogModels } from '@/api/console/models'
import { useSessionStore } from '@/stores/session'
import type { BillingState } from '@/api/console/usage'

const SERVER_TEXT_CODES = new Set(['invalid_request', 'conflict', 'not_found', 'too_many_requests', 'request_too_large', 'forbidden'])
const HAS_CJK = /[一-龥]/

/**
 * 错误提示：通用码（invalid_request、conflict…）的中文映射过于笼统，后端给了中文 message 时优先用它
 * （如「模型 xx 不在模型目录内」「已有进行中的争议包含该请求」）。401 返回空串（已跳登录，不再提示）。
 */
export function errMsg(e: unknown, fallback = '操作失败，请稍后再试'): string {
  if (!isApiError(e)) return fallback
  if (e.status === 401) return ''
  if (SERVER_TEXT_CODES.has(e.code) && e.serverMessage && HAS_CJK.test(e.serverMessage)) {
    return e.requestId ? `${e.serverMessage}（请求 ID：${e.requestId}）` : e.serverMessage
  }
  return e.display
}

/** 后端计费状态码 → StatusTag kind="billing" 的值（utils/status.ts BILLING_STATUS） */
const BILLING_TAG: Record<BillingState, string | null> = {
  charged: 'billed',
  charged_estimated: 'billed_estimated',
  charged_platform: 'billed_platform',
  failed: 'failed',
  blocked: 'blocked',
  probe: null,
}
export const billingTag = (s: BillingState | string) => BILLING_TAG[s as BillingState] ?? null

/** 计费状态筛选项（值为后端码） */
export const BILLING_OPTIONS: { label: string; value: Exclude<BillingState, 'probe'> }[] = [
  { label: '已计费', value: 'charged' },
  { label: '已计费·估算', value: 'charged_estimated' },
  { label: '已计费·按平台计数', value: 'charged_platform' },
  { label: '未计费·失败', value: 'failed' },
  { label: '未计费·拦截', value: 'blocked' },
]

export interface ModelOption {
  value: string
  label: string
}

/**
 * 模型选项：用户侧只读目录 GET /api/console/models（启用中的模型）。目录接口失败时退回旧拼法
 * （行情表 + 路由偏好里没有官方直连挂牌的模型），保证下拉不空。
 * 目录有一百多个模型、在售的只有十几个，同时读行情表：在售的排前面，没有在售挂牌的标「暂无在售」
 * （行情表读不到时不标、照旧按名字排）。
 */
export async function loadModelOptions(): Promise<ModelOption[]> {
  const map = new Map<string, string>()
  const tickerP = getTicker(undefined, { silent: true })
  let onSale: Set<string> | null = null
  try {
    const c = await listCatalogModels(undefined, { silent: true })
    for (const m of c.items ?? []) map.set(m.model_code, m.display_name || m.model_code)
  } catch {
    const routing = await Promise.allSettled([getRouting({ silent: true })])
    if (routing[0].status === 'fulfilled') {
      for (const m of routing[0].value.models_without_official ?? []) if (!map.has(m.model_code)) map.set(m.model_code, m.display_name || m.model_code)
    }
  }
  try {
    const t = await tickerP
    onSale = new Set<string>()
    for (const r of t.data?.items ?? []) {
      if (!map.has(r.model_code)) map.set(r.model_code, r.display_name || r.model_code)
      if (r.listing_count > 0) onSale.add(r.model_code)
    }
  } catch {
    onSale = null
  }
  const sale = (code: string) => (onSale ? onSale.has(code) : true)
  return [...map.entries()]
    .sort((a, b) => Number(sale(b[0])) - Number(sale(a[0])) || a[0].localeCompare(b[0]))
    .map(([value, name]) => ({
      value,
      label: (name && name !== value ? `${value}（${name}）` : value) + (sale(value) ? '' : ' · 暂无在售'),
    }))
}

/**
 * OpenAI 格式接入地址（…/v1）。后端只在快速买入面板接口里返回 base_url（需要一个模型名），
 * 拿行情表第一个模型去取；取不到时用当前站点地址兜底。
 */
export async function loadBaseUrl(): Promise<string> {
  const fallback = `${window.location.origin}/v1`
  // 优先用会话里的 api_base_url（GET /api/console/me）；旧接口没有时再借快速买入接口取
  const fromMe = useSessionStore().account?.api_base_url
  if (fromMe) return fromMe
  try {
    const t = await getTicker(undefined, { silent: true })
    const model = t.data?.items?.[0]?.model_code
    if (!model) return fallback
    const qb = await getQuickBuy({ model }, { silent: true })
    return qb.base_url || fallback
  } catch {
    return fallback
  }
}
