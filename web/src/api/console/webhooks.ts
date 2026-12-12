/**
 * 买家 Webhook（/api/console/buy/webhooks*）。
 * 字段以后端 server/internal/webhook/module.go 的 DTO / DeliveryDTO 为准。签名密钥只在创建 / 重置的响应里出现一次。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Page, PageQuery } from '../types'

export type WebhookEvent = 'key.quota_threshold' | 'key.quota_exhausted' | 'balance.low' | 'listing.price_raise' | 'listing.delisted' | 'project.budget_threshold'
export type DeliveryStatus = 'pending' | 'sent' | 'failed' | 'skipped'

export interface WebhookDelivery {
  /** whd_… 也是请求头 X-ST-Delivery 与请求体 id */
  id: ID
  event: WebhookEvent | 'webhook.test'
  test: boolean
  status: DeliveryStatus
  attempts: number
  http_status: number | null
  last_error: string | null
  duration_ms: number | null
  /** 实际发出的请求体 */
  payload: Record<string, unknown>
  created_at: ISOTime
  last_try_at: ISOTime | null
  delivered_at: ISOTime | null
}

export interface Webhook {
  /** whk_… */
  id: ID
  url: string
  /** 订阅的事件；空数组 = 全部事件 */
  events: WebhookEvent[]
  enabled: boolean
  remark: string | null
  /** whsec_****abcd */
  secret_masked: string
  created_at: ISOTime
  updated_at: ISOTime
  last_delivery: WebhookDelivery | null
  /** 近 7 天 */
  stats: { sent: number; failed: number }
}

export interface WebhookCreated extends Webhook {
  /** 明文签名密钥，只出现这一次 */
  secret: string
}

export interface WebhookList {
  items: Webhook[]
  /** 每账号上限 3 */
  limit: number
  events: { code: WebhookEvent; label: string }[]
  /** 开发 / 测试环境放行 http 与本机地址 */
  allow_http: boolean
  signature_header: string
  max_attempts: number
  timeout_seconds: number
}

export interface WebhookInput {
  url: string
  events?: WebhookEvent[]
  remark?: string | null
}
export type WebhookPatch = Partial<WebhookInput> & { enabled?: boolean }

export const listWebhooks = (opts?: RequestOptions) => http.get<WebhookList>('/console/buy/webhooks', opts)
export const createWebhook = (body: WebhookInput, opts?: RequestOptions) => http.post<WebhookCreated>('/console/buy/webhooks', body, opts)
export const updateWebhook = (id: ID, body: WebhookPatch, opts?: RequestOptions) => http.patch<Webhook>(p`/console/buy/webhooks/${id}`, body, opts)
export const deleteWebhook = (id: ID, opts?: RequestOptions) => http.del<void>(p`/console/buy/webhooks/${id}`, opts)
export const rotateWebhookSecret = (id: ID, opts?: RequestOptions) =>
  http.post<WebhookCreated>(p`/console/buy/webhooks/${id}/rotate-secret`, undefined, opts)
export const testWebhook = (id: ID, opts?: RequestOptions) => http.post<WebhookDelivery>(p`/console/buy/webhooks/${id}/test`, undefined, opts)
export const listDeliveries = (id: ID, q?: PageQuery, opts?: RequestOptions) =>
  http.get<Page<WebhookDelivery>>(p`/console/buy/webhooks/${id}/deliveries`, { ...opts, query: { ...q } })
export const redeliver = (id: ID, opts?: RequestOptions) =>
  http.post<WebhookDelivery>(p`/console/buy/webhooks/deliveries/${id}/redeliver`, undefined, opts)
