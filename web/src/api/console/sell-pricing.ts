/**
 * 卖家调价与批量与「申请加入目录」「联系平台」。
 * 字段以后端为准：server/internal/pricing/autoprice.go、catalog/gaps.go、report/contact.go。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, MicroPerMTok } from '../types'
import type { PriceChangeResp } from './sell-listings'

type O = RequestOptions

export type PriceRuleMode = 'guide' | 'market'
export type PriceRuleOutcome = 'changed' | 'unchanged' | 'need_seller' | 'no_quota' | 'repeat' | 'no_reference' | 'not_live'

/** 一条自动调价规则（pricing.PriceRuleDTO） */
export interface PriceRule {
  listing_id: ID
  model_code: string
  mode: PriceRuleMode
  /** guide：指导价的比例（950000 = 95%）；market：比本站当前最低价低的比例（10000 = 1%） */
  ratio_ppm: number
  floor_in_micros_per_m: MicroPerMTok
  floor_out_micros_per_m: MicroPerMTok
  enabled: boolean
  last_run_at: ISOTime | null
  last_outcome: PriceRuleOutcome | null
  last_note: string | null
  suggest_in_micros_per_m: MicroPerMTok | null
  suggest_out_micros_per_m: MicroPerMTok | null
  updated_at: ISOTime
}

export interface PriceRuleInput {
  mode: PriceRuleMode
  ratio_ppm: number
  floor_in_micros_per_m: MicroPerMTok
  floor_out_micros_per_m: MicroPerMTok
  enabled?: boolean
}

export const PRICE_RULE_OUTCOME: Record<PriceRuleOutcome, string> = {
  changed: '已自动调价',
  unchanged: '价格不变',
  need_seller: '需要你确认',
  no_quota: '改价次数用完',
  repeat: '需要你确认',
  no_reference: '没有参考价',
  not_live: '挂牌不在售',
}

export const listPriceRules = (assetId: ID, o?: O) =>
  http.get<{ rules: PriceRule[] }>(p`/console/sell/assets/${assetId}/price-rules`, o)
export const putPriceRule = (listingId: ID, body: PriceRuleInput, o?: O) => http.put<PriceRule>(p`/console/sell/listings/${listingId}/price-rule`, body, o)
export const deletePriceRule = (listingId: ID, o?: O) => http.del<{ deleted: boolean }>(p`/console/sell/listings/${listingId}/price-rule`, o)

export type BatchBasis = 'guide' | 'market' | 'ref'
export interface BatchRow {
  listing_id: ID
  model_code: string
  current_in_micros_per_m: MicroPerMTok
  current_out_micros_per_m: MicroPerMTok
  target_in_micros_per_m: MicroPerMTok | null
  target_out_micros_per_m: MicroPerMTok | null
  kind?: 'decrease' | 'increase' | 'same'
  effective_at?: ISOTime
  changes_left: number
  capped: boolean
  below_floor: boolean
  ok: boolean
  error?: string
}
export interface BatchResp {
  asset_id: ID
  dry_run: boolean
  rows: BatchRow[]
  succeeded: number
  failed: number
}
export const batchPrice = (assetId: ID, body: { basis: BatchBasis; ratio_ppm: number; listing_ids?: ID[]; dry_run?: boolean }, o?: O) =>
  http.post<BatchResp>(p`/console/sell/assets/${assetId}/price-batch`, body, o)
/** 限价上限下调后把超出的输入价、输出价降到上限（卖家自己的改价，占次数） */
export const priceToCap = (listingId: ID, o?: O) => http.post<PriceChangeResp>(p`/console/sell/listings/${listingId}/price-to-cap`, undefined, o)

/** 申请把目录里没有的模型加入目录（记进运营的「目录缺口」） */
export const requestModel = (body: { model_name: string; note?: string }, o?: O) =>
  http.post<{ model_name: string; status: string; message: string }>('/console/sell/model-requests', body, o)
