import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page } from '../types'

export interface DemandCharge {
  request_id: ID
  request_time: ISOTime
  short_code: string
  cost_micros: Micro
}

export const getDemandCharges = (id: ID, page: number, size: number, opts?: RequestOptions) =>
  http.get<Page<DemandCharge>>(p`/console/buy/demands/${id}/charges`, { ...opts, query: { page, page_size: size } })
