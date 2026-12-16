/**
 * 卖家经营分析：GET /api/console/sell/analytics、/api/console/sell/analytics/listings/{id}。
 * 字段以后端 server/internal/market/seller_analytics.go 为准：比例一律 ppm（1,000,000 = 100%），金额微元，单价微元 / 百万 token；
 * 没有数据时为 null（显示「—」）。
 */
import { http, p, type RequestOptions } from '../http'
import type { RecentQuality } from './sell-reports'
import type { ID, Micro } from '../types'

export type FailClass = 'rate_limited' | 'timeout' | 'upstream_5xx' | 'stream_broken' | 'rejected_4xx' | 'client_closed' | 'other'

export interface FailBucket {
  class: FailClass
  label: string
  n: number
}

/** only 只有你 / few 在售较少 / tied_lowest 与别家同为最低价 / cheapest20 最便宜 20% / lower 中间偏便宜 / upper 中间偏贵 / top30 最贵 30% */
export type PriceBand = 'only' | 'few' | 'tied_lowest' | 'cheapest20' | 'lower' | 'upper' | 'top30'

export interface PricePos {
  composite_micros_per_m: number
  /** 比你便宜的其他在售挂牌数 */
  cheaper: number
  same: number
  /** 参与比较的挂牌数（含你自己） */
  total: number
  /** 0 最便宜 … 1,000,000 最贵（同价算一半） */
  pos_ppm: number | null
  band: PriceBand
  band_label: string
  min_composite_micros_per_m: number
  median_composite_micros_per_m: number
}

export interface RouteShare {
  candidate_n: number
  selected_n: number
  share_ppm: number | null
  /** 同模型全部挂牌 Σ选中 ÷ Σ候选（平分基准） */
  model_share_ppm: number | null
}

export interface AnalyticsQuality {
  req_n: number
  success_n: number
  err_429_n: number
  success_rate_ppm: number | null
  ttft_p50_ms: number | null
  model_success_rate_ppm: number | null
  model_ttft_p50_ms: number | null
  model_benchmark_window: '7d' | '30d'
}

/** 本期有正扣费的去重账号，以及至少两个北京自然日有扣费的账号。 */
export interface BuyerCounts {
  paid: number
  repeat: number
}

export interface AnalyticsListing {
  /** 仅波动挂牌返回相邻两小时质量，不随 7 / 30 天周期缩放。 */
  recent?: RecentQuality
  asset_id?: ID
  buyers: BuyerCounts
  listing_id: ID
  short_code: string
  asset_name: string
  model_code: string
  status: string
  price_in_micros: number | null
  price_out_micros: number | null
  route: RouteShare
  price: PricePos | null
  quality: AnalyticsQuality
  income_micros: Micro
  charged_n: number
  fail_n: number
  failures: FailBucket[]
  hints: string[]
}

export interface AnalyticsModel {
  buyers: BuyerCounts
  model_code: string
  listing_n: number
  route: RouteShare
  /** 你被选中 ÷ 该模型全部被选中 */
  market_share_ppm: number | null
  best_price: PricePos | null
  quality: AnalyticsQuality
  income_micros: Micro
  fail_n: number
  failures: FailBucket[]
}

export interface AnalyticsDay {
  paid_buyers: number
  day: string
  candidate_n: number
  selected_n: number
  share_ppm: number | null
  req_n: number
  success_n: number
  err_429_n: number
  success_rate_ppm: number | null
  ttft_p50_ms: number | null
  income_micros: Micro
  fail_n: number
}

export interface SellerAnalytics {
  demands: { responded: number; charged: number }
  buyers: BuyerCounts
  truncated: boolean
  available_models?: string[]
  days: number
  from: string
  to: string
  model?: string
  composite_weights: { in: number; out: number }
  listings: AnalyticsListing[]
  models: AnalyticsModel[]
  trend: AnalyticsDay[]
  failures: FailBucket[]
  notice: string
}

export interface PricePeriod {
  in_micros: Micro
  out_micros: Micro
  cache_read_micros: Micro
  cache_write_micros: Micro
  cache_supported: boolean
  calls: number
  gross_micros: Micro
  income_micros: Micro
  buyers: BuyerCounts
  crosses_day: boolean
  excluded: number
}

export interface PriceEffect {
  start: string
  effective_at: string
  end: string
  before: PricePeriod
  after: PricePeriod
}

export interface SellerListingAnalytics {
  price_changes?: PriceEffect[]
  days: number
  from: string
  to: string
  composite_weights: { in: number; out: number }
  listing: AnalyticsListing
  trend: AnalyticsDay[]
  notice: string
}

export const getSellerAnalytics = (q: { days?: number; model?: string } = {}, opts?: RequestOptions) =>
  http.get<SellerAnalytics>('/console/sell/analytics', { ...opts, query: { days: q.days, model: q.model || undefined } })

export const getListingAnalytics = (id: ID, days?: number, opts?: RequestOptions) =>
  http.get<SellerListingAnalytics>(p`/console/sell/analytics/listings/${id}`, { ...opts, query: { days } })
