/**
 * 上游平台、导入上游平台、上游平台详情；资产详情「成本与同步」页签。
 * 接口契约：（/api/console/sell/platforms*、/sell/assets/{id}/cost*、
 * /sell/listings/{id}/follow-upstream）。后端：server/internal/asset/platform_*.go。
 * 约定：金额整数（微元 / 百万 token）；倍率、汇率、加价同时给 ppm 整数和十进制字符串；余额纳美元（1 美元 = 1e9）。
 * 成本、倍率、利润只给卖家本人看；访问令牌只在请求体里出现一次，不进 pinia、不进 localStorage（调用方请求后立即清空）。
 */
import type { MatchCandidate, MatchedBy } from './models'
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, PageQuery, Ppm, Protocol, ProxyInput, ProxyView } from '../types'
import type { ListingDraftRow } from './sell-quick'
import type { ListingStatusCode, PriceVersion } from './sell-listings'

type O = RequestOptions | undefined

export type PlatformType = 'sub2api' | 'newapi' | 'generic'
export type PlatformStatus = 'draft' | 'active' | 'paused'
export type SyncMode = 'off' | 'notify' | 'auto'
/** 生效倍率来源：卖家填写 / 导入时公布 / 倍率接口 */
export type CostSource = 'seller' | 'published' | 'billing_api'
/** 变动记录来源另有 reset（恢复同步值） */
export type ChangeSource = CostSource | 'reset'
export type SyncState = 'pending' | 'ok' | 'not_read' | 'unsupported' | 'shape_changed'
export type ChangeOutcome = 'notified' | 'repriced' | 'paused' | 'resumed' | 'need_seller' | 'partial'

/** 四项单价（微元 / 百万 token） */
export interface Price4 {
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m: MicroPerMTok
  price_cache_write_micros_per_m: MicroPerMTok
}

/** 成本四项；未知为 null */
export interface Cost4 {
  in: MicroPerMTok | null
  out: MicroPerMTok | null
  cache_read: MicroPerMTok | null
  cache_write: MicroPerMTok | null
}

export interface PlatformDTO {
  id: ID
  name: string
  base_url: string
  base_host: string
  platform_type: PlatformType
  status: PlatformStatus
  proxy: ProxyView | null
  recharge_fx: string
  recharge_fx_ppm: Ppm
  bill_currency: 'USD'
  markup_percent: string
  markup_ppm: Ppm
  fee_rate_ppm: Ppm
  sync_mode: SyncMode
  sync_consent_at: ISOTime | null
  pause_on_loss: boolean
  sync_caps: { billing: boolean; usage: boolean } | null
  caps_checked_at: ISOTime | null
  balance_key_asset_id: ID | null
  /** 纳美元；null = 不提醒 */
  balance_alert_usd_nano: number | null
  groups_n: number
  listed_n: number
  verifying_n: number
  paused_n: number
  /** 验真未通过（驳回）的挂牌数；不计入以上各项 */
  rejected_n?: number
  /** 上游成本同步是内置规则，恒为 true（字段保留兼容） */
  sync_enabled: boolean
  created_at: ISOTime
  updated_at: ISOTime
}

export interface CreatePlatformReq {
  name: string
  base_url: string
  /** 是否配出站代理：代理明文不在这一步提交，第二步建分组时随请求提交 */
  use_proxy: boolean
  /** 传值时跳过识别 */
  platform_type?: PlatformType | null
  recharge_fx: string
  markup_percent: string
  sync_consent: boolean
  sync_mode?: SyncMode
}

export interface DetectResult {
  platform_type: PlatformType
  group_read_supported: boolean
  error: string | null
}

export interface CreatePlatformResp {
  platform: PlatformDTO
  detect: DetectResult
}

export interface MultView {
  mult: string
  mult_ppm: Ppm
  peak_ppm: Ppm
  effective_ppm: Ppm
  source: CostSource
  manual: boolean
  /** 最近一次从倍率接口读到的值；没有为 null */
  synced_mult_ppm: Ppm | null
  checked_at: ISOTime | null
  sync_state: SyncState
}

/** Key 额度（quota_limited 的 Key；细则未定字段形状，按可选字段读） */
export interface GroupQuota {
  limit_usd_nano?: number | null
  remaining_usd_nano?: number | null
  checked_at?: ISOTime | null
}

export interface PlatformGroup {
  asset_id: ID
  group_name: string
  group_note: string | null
  protocol: Protocol
  mult: MultView
  /** rejected：验真未通过（驳回）的挂牌数，不计入 total */
  listings: { total: number; listed: number; verifying: number; paused: number; following: number; rejected?: number }
  success_rate_24h_ppm: Ppm | null
  overhead_in_tokens: number | null
  min_margin_ppm: Ppm | null
  loss: boolean
  need_seller: number
  quota: GroupQuota | null
  last_change: { id: ID; confirmed_at: ISOTime; old_mult_ppm: Ppm; new_mult_ppm: Ppm } | null
}

export type BalanceState = 'ok' | 'unknown' | 'unlimited'
export interface PlatformBalance {
  state: BalanceState
  usd_nano: number | null
  cny_micros: Micro | null
  checked_at: ISOTime | null
  /** 预计可用时长（小时）；我方没有用量时为 null */
  hours_left: number | null
  alert_usd_nano: number | null
}

export interface PlatformDetailResp {
  platform: PlatformDTO
  summary: { orders_24h: number; success_rate_24h_ppm: Ppm | null }
  balance: PlatformBalance
  groups: PlatformGroup[]
}

export type RepriceKind = 'decrease' | 'increase' | 'same' | 'unknown'
export interface PendingIncrease {
  prices: Price4
  effective_from: ISOTime
}
export interface RepriceRow {
  listing_id: ID
  model_code: string
  group_name: string
  current: Price4
  target: Price4 | null
  kind: RepriceKind
  capped: string[]
  below_floor: boolean
  cache_known: boolean
  changes_left: number
  pending_increase: PendingIncrease | null
}

export interface PatchPlatformReq {
  name?: string
  recharge_fx?: string
  markup_percent?: string
  sync_mode?: SyncMode
  sync_consent?: boolean
  pause_on_loss?: boolean
  /** 美元十进制；null = 不提醒 */
  balance_alert_usd?: string | null
  balance_key_asset_id?: ID
  platform_type?: PlatformType
}

export interface PatchPlatformResp {
  platform: PlatformDTO
  /** 只在汇率或加价变了时给 */
  reprice_preview: RepriceRow[] | null
  fee_rate_ppm: Ppm
}

export type ApplyAction = 'submitted' | 'kept_pending' | 'skipped'
export type ApplyReason = 'cost_unknown' | 'same_price' | 'no_quota' | 'not_live' | 'po_listing'
export interface ApplyResult {
  listing_id: ID
  action: ApplyAction
  kind: 'decrease' | 'increase' | null
  version: PriceVersion | null
  changes_left: number
  reason: ApplyReason | null
}

export interface GroupOpResult {
  asset_id: ID
  ok: boolean
  error: string | { code: string; message: string } | null
}
export interface PlatformOpResp {
  platform: PlatformDTO
  groups: GroupOpResult[]
}

/* -------------------------- 导入 -------------------------- */

export interface GroupKeyRow {
  name: string
  api_key: string
  protocol: Protocol
  /** 十进制，可省 */
  mult?: string
  note?: string
}
export interface RowError {
  code: string
  message: string
}
export interface GroupCreateResult {
  index: number
  ok: boolean
  asset_id: ID | null
  task_id: ID | null
  name: string
  key_masked: string | null
  error: RowError | null
}
export interface GroupsCreateResp {
  groups: GroupCreateResult[]
}

export interface UpstreamGroup {
  ref: number
  name: string
  note: string
  protocol: Protocol
  published_mult: string
  supported: boolean
}

export type PreviewWarning = 'below_floor' | 'capped' | 'cache_unknown' | 'cost_unknown' | 'image_or_per_call'
export interface PreviewRow {
  upstream_model: string
  model_code: string | null
  display_name: string | null
  listable: boolean
  /** 模型还没有验真基线：上架走「首个上架采集」，转人工审核 */
  baseline_pending?: boolean
  /** exact / normalized（按名称推断） */
  matched_by?: MatchedBy
  /** 没对上时的候选（最多 3 个） */
  suggestions?: MatchCandidate[]
  catalog_missing: boolean
  /** 卖家手动指定了对应的平台模型（PUT model-map） */
  mapped: boolean
  /** 微美元 / 百万 token */
  basis_usd_micros: Cost4 | null
  cost: Cost4
  suggest: Price4 | null
  cache_known: boolean
  cache_supported_default: boolean
  capped: string[]
  below_floor: boolean
  floor: { in: MicroPerMTok; out: MicroPerMTok } | null
  cap: { in: MicroPerMTok; out: MicroPerMTok } | null
  ref: { in: MicroPerMTok; out: MicroPerMTok } | null
  margin_ppm: Ppm | null
  warnings: PreviewWarning[]
}
export interface PreviewGroup {
  asset_id: ID
  group_name: string
  protocol: Protocol
  /** pending / running / done / failed */
  task_status: string
  error: string | null
  mult_ppm: Ppm | null
  mult_source: CostSource | null
  /** 分组已有在售、验真中、待审或暂停的挂牌（已提交过） */
  has_active_listings?: boolean
  /** 分组有挂牌提交过审核（含已撤回回草稿、已下架、未通过的） */
  submitted_before?: boolean
  rows: PreviewRow[]
}
export interface ImportPreview {
  pending_n: number
  fee_rate_ppm: Ppm
  markup_ppm: Ppm
  recharge_fx_ppm: Ppm
  notes: string[]
  groups: PreviewGroup[]
}

export interface ImportSubmitReq {
  accept_terms: true
  terms_version?: string
  groups: { asset_id: ID; listings: ListingDraftRow[] }[]
}
export interface ImportSubmitResp {
  platform: PlatformDTO
  groups: { asset_id: ID; ok: boolean; error: string | RowError | null; listings: { listing_id: ID; model_code: string; status: ListingStatusCode }[] }[]
}

/* -------------------------- 分组成本 -------------------------- */

export interface CostListing {
  listing_id: ID
  short_code: string | null
  model_code: string
  status: ListingStatusCode
  follow: boolean
  price_rule_enabled: boolean
  cache_supported: boolean
  current: Price4 | null
  cost: Cost4 | null
  suggest: Price4 | null
  capped: string[]
  below_floor: boolean
  margin_ppm: Ppm | null
  loss: { alert: boolean; in_loss: boolean; out_loss: boolean } | null
  pending_increase: PendingIncrease | null
  follow_pending: { change_id: ID; prices: Price4; queued_at: ISOTime } | null
  changes_left: number
}

export interface AssetCost {
  asset_id: ID
  platform_id: ID
  group_name: string
  mult: MultView
  /** 本分组生效的加价比例（ppm）：分组单独设的优先，否则平台的 */
  markup_ppm: number
  /** 分组单独设的加价（ppm）；null = 用平台的 */
  group_markup_ppm: number | null
  anomaly_change_id: ID | null
  listings: CostListing[]
}

export interface CostChange {
  id: ID
  source: ChangeSource
  old_mult_ppm: Ppm | null
  new_mult_ppm: Ppm
  old_peak_ppm: Ppm | null
  new_peak_ppm: Ppm
  anomaly: boolean
  anomaly_ack_at: ISOTime | null
  outcome: ChangeOutcome | null
  results: { listing_id: ID; action: string; price_id: ID | null; note: string | null }[] | null
  suggestions: unknown[] | null
  confirmed_at: ISOTime
}

export interface CostHistoryResp {
  total: number
  items: CostChange[]
}

/** 资产 DTO 追加的平台字段（末，asset/dto.go）；非平台资产为 null 或缺省 */
export interface AssetPlatformFields {
  platform_id?: ID | null
  platform_name?: string | null
  group_name?: string | null
  group_note?: string | null
}

/* -------------------------- 接口 -------------------------- */

export const listPlatforms = (o?: O) => http.get<{ items: PlatformDTO[] }>('/console/sell/platforms', o)
export const createPlatform = (body: CreatePlatformReq, o?: O) => http.post<CreatePlatformResp>('/console/sell/platforms', body, o)
export const getPlatform = (id: ID, o?: O) => http.get<PlatformDetailResp>(p`/console/sell/platforms/${id}`, o)
export const patchPlatform = (id: ID, body: PatchPlatformReq, o?: O) => http.patch<PatchPlatformResp>(p`/console/sell/platforms/${id}`, body, o)
export const repricePlatform = (id: ID, body: { listing_ids: ID[]; force_resubmit?: boolean }, o?: O) =>
  http.post<{ results: ApplyResult[] }>(p`/console/sell/platforms/${id}/reprice`, body, { idempotencyKey: true, ...o })
export const pausePlatform = (id: ID, o?: O) => http.post<PlatformOpResp>(p`/console/sell/platforms/${id}/pause`, undefined, o)
export const resumePlatform = (id: ID, o?: O) => http.post<PlatformOpResp>(p`/console/sell/platforms/${id}/resume`, undefined, o)
/** base_url / proxy 不传 = 不改；proxy null = 去掉代理 */
export const changePlatformBase = (id: ID, body: { base_url?: string; proxy?: ProxyInput | null }, o?: O) =>
  http.put<PlatformOpResp>(p`/console/sell/platforms/${id}/base`, body, o)
export const deletePlatform = (id: ID, o?: O) => http.del<void>(p`/console/sell/platforms/${id}`, o)

export const addGroupsByKey = (id: ID, body: { proxy?: ProxyInput; groups: GroupKeyRow[] }, o?: O) =>
  http.post<GroupsCreateResp>(p`/console/sell/platforms/${id}/groups`, body, o)
export const readUpstreamGroups = (id: ID, body: { access_token: string }, o?: O) =>
  http.post<{ groups: UpstreamGroup[] }>(p`/console/sell/platforms/${id}/groups/read`, body, o)
export const addGroupsFromUpstream = (
  id: ID,
  body: { access_token: string; groups: Pick<UpstreamGroup, 'ref' | 'name' | 'note' | 'protocol' | 'published_mult'>[] },
  o?: O,
) => http.post<GroupsCreateResp>(p`/console/sell/platforms/${id}/groups/from-upstream`, body, o)
export const getImportPreview = (id: ID, o?: O) => http.get<ImportPreview>(p`/console/sell/platforms/${id}/import-preview`, o)
/** 导入预览的手动模型对应：model_code 为 null = 取消对应（回到自动匹配）；返回该分组重算后的预览 */
export const putModelMap = (id: ID, body: { asset_id: ID; upstream_model: string; model_code: string | null }, o?: O) =>
  http.put<{ group: PreviewGroup }>(p`/console/sell/platforms/${id}/model-map`, body, o)
export const submitImport = (id: ID, body: ImportSubmitReq, o?: O) =>
  http.post<ImportSubmitResp>(p`/console/sell/platforms/${id}/submit`, body, { idempotencyKey: true, ...o })

export const getAssetCost = (assetId: ID, o?: O) => http.get<AssetCost>(p`/console/sell/assets/${assetId}/cost`, o)
export const getCostHistory = (assetId: ID, q?: PageQuery, o?: O) =>
  http.get<CostHistoryResp>(p`/console/sell/assets/${assetId}/cost-history`, { ...o, query: { ...q } })
/** 分组级加价比例（百分数字符串，如 "30"）；null = 用平台的 */
export const setCostMarkup = (assetId: ID, markupPercent: string | null, o?: O) =>
  http.put<AssetCost>(p`/console/sell/assets/${assetId}/cost-markup`, { markup_percent: markupPercent }, o)
export const setAssetCost = (assetId: ID, body: { mult: string; peak?: string } | { reset: true }, o?: O) =>
  http.put<AssetCost>(p`/console/sell/assets/${assetId}/cost`, body, o)
export const ackCostAnomaly = (assetId: ID, changeId: ID, o?: O) =>
  http.post<AssetCost>(p`/console/sell/assets/${assetId}/cost/ack-anomaly`, { change_id: changeId }, o)
export const applySuggestion = (assetId: ID, body: { listing_ids?: ID[]; force_resubmit?: boolean; change_id?: ID }, o?: O) =>
  http.post<{ results: ApplyResult[] }>(p`/console/sell/assets/${assetId}/cost/apply-suggestion`, body, { idempotencyKey: true, ...o })
export const setFollowUpstream = (listingId: ID, enabled: boolean, o?: O) =>
  http.put<{ listing_id: ID; follow_upstream_cost: boolean }>(p`/console/sell/listings/${listingId}/follow-upstream`, { enabled }, o)
