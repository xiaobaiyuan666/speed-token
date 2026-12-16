import { http, type RequestOptions } from '../http'
import type { ID, ISOTime } from '../types'

export interface SellerOpportunity {
  model_code: string
  asset_id: ID
  asset_name: string
  listing_id?: ID
  sellers: 0 | 1
  watched: boolean
  charged: boolean
  action: 'add' | 'draft' | 'revise' | 'relist' | 'resume' | 'reverify' | 'reprice' | 'check_price'
}

export interface SellerOpportunities {
  ready_demands: number
  stale_demands: number
  items: SellerOpportunity[]
  frozen: boolean
  truncated: boolean
  as_of: ISOTime
}

export const getSellerOpportunities = (opts?: RequestOptions) =>
  http.get<SellerOpportunities>('/console/sell/opportunities', opts)
