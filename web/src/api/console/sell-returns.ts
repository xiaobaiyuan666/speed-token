import { http, type RequestOptions } from '../http'
import type { ID } from '../types'
import type { ReturnDays, ReturnReport } from '../market-returns'

export const getSellerReturns = (q: { days: ReturnDays; model?: string; listing_id?: ID }, opts?: RequestOptions) =>
  http.get<ReturnReport>('/console/sell/returns', { ...opts, query: { ...q, model: q.model || undefined } })
