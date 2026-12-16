import { http } from '../http'
import type { ISOTime, Micro, Page } from '../types'

export interface MarketAmounts {
  recharge_micros: Micro
  transfer_micros: Micro
  gift_micros: Micro
  recharge_returned_micros: Micro
  transfer_returned_micros: Micro
  gift_returned_micros: Micro
}

export interface MarketSegment extends MarketAmounts {
  calls: number
  cash_buyers: number
  cash_sellers: number
  repeat_buyers: number
}

export interface MarketCashReport {
  third: MarketSegment
  self: MarketSegment
  excluded: Record<string, number>
  excluded_gross_micros: Micro
}

export type MarketDetail = 'third' | 'self' | 'excluded'

export interface MarketCashCall extends MarketAmounts {
  request_id: string
  request_time: ISOTime
  model_code: string
  reason?: string
}

type Period = { from: string; to: string }

export const getMarketCash = (q: Period) =>
  http.get<MarketCashReport>('/admin/overview/market-cash', { query: { ...q }, silent: true })
export const getMarketCashCalls = (q: Period & { detail: MarketDetail; page: number }) =>
  http.get<Page<MarketCashCall>>('/admin/overview/market-cash', { query: { ...q }, silent: true })
