import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, MicroPerMTok } from '../types'
import type { ModelKind } from '@/utils/model-kind'

export interface DemandInput {
  model_code: string
  max_in_micros_per_m: MicroPerMTok
  max_out_micros_per_m: MicroPerMTok
}

export interface DemandOffer {
  id: ID
  short_code: string
  seller_name: string
  seller_ref?: string
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  created_at: ISOTime
  active: boolean
  inactive_reason?: 'ended' | 'paused' | 'price_changed' | 'unavailable'
}

export interface DemandAlternative {
  short_code: string
  seller_ref: string
  effective_from: ISOTime
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m: MicroPerMTok | null
  price_cache_write_micros_per_m: MicroPerMTok | null
}

export interface BuyerDemand extends DemandInput {
  id: ID
  kind: ModelKind
  created_at: ISOTime
  expires_at: ISOTime
  closed_at?: ISOTime
  state: 'open' | 'expired' | 'closed'
  offers: DemandOffer[]
  alternatives?: { items: DemandAlternative[]; truncated: boolean }
}

export interface DemandList {
  items: BuyerDemand[]
  as_of: ISOTime
  truncated: boolean
}

export const listDemands = (model?: string, opts?: RequestOptions) =>
  http.get<DemandList>('/console/buy/demands', { ...opts, query: { model } })

export const getDemand = (id: ID, opts?: RequestOptions) =>
  http.get<BuyerDemand>(p`/console/buy/demands/${id}`, opts)

export const publishDemand = (body: DemandInput, opts?: RequestOptions) =>
  http.post<BuyerDemand>('/console/buy/demands', body, { idempotencyKey: true, ...opts })

export const closeDemand = (id: ID, opts?: RequestOptions) =>
  http.post<BuyerDemand>(p`/console/buy/demands/${id}/close`, {}, { idempotencyKey: true, ...opts })
