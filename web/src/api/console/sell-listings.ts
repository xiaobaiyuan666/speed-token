/**
 * 我的挂牌、资产详情（/api/console/sell/assets*、/sell/listings*）。
 * 字段以后端为准：server/internal/asset/dto.go、seller.go、change.go；verification/http.go、dto.go；pricing/pricechange.go；review/handlers.go。
 * 写接口要求卖出能力已开通，否则 403 kyc_required / seller_agreement_required（带 next）。
 * 每个函数最后一个参数可传 RequestOptions（如 { silent: true } 自己处理错误）。
 */
import { http, p, type RequestOptions } from '../http'
import type { CapsDecl, CapsView } from '@/utils/caps'
import type { ModelKind } from '@/utils/model-kind'
import type { DataPolicyInput, ID, ISOTime, ListingDataPolicy, ListingOverhead, Micro, MicroPerMTok, OverheadBearer, Page, PageQuery, Ppm, Protocol, ProxyInput, ProxyView, SourceTag } from '../types'

/** 挂牌 7 态（后端英文码，小写） */
export type ListingStatusCode = 'draft' | 'verifying' | 'pending_review' | 'listed' | 'rejected' | 'paused' | 'delisted'
export type PausedBy = 'seller' | 'operator' | 'risk' | 'system'
export type VerifyStatusCode = 'none' | 'verified' | 'rechecking' | 'suspended'
export type ReviewType = 'new' | 'config_change' | 'key_change' | 'address_change' | 'proxy_change'
export type ReviewStatus = 'await_verify' | 'pending' | 'need_more' | 'approved' | 'rejected' | 'withdrawn'
export type EngineState = 'not_synced' | 'blocked' | 'active' | 'sync_failed'

/** 一个价格版本（pricing.VersionDTO） */
export interface PriceVersion {
  id: ID
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m: MicroPerMTok
  price_cache_write_micros_per_m: MicroPerMTok
  cache_supported: boolean
  effective_from: ISOTime
  effective_to: ISOTime | null
  /** draft / decrease / increase */
  change_kind: string
  canceled: boolean
  created_at: ISOTime
}

export interface PricePair {
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
}

export interface ListingMetrics {
  /** 样本不足时为 null（界面显示「—」） */
  success_rate_ppm: Ppm | null
  ttft_p50_ms: number | null
  rate_429_ppm: Ppm | null
  sample_n: number
}

export interface ReviewBrief {
  id: ID
  type: ReviewType
  status: ReviewStatus
  opinion: string | null
  submitted_at: ISOTime
  decided_at: ISOTime | null
}

export interface PendingChange {
  kind: ReviewType
  asset_version_id: ID
  rpm_limit?: number
  tpm_limit?: number
  upstream_model?: string
  base_host?: string
  key_masked?: string
  full_review: boolean
  requested_at?: ISOTime
  /** 换出站代理（proxy_change）：新代理（不含凭证）；proxy_cleared = 去掉代理 */
  proxy?: ProxyView
  proxy_cleared?: boolean
}

/** 附加提示词字段见 ListingOverhead */
export interface SellerListing extends ListingOverhead, ListingDataPolicy {
  id: ID
  asset_id: ID
  asset_name: string
  seller_id: ID
  model_code: string
  model_display_name: string
  upstream_model: string
  /** 上架过才有 */
  short_code: string | null
  status: ListingStatusCode
  /** need_more（草稿且被要求补充）、activating（审核通过、上架生效中） */
  sub_status: 'need_more' | 'activating' | null
  paused_by: PausedBy | null
  pause_reason: string | null
  pause_note: string | null
  paused_at: ISOTime | null
  /** 暂停中挂牌的系统自动重测进度；未暂停为 null */
  auto_retest?: ListingAutoRetest | null
  /** 当前暂停周期内，卖家有权查看的恢复任务。 */
  recovery_task?: { kind: 'resume' | 'reverify'; status: 'queued' | 'running'; id: ID }
  /** 当前暂停期间最近一次已完成的恢复尝试。只返回归类结果，不含上游报错。 */
  recovery_result?: { kind: 'resume' | 'reverify'; id: ID; result: string; finished_at: ISOTime }
  verify_status: VerifyStatusCode
  last_verified_at: ISOTime | null
  last_report_id: ID | null
  protocol: Protocol
  source_tag: SourceTag
  rpm_limit: number
  tpm_limit: number
  price: PriceVersion | null
  /** 已提交、尚未生效的改价 */
  scheduled_price: PriceVersion | null
  price_changes_left: number
  /** 近 24 小时系统代提交的改价数（自动调价规则、跟随上游成本），已计入上面的次数；旧后端没有 */
  price_changes_system?: number
  /** 含本人挂牌（行情表口径） */
  market_min: PricePair | null
  is_market_min: boolean
  price_rank: number
  price_rank_total: number
  below_floor: boolean
  above_cap: boolean
  low_price_watch_until: ISOTime | null
  metrics_1h: ListingMetrics
  /** 近 1 小时质量档位，与报价表同一函数：normal 正常 / degraded 降权 / fallback 兜底 */
  quality_tier?: 'normal' | 'degraded' | 'fallback'
  metrics_24h: ListingMetrics
  stats_24h: { requests: number; successes: number; volume_tokens: number; gross_amount_micros: Micro }
  weight: number
  route_tier: 'normal' | 'fallback'
  engine_state: EngineState
  auto_approved: boolean
  delist_violation: boolean
  active_review: ReviewBrief | null
  latest_review: ReviewBrief | null
  /** 已驳回时的原因：人工驳回的审核意见或验真未通过的原因；其他状态为 null */
  reject_reason?: string | null
  /** review 人工审核驳回 / verification 验真未通过 */
  reject_source?: 'review' | 'verification' | null
  pending_change: PendingChange | null
  listed_at: ISOTime | null
  status_changed_at: ISOTime
  created_at: ISOTime
  updated_at: ISOTime
  /** 目录模型类型：向量 / 重排挂牌显示类型标签、输出价「不计费」 */
  model_kind?: ModelKind
  /** 能力声明与核实结果；旧后端缺省 */
  capabilities?: CapsView
}

export interface Asset {
  id: ID
  seller_id: ID
  type: string
  name: string
  /** 对买家展示的一句话说明 */
  summary: string | null
  source_note: string | null
  /** 只回显主机名 */
  base_host: string
  protocol: Protocol
  source_tag: SourceTag
  /** 官方直连时的端点名称 */
  endpoint_vendor: string | null
  /** 「****9xQ2」 */
  key_masked: string
  key_destroyed: boolean
  /** 卖家出站代理（不含凭证）；不配为 null。资产详情里另带近 24 小时失败统计 */
  proxy: ProxyView | null
  timeout_sec: number
  stream_timeout_sec: number
  current_version_id: ID | null
  /** 按挂牌状态英文码计数 */
  listing_counts: Partial<Record<ListingStatusCode, number>>
  gross_24h_micros: Micro
  pending_change: PendingChange | null
  latest_probe: { task_id: ID; status: string; finished_at: ISOTime | null; connectivity: string | null } | null
  /** 该资产生效中的平台采购预留（待确认～到期结清）；没有为 [] 或缺省 */
  po_reservations?: POReservation[]
  created_at: ISOTime
  updated_at: ISOTime
  /** 卖家声明上游原生支持 OpenAI Responses API：/v1/responses 直通，否则平台转成 chat/completions */
  responses_native?: boolean
  /** 官方直连 OpenAI 接入点：不用声明也按原生处理 */
  responses_native_auto?: boolean
}

/** 资产页提示「该资产有生效的平台采购单，预留 RPM x / TPM y；独家期间开放挂牌暂停」 */
export interface POReservation {
  purchase_order_id: ID
  po_no: string
  model_code: string
  reserved_rpm: number
  reserved_tpm: number
  exclusive: boolean
}

export interface AssetDetail extends Asset {
  listings: SellerListing[]
}

export type AssetTab = 'all' | 'live' | 'reviewing' | 'attention' | 'draft'

export interface AssetListResp extends Page<Asset> {
  tab_counts: Partial<Record<AssetTab, number>>
}

export interface AssetQuery extends PageQuery {
  tab?: AssetTab
  q?: string
}

export interface AssetVersion {
  id: ID
  version_no: number
  /** submit / key_change / address_change / config_change / proxy_change */
  change: string
  snapshot: {
    base_host?: string
    protocol?: string
    key_masked?: string
    timeout_sec?: number
    stream_timeout_sec?: number
    listings?: { listing_id: ID; model_code: string; upstream_model: string; rpm_limit: number; tpm_limit: number; price_in_micros_per_m: number; price_out_micros_per_m: number }[]
    terms_version?: string
    terms_accepted_at?: ISOTime
    /** 出站代理（不含凭证）；没配代理时省略 */
    proxy?: { scheme: string; host: string; port: number; auth_configured: boolean }
    proxy_rev?: number
    [k: string]: unknown
  }
  created_by: ID | null
  created_at: ISOTime
  current: boolean
  pending: boolean
}

export interface AssetVersionsResp extends Page<AssetVersion> {
  price_changes: { listing_id: ID; model_code: string; version: PriceVersion }[]
}

export interface ListingActionResp {
  listing_id: ID
  status: ListingStatusCode
  pause_reason: string | null
  /** 恢复：先建连通检测任务，挂牌此时仍暂停，通过后由后端恢复；轮询 getProbeResult */
  probe_task_id?: ID
}

export interface AssetBulkResp {
  asset_id: ID
  /** 恢复时是排队检测的挂牌（仍暂停） */
  affected: ListingActionResp[]
  skipped: { listing_id: ID; reason: string }[]
  /** 恢复：连通检测任务 */
  probe_task_id?: ID
}

export interface ChangeResp {
  asset_id: ID
  /** direct：草稿资产直接生效并重新检测；pending：验真通过后切换 */
  mode: 'direct' | 'pending'
  task_id: ID | null
  asset_version_id: ID | null
  review_ids: ID[]
  /** 主机名变了：完整验真 + 人工审核 */
  full_review: boolean
  key_masked: string
  base_host: string
}

/** PUT /sell/assets/{id}/proxy 的返回：ChangeResp + 新代理（去掉代理时为 null） */
export interface ChangeProxyResp extends ChangeResp {
  proxy: ProxyView | null
  proxy_cleared: boolean
}

export interface PriceInput {
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m?: MicroPerMTok
  price_cache_write_micros_per_m?: MicroPerMTok
  /** false：不支持缓存，缓存两价入库等于输入价 */
  cache_supported?: boolean
}

export interface PriceChangeResp {
  listing_id: ID
  version: PriceVersion
  current: PriceVersion
  changes_left: number
  below_floor: boolean
}

export interface ListingPatch {
  rpm_limit?: number
  tpm_limit?: number
  upstream_model?: string
  /** 改承担方式：在售的 seller→buyer 要求已实测（否则 409 overhead_not_measured），公示 price_raise_notice_hours 后生效；buyer→seller 立即生效 */
  overhead_bearer?: OverheadBearer
  /** 数据政策：null 或 {} = 撤回全部声明；对买家更不利的在售 / 暂停挂牌公示 price_raise_notice_hours 后生效 */
  data_policy?: DataPolicyInput | null
}

export interface ListingPatchResp {
  listing_id: ID
  /** direct 直接生效；pending 走变更验真；只改承担方式时为 scheduled（公示期后生效）/ cancelled（撤销公示中的切换） */
  mode: 'direct' | 'pending' | 'scheduled' | 'cancelled'
  overhead_bearer_mode?: 'direct' | 'scheduled' | 'cancelled'
  overhead_bearer_effective_at?: ISOTime | null
  /** direct 立即生效 / scheduled 公示后生效 / cancelled 撤销公示中的变更 */
  data_policy_mode?: 'direct' | 'scheduled' | 'cancelled'
  data_policy_effective_at?: ISOTime | null
  asset_version_id?: ID
  review_id?: ID
  model_identity_check?: boolean
}

/* ---------------- 验真报告（verification 模块） ---------------- */

export type GroupStatus = 'pending' | 'running' | 'pass' | 'fail' | 'gray' | 'skipped' | 'info'

export interface ReportGroup {
  /** address / connectivity / streaming / capability / long_context / identity / metering */
  code: string
  name: string
  status: GroupStatus
  reason: string | null
  reason_text: string | null
  suggestion: string | null
  summary: string
  duration_ms: number
  retested: boolean
  metrics: Record<string, unknown>
}

export interface VerificationReport {
  id: ID
  listing_id: ID
  /** listing 上架 / change 换 Key、改配置 / sample 持续抽检 / manual 卖家申请或运营 / dispute 争议触发 */
  trigger: 'listing' | 'sample' | 'manual' | 'dispute' | 'change'
  scope: string
  requested_by: 'seller' | 'operator' | 'system'
  /** queued / running / finished / cancelled / error */
  state: string
  verdict: 'pass' | 'fail' | 'gray' | null
  gray_flag: boolean
  conclusion: string
  error_code: string | null
  official: boolean
  notes: string[]
  progress: { done: number; total: number }
  groups: ReportGroup[]
  ttft_ms: number | null
  tokens_per_sec: number | null
  duration_ms: number | null
  decision: 'approved' | 'rejected' | null
  decision_note: string | null
  decided_at: ISOTime | null
  created_at: ISOTime
  started_at: ISOTime | null
  finished_at: ISOTime | null
}

export interface VerificationList extends Page<VerificationReport> {
  recheck?: { revision: string; status: ListingStatusCode; paused_at: ISOTime | null; pause_reason: string | null; busy: boolean }
  quota: { daily_max: number; used: number; next_available_at: ISOTime | null }
}

export interface SelfTestView {
  id: ID
  listing_id: ID
  /** queued / running / done / error */
  state: string
  stream: boolean
  result: {
    ok: boolean
    status_code: number
    reason: string
    reason_text: string
    ttft_ms: number
    duration_ms: number
    input_tokens: number
    output_tokens: number
    cache_read_tokens: number
    cache_write_tokens: number
    has_usage: boolean
    response_id: string
    output?: string
    call_id: string
  } | null
  created_at: ISOTime
  finished_at: ISOTime | null
}

export interface WithdrawResp {
  listing_id: ID
  review_id: ID
  status: ListingStatusCode
}

type O = RequestOptions | undefined

export const listAssets = (q?: AssetQuery, o?: O) => http.get<AssetListResp>('/console/sell/assets', { ...o, query: { ...q } })
/** 后端 AssetDTO 的 listings 是 omitempty：没有挂牌的草稿资产不带这个字段，这里统一补成 []。 */
export const withListings = (a: AssetDetail): AssetDetail => ({ ...a, listings: a.listings ?? [] })
export const getAsset = (id: ID, o?: O) => http.get<AssetDetail>(p`/console/sell/assets/${id}`, o).then(withListings)
/** 卖家看到的一条审核记录（GET /sell/assets/{id}/reviews；不含审核人、风险标签） */
export interface SellerReviewRecord {
  id: ID
  listing_id: ID
  model_code: string
  type: ReviewType
  status: ReviewStatus
  opinion: string | null
  /** operator 人工 / system 系统（免审、撤回）；未出结论为 null */
  decided_by: 'operator' | 'system' | null
  verification_report_id: ID | null
  verification_verdict: 'pass' | 'fail' | 'gray' | null
  reused_report: boolean
  asset_version_id: ID | null
  submitted_at: ISOTime
  decided_at: ISOTime | null
}
/** 资产全部挂牌的审核单（逐条的提交与审核结论），按提交时间倒序 */
export const listAssetReviews = (id: ID, o?: O) => http.get<{ items: SellerReviewRecord[] }>(p`/console/sell/assets/${id}/reviews`, o)
export const getAssetVersions = (id: ID, q?: PageQuery, o?: O) =>
  http.get<AssetVersionsResp>(p`/console/sell/assets/${id}/versions`, { ...o, query: { ...q } })
export const pauseAsset = (id: ID, o?: O) => http.post<AssetBulkResp>(p`/console/sell/assets/${id}/pause`, undefined, o)
export const resumeAsset = (id: ID, o?: O) => http.post<AssetBulkResp>(p`/console/sell/assets/${id}/resume`, undefined, o)
export const delistAsset = (id: ID, o?: O) => http.post<AssetBulkResp>(p`/console/sell/assets/${id}/delist`, undefined, o)
export const withdrawAssetReview = (id: ID, o?: O) =>
  http.post<{ asset_id: ID; affected: WithdrawResp[] }>(p`/console/sell/assets/${id}/withdraw-review`, undefined, o)
export const rotateAssetKey = (id: ID, body: { api_key: string }, o?: O) => http.post<ChangeResp>(p`/console/sell/assets/${id}/rotate-key`, body, o)
export const changeAssetBaseUrl = (id: ID, body: { base_url: string }, o?: O) =>
  http.post<ChangeResp>(p`/console/sell/assets/${id}/change-base-url`, body, o)
/**
 * 配置、更换或去掉出站代理。proxy 为对象 = 配置 / 更换（凭证每次都要重填）；null = 去掉。
 * 草稿资产直接生效并重新检测（mode=direct）；有在售挂牌走快速验真（mode=pending，验真走新代理、正式流量照旧，通过后切换）；
 * 有审核中的挂牌 409；平台未配置 egress 公钥时 503。
 */
export const changeAssetProxy = (id: ID, body: { proxy: ProxyInput | null }, o?: O) =>
  http.put<ChangeProxyResp>(p`/console/sell/assets/${id}/proxy`, body, o)
export const patchAsset = (
  id: ID,
  /** protocol：单独改上游协议（只限没有审核中、在售挂牌的资产），沿用已存地址与 Key 重新检测，任务见返回的 latest_probe */
  /** responses_native：声明上游原生支持 Responses API（只限 OpenAI 协议，直接生效） */
  body: { name?: string; summary?: string; source_note?: string; timeout_sec?: number; stream_timeout_sec?: number; protocol?: Protocol; responses_native?: boolean },
  o?: O,
) => http.patch<AssetDetail>(p`/console/sell/assets/${id}`, body, o).then(withListings)

export interface ListingQuery extends PageQuery {
  asset_id?: ID
  /** 多个资产（逗号分隔，最多 100 个；我的挂牌只拉本页资产下的挂牌） */
  asset_ids?: string
  status?: ListingStatusCode
  pause_reason?: string
  /** 平台模型名 */
  model?: string
  source?: SourceTag
  tab?: AssetTab
  q?: string
}
/** 近七天最近一次解除暂停后的交付，排除客户自用、探针和中间重试。 */
export interface RecoveryFollowup {
  id: ID
  asset_id: ID
  asset_name: string
  model_code: string
  short_code: string | null
  restored_at: ISOTime
  recoveries: number
  previous_reason: string
  paused_at?: ISOTime
  pause_reason?: string
  last_request_at?: ISOTime
  delivered: number
  interrupted: number
  failed: number
  limited: number
  disconnected: number
  other: number
}

export const listRecoveries = (q: PageQuery & Pick<ListingQuery, 'model' | 'source' | 'q'> & { status?: 'paused' | 'listed' }, o?: O) =>
  http.get<Page<RecoveryFollowup>>('/console/sell/listings', { ...o, query: { ...q, recovery: 'recent' } })

export const listListings = (q?: ListingQuery, o?: O) => http.get<Page<SellerListing>>('/console/sell/listings', { ...o, query: { ...q } })
export const pauseListing = (id: ID, o?: O) => http.post<ListingActionResp>(p`/console/sell/listings/${id}/pause`, undefined, o)
export const resumeListing = (id: ID, o?: O) => http.post<ListingActionResp>(p`/console/sell/listings/${id}/resume`, undefined, o)
export const delistListing = (id: ID, o?: O) => http.post<ListingActionResp>(p`/console/sell/listings/${id}/delist`, undefined, o)
export const changeListingPrice = (id: ID, body: PriceInput, o?: O) =>
  http.post<PriceChangeResp>(p`/console/sell/listings/${id}/price-changes`, body, { idempotencyKey: true, ...o })
export const patchListing = (id: ID, body: ListingPatch, o?: O) => http.patch<ListingPatchResp>(p`/console/sell/listings/${id}`, body, o)
/** 能力声明：整体替换；声明不触发验真，下一次验真或定期复测时核实 */
export const putListingCapabilities = (id: ID, body: CapsDecl, o?: O) =>
  http.put<{ listing_id: ID; model_kind: ModelKind; capabilities: CapsView; note: string }>(p`/console/sell/listings/${id}/capabilities`, body, o)
export const withdrawListingReview = (id: ID, o?: O) => http.post<WithdrawResp>(p`/console/sell/listings/${id}/withdraw-review`, undefined, o)
/** 说明材料：附到进行中的审核单，否则附到暂停中的挂牌；file_keys 为 /api/console/files 返回的对象键 */
export const submitStatementOfFact = (id: ID, body: { text: string; file_keys?: string[] }, o?: O) =>
  http.post<unknown>(p`/console/sell/listings/${id}/statements-of-fact`, body, o)
export const listListingVerifications = (id: ID, q?: PageQuery, o?: O) =>
  http.get<VerificationList>(p`/console/sell/listings/${id}/verifications`, { ...o, query: { ...q } })
export const requestReverify = (id: ID, body?: { note?: string; expected_revision?: string }, o?: O) =>
  http.post<VerificationReport>(p`/console/sell/listings/${id}/verifications`, body ?? {}, o)
/** 同步等最多 30 秒；超时返回 state=queued/running，再用 getSelfTest 轮询 */
export const selfTestListing = (id: ID, body: { prompt?: string; stream?: boolean }, o?: O) =>
  http.post<SelfTestView>(p`/console/sell/listings/${id}/self-test`, body, { timeoutMs: 45_000, ...o })
export const getSelfTest = (id: ID, testId: ID, o?: O) => http.get<SelfTestView>(p`/console/sell/listings/${id}/self-tests/${testId}`, o)

/** 自动重测进度（verification.AutoRetestStatus） */
export interface ListingAutoRetest {
  enabled: boolean
  attempts: number
  next_at: ISOTime | null
  last_at: ISOTime | null
  last_result?: 'pending' | 'running' | 'pass' | 'gray' | 'fail' | 'canceled' | 'error'
  /** 今天探针预算用完，停止自动重测（明天继续） */
  budget_stopped_today: boolean
  /** 7 天内已自动恢复 3 次又暂停，不再自动重测 */
  repeated: boolean
  delist_at: ISOTime | null
  /** Key 失效或欠费：换 Key 生效后系统自动重验 */
  needs_new_key: boolean
  /** 指纹、计量、对账、附加量：要运营复核，可补充说明 */
  review_needed: boolean
  /** 这一轮暂停卖家已提交补充说明的时间；没提交为 null（旧后端没有） */
  note_at?: ISOTime | null
}
/** 对需复核的暂停补充说明（每轮暂停一条，再提交覆盖） */
export const addPauseNote = (id: ID, body: { note: string; file_keys?: string[] }, o?: O) =>
  http.post<{ listing_id: ID; created_at: ISOTime }>(p`/console/sell/listings/${id}/pause-note`, body, o)
