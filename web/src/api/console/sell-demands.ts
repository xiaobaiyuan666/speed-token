import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, MicroPerMTok, Page } from '../types'
import type { ModelKind } from '@/utils/model-kind'
import type { DemandOffer } from './buy-demands'

interface Quote {
  short_code: string
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
}

export interface DemandCandidate extends Quote {
  price_id: ID
  asset_name: string
}

export type SellerDemandOffer = DemandOffer

export interface SellerDemand {
  id: ID
  model_code: string
  kind: ModelKind
  max_in_micros_per_m: MicroPerMTok
  max_out_micros_per_m: MicroPerMTok
  created_at: ISOTime
  expires_at: ISOTime
  ready: boolean
  offer?: SellerDemandOffer
}

export interface SellerDemands extends Page<SellerDemand> {
  as_of: ISOTime
  frozen: boolean
  alerts_enabled: boolean
}

export interface DemandCandidates {
  items: DemandCandidate[]
  as_of: ISOTime
  truncated: boolean
}

export const getSellerDemands = (query: { page: number; page_size: number; model: string; mine?: number; ready?: number; stale?: number }, opts?: RequestOptions) =>
  http.get<SellerDemands>('/console/sell/demands', { ...opts, query })

export const setDemandAlerts = (enabled: boolean, opts?: RequestOptions) =>
  http.put<{ enabled: boolean }>('/console/sell/demand-alerts', { enabled }, opts)

export const getDemandCandidates = (id: ID, opts?: RequestOptions) =>
  http.get<DemandCandidates>(p`/console/sell/demands/${id}/listings`, opts)

export const respondToDemand = (id: ID, quote: Pick<DemandCandidate, 'short_code' | 'price_id'>, opts?: RequestOptions) =>
  http.post<SellerDemandOffer>(p`/console/sell/demands/${id}/offers`,
    { short_code: quote.short_code, price_id: quote.price_id }, { idempotencyKey: true, ...opts })
