/**
 * 涨价预告：GET /api/market/price-changes?model=&page=&page_size=（游客可看）。
 * 后端 server/internal/pricing/upcoming.go：在售 / 暂停挂牌已排好、尚未生效、未作废的涨价，按生效时间先后。
 */
import { http, type RequestOptions } from './http'
import type { ISOTime, MicroPerMTok } from './types'

export interface PriceSet {
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  /** 不支持缓存时为 null */
  price_cache_read_micros_per_m: MicroPerMTok | null
  price_cache_write_micros_per_m: MicroPerMTok | null
}

export interface UpcomingRaise {
  short_code: string
  model_code: string
  model_name: string
  vendor: string
  /** 平台自营（采购挂牌） */
  self_operated: boolean
  current: PriceSet
  next: PriceSet
  effective_from: ISOTime
  announced_at: ISOTime
}

export interface UpcomingRaiseList {
  items: UpcomingRaise[]
  total: number
  page: number
  page_size: number
}

export const getUpcomingRaises = (q: { model?: string; page?: number; page_size?: number } = {}, opts?: RequestOptions) =>
  http.get<UpcomingRaiseList>('/market/price-changes', {
    ...opts,
    skipAuthRedirect: true,
    query: { model: q.model || undefined, page: q.page, page_size: q.page_size },
  })
