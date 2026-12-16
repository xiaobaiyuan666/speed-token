import type { ListingDeliveryReport, ListingWindow, SellerRetryOrigin, SellerRetryReport } from '@/api/listing-delivery'
import type { QualityItem, SellDeliveryOutcome } from '@/api/console/sell-reports'

export const periods = { '1h': '近 1 小时', '24h': '近 24 小时', '7d': '近 7 天' } satisfies Record<ListingWindow, string>
export const outcomes = {
  delivered: '完整交付', limited: '限流', service_errors: '服务失败', stream_errors: '断流', disconnected: '客户端断开', other: '其他',
} satisfies Record<Exclude<SellDeliveryOutcome, 'all'>, string>
export const resultKeys = Object.keys(outcomes) as (keyof typeof outcomes)[]

export function readPeriod(value: unknown): ListingWindow | undefined {
  return typeof value === 'string' && Object.hasOwn(periods, value) ? value as ListingWindow : undefined
}

// 复用服务端原始时间戳。转成 Date 后重新输出会丢失毫秒以下的精度。
function sameWindow(window: ListingWindow, from: string, to: string) {
  const hours = { '1h': 1, '24h': 24, '7d': 168 }
  const stamp = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.(\d{1,9}))?(?:Z|[+-]\d{2}:\d{2})$/
  const a = stamp.exec(from)
  const b = stamp.exec(to)
  return !!a && !!b && (a[1] ?? '').padEnd(9, '0') === (b[1] ?? '').padEnd(9, '0') &&
    Date.parse(to) - Date.parse(from) === hours[window] * 3600000
}

export function deliveryPeriod(q: Record<string, unknown>) {
  const window = readPeriod(q.delivery_window)
  const { delivery_from: from, delivery_until: to, delivery_outcome: outcome } = q
  if (!window || typeof from !== 'string' || typeof to !== 'string' || !sameWindow(window, from, to) ||
      typeof outcome !== 'string' || (outcome !== 'all' && !Object.hasOwn(outcomes, outcome))) return null
  return { window, from, to, outcome: outcome as SellDeliveryOutcome }
}

type Listing = Pick<QualityItem, 'listing_id' | 'model_code' | 'short_code'>

export function validDelivery(data: ListingDeliveryReport, item: Listing, window: ListingWindow) {
  if (data?.model_code !== item.model_code || !sameWindow(window, data.from, data.as_of) ||
      !Number.isSafeInteger(data.min_samples) || data.min_samples < 0 || !Array.isArray(data.items) || data.items.length !== 1) return false
  const d = data.items[0]
  if (d?.listing_id !== item.listing_id || d.short_code !== item.short_code ||
      !resultKeys.every(k => Number.isSafeInteger(d[k]) && d[k] >= 0) ||
      !Number.isSafeInteger(d.requests) || d.requests !== resultKeys.reduce((n, k) => n + d[k], 0)) return false
  const rate = d.delivery_rate_ppm
  return d.requests === 0 ? rate === null : rate !== null && Number.isSafeInteger(rate) && rate >= 0 && rate <= 1_000_000 &&
    Math.abs(rate - d.delivered / d.requests * 1_000_000) <= 1
}

// 首轮异常按发起重试的挂牌统计。即使本挂牌最终交付记录为零，也可能有重试。
export function retryOrigin(data: SellerRetryReport, parent: ListingDeliveryReport): SellerRetryOrigin | undefined {
  if (data?.model_code !== parent.model_code || data.from !== parent.from || data.as_of !== parent.as_of ||
      !Array.isArray(data.items) || data.items.length !== 1) return
  const row = data.items[0]
  const listing = parent.items[0]
  if (!row || !listing || row.model_code !== parent.model_code || row.listing_id !== listing.listing_id ||
      row.short_code !== listing.short_code) return
  const { limited, service_errors, other, retried, recovered } = row
  if (![limited, service_errors, other, retried, recovered].every(n => Number.isSafeInteger(n) && n >= 0) ||
      limited + service_errors + other !== retried || recovered > retried) return
  return row
}

export function retryAdvice({ limited, service_errors, other }: SellerRetryOrigin) {
  const top = Math.max(limited, service_errors, other)
  if (!top) return ''
  if (limited === top && service_errors === top) return '先核对上游限额和响应耗时。'
  if (limited === top) return '先核对上游每分钟请求数和 Token 限额。'
  if (service_errors === top) return '先检查上游可用性和响应超时。'
  return '先核对上游模型名和接口权限。'
}
