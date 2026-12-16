import { http, p, type RequestOptions } from '../http'
import type { ID, OverheadBearer, SourceTag } from '../types'
import type { QualityTier, QuoteRow } from '../market'
import type { ModelKind } from '@/utils/model-kind'
import type { CallLog } from './usage'
import type { ComparisonHistory, UnavailableListing } from './usage-compare'

export type BuyerPrice = Pick<QuoteRow, 'price_in_micros_per_m' | 'price_out_micros_per_m' |
  'price_cache_read_micros_per_m' | 'price_cache_write_micros_per_m'> & {
  overhead_bearer: OverheadBearer | null
}

export type QuoteCall = { request_id: string; request_time: string }

export type QuoteIssue = QuoteCall & {
  outcome: 'limited' | 'service_errors' | 'stream_errors' | 'disconnected' | 'other'
  cost_micros: string
  recovery?: QuoteCall
}

export interface InterruptedCharge extends QuoteCall {
  outcome: QuoteIssue['outcome']
  cost_micros: string
  returned_micros: string
  net_micros: string
  dispute_id?: ID
  dispute_active: boolean
  dispute_deadline?: string
  can_check: boolean
}

export interface RepeatPlan {
  alerts_enabled: boolean
  budget_alerts_enabled?: boolean
  days: 7 | 30
  budget_micros?: string
  change?: 'restored' | 'repriced' | 'unavailable'
}

export interface BuyerQuote {
  repeat_version?: string
  repeat_plan?: RepeatPlan
  interrupted_charges?: number
  interrupted_net_micros?: string
  returned_micros?: string
  net_micros?: string
  listing_id: ID
  short_code: string
  model_code: string
  kind: ModelKind
  model_enabled: boolean
  seller_ref?: string
  source_tag?: SourceTag
  pinned: boolean
  reason: UnavailableListing['reason'] | null
  current: BuyerPrice | null
  previous: BuyerPrice | null
  success: number
  failed: number
  limited: number
  disconnected: number
  cost_micros: string
  last_paid: string | null
  request_id: string | null
  last_key_id?: ID | null
  last_incomplete?: QuoteIssue
  comparison_request?: QuoteCall | null
}

export type BuyerQuotes = { items: BuyerQuote[]; total: number }

export const getBuyerQuotes = (query: { q?: string; page?: number; page_size?: number; pinned?: 1; interrupted?: 1; listing?: ID }, opts?: RequestOptions) =>
  http.get<BuyerQuotes>('/console/buy/quotes', { ...opts, query })

interface PinUpdate {
  pinned: boolean
  repeat_version?: string
  repeat_plan?: Pick<RepeatPlan, 'days' | 'budget_micros' | 'alerts_enabled' | 'budget_alerts_enabled'> & { reference_price_id?: ID }
  clear_plan?: boolean
}

export const setQuotePin = (listing: ID, data: PinUpdate, opts?: RequestOptions) =>
  http.put<{ pinned: boolean; repeat_version?: string }>(p`/console/buy/quotes/${listing}/pin`, data, opts)

export const getQuoteInterruptions = (listing: ID, page: number, size: number, opts?: RequestOptions) =>
  http.get<{ items: InterruptedCharge[]; total: number; as_of: string }>(p`/console/buy/quotes/${listing}/interruptions`,
    { ...opts, query: { page, page_size: size } })

export interface RepeatReport {
  repeat_version?: string
  reference_price_id?: ID
  reference_quality_tier?: QualityTier
  history: ComparisonHistory
  archived: boolean
  last_paid: QuoteCall
  last_key_id?: ID
  call_type: CallLog['call_type']
  stream: boolean
  relisted_at?: string
  offers: { listing_id: ID; price_id: ID; seller_ref: string; same_seller: boolean; overhead_bearer: OverheadBearer; source_tag: SourceTag }[]
}

export const getQuoteRepeat = (listing: ID, days: 7 | 30, opts?: RequestOptions) =>
  http.get<RepeatReport>(p`/console/buy/quotes/${listing}/repeat`, { ...opts, query: { days } })
