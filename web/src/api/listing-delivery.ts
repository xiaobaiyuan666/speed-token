import { http, p, type RequestOptions } from './http'
import type { ID, ISOTime } from './types'

export type ListingWindow = '1h' | '24h' | '7d'

interface DeliveryReport<T> {
  model_code: string
  from: ISOTime
  as_of: ISOTime
  min_samples: number
  items: T[]
}

// 公开报告仅提供在售报价，样本不足时保留请求数，隐藏结果分布和比例。
export interface QuoteDelivery {
  listing_id: ID
  short_code: string
  requests: number
  delivered: number | null
  limited: number | null
  stream_errors: number | null
  delivery_rate_ppm: number | null
}

// 仅运营报告返回，按发生正扣费且未完整交付的最终请求计数。
export interface DeliveryCharges {
  incomplete: number
  full_refund: number
  partial_refund: number
  pending_dispute: number
  blocked: number
}

export interface ListingDelivery {
  charge_review?: DeliveryCharges
  listing_id: ID | null
  short_code: string | null
  status: string | null
  requests: number
  delivered: number
  limited: number
  service_errors: number
  stream_errors: number
  disconnected: number
  other: number
  delivery_rate_ppm: number | null
}

export type QuoteDeliveryReport = DeliveryReport<QuoteDelivery>
export type ListingDeliveryReport = DeliveryReport<ListingDelivery>

export const getQuoteDelivery = (model: string, opts?: RequestOptions) =>
  http.get<QuoteDeliveryReport>(p`/market/models/${model}/delivery`, opts)

export const getMarketListingDelivery = (model: string, window: ListingWindow, asOf: ISOTime, opts?: RequestOptions) =>
  http.get<ListingDeliveryReport>('/admin/market-supply/listing-delivery', { ...opts, query: { model, window, as_of: asOf } })

export const getSellerListingDelivery = (listingId: ID, window: ListingWindow, opts?: RequestOptions) =>
  http.get<ListingDeliveryReport>(p`/console/sell/listings/${listingId}/delivery`, { ...opts, query: { window } })

// 首轮异常按起始挂牌归属，与按最终挂牌统计的交付数不能相加。
interface RetryCounts {
  retried: number
  limited: number
  service_errors: number
  other: number
  recovered: number
}

export interface SellerRetryOrigin extends RetryCounts {
  model_code: string
  listing_id: ID
  short_code: string
}

export interface RetryOrigin extends RetryCounts {
  model_code: string | null
  listing_id: ID | null
  short_code: string | null
  status: string | null
  same_listing: number
  switched_listing: number
  unknown_destination: number
}

export type RetryOriginReport = DeliveryReport<RetryOrigin>
export type SellerRetryReport = DeliveryReport<SellerRetryOrigin>

export const getMarketRetryOrigins = (model: string, window: ListingWindow, asOf: ISOTime, opts?: RequestOptions) =>
  http.get<RetryOriginReport>('/admin/market-supply/retry-origins', { ...opts, query: { model, window, as_of: asOf } })

export const getSellerRetryOrigins = (listingId: ID, window: ListingWindow, asOf: ISOTime, opts?: RequestOptions) =>
  http.get<SellerRetryReport>(p`/console/sell/listings/${listingId}/retry-origins`, { ...opts, query: { window, as_of: asOf } })
