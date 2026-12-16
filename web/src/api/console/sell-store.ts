import { http, type RequestOptions } from '../http'
import type { MicroPerMTok } from '../types'
import type { ModelKind } from '@/utils/model-kind'

export interface StoreListing {
  model_code: string
  short_code: string
  kind: ModelKind
  price_in_micros_per_m: MicroPerMTok | null
  price_out_micros_per_m: MicroPerMTok | null
  eligible: boolean
}

export interface SellerStore {
  seller_ref: string
  visible: boolean
  frozen: boolean
  short_codes: string[]
  items: StoreListing[]
}

const endpoint = '/console/sell/storefront'
export const getSellerStore = (opts?: RequestOptions) => http.get<SellerStore>(endpoint, opts)
export const saveStorePicks = (codes: string[], opts?: RequestOptions) =>
  http.put<SellerStore>(endpoint, { short_codes: codes }, opts)
