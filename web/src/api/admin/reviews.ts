/**
 * 上架审核：审核队列、验真任务、全量资产与挂牌、强制暂停 / 下架。
 * 卖家档案「是否免审」在 users.ts 的 patchSellerProfile。
 *
 * 字段以后端为准：server/internal/review/handlers.go（ReviewDTO）、asset/dto.go（ListingDTO、AssetDTO）、
 * asset/admin.go（管理端挂牌、强制暂停 / 解除 / 下架）、verification/dto.go（AdminReportView）、pricing/weights.go（权重）。
 * 状态一律英文小写码（listed、pending_review…），金额 *_micros，单价 *_micros_per_m，费率 *_ppm。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, ListingOverhead, Micro, MicroPerMTok, Page, PageQuery, Ppm, Protocol, ProxyView, SourceTag } from '../types'
import type { Conforms, ConformsUnion, Expect } from '../conform'
import type * as E from '../generated/enums'
import type * as G from '../generated/review'

export type ListingStatusCode = 'draft' | 'verifying' | 'pending_review' | 'listed' | 'rejected' | 'paused' | 'delisted'
export type ReviewStatusCode = 'await_verify' | 'pending' | 'need_more' | 'approved' | 'rejected' | 'withdrawn'
export type ReviewTypeCode = 'new' | 'config_change' | 'key_change' | 'address_change' | 'proxy_change'
export type KycTypeCode = 'none' | 'individual' | 'enterprise'
export type Verdict = 'pass' | 'fail' | 'gray'

export interface SellerBrief {
  id: ID
  phone_masked: string
  real_name: string | null
  kyc_type: KycTypeCode
  seller_since: ISOTime | null
  self_operated: boolean | null
}

export interface ListingPrice {
  id: ID
  price_in_micros_per_m: MicroPerMTok
  price_out_micros_per_m: MicroPerMTok
  price_cache_read_micros_per_m: MicroPerMTok
  price_cache_write_micros_per_m: MicroPerMTok
  cache_supported: boolean
  effective_from: ISOTime
  effective_to: ISOTime | null
}

export interface WindowMetrics {
  success_rate_ppm: Ppm | null
  ttft_p50_ms: number | null
  rate_429_ppm: Ppm | null
  sample_n: number
}

export interface ReviewBrief {
  id: ID
  type: ReviewTypeCode
  status: ReviewStatusCode
  opinion: string | null
  submitted_at: ISOTime
  decided_at: ISOTime | null
}

/** asset.ListingDTO（卖家与管理端共用；附加提示词字段见 ListingOverhead） */
export interface ListingDTO extends ListingOverhead {
  id: ID
  asset_id: ID
  asset_name: string
  seller_id: ID
  model_code: string
  model_display_name: string
  upstream_model: string
  short_code: string | null
  status: ListingStatusCode
  /** need_more（草稿且被要求补充）、activating（审核通过、上架生效中） */
  sub_status: 'need_more' | 'activating' | null
  paused_by: 'seller' | 'operator' | 'risk' | 'system' | null
  pause_reason: string | null
  pause_note: string | null
  paused_at: ISOTime | null
  verify_status: 'none' | 'verified' | 'rechecking' | 'suspended'
  last_verified_at: ISOTime | null
  last_report_id: ID | null
  protocol: Protocol
  source_tag: SourceTag
  rpm_limit: number
  tpm_limit: number
  price: ListingPrice | null
  market_min: { price_in_micros_per_m: MicroPerMTok; price_out_micros_per_m: MicroPerMTok } | null
  below_floor: boolean
  above_cap: boolean
  low_price_watch_until: ISOTime | null
  metrics_1h: WindowMetrics
  metrics_24h: WindowMetrics
  stats_24h: { requests: number; successes: number; volume_tokens: number; gross_amount_micros: Micro }
  weight: number
  weight_override: number | null
  route_tier: 'normal' | 'fallback'
  engine_state: 'not_synced' | 'blocked' | 'active' | 'sync_failed'
  auto_approved: boolean
  delist_violation: boolean
  active_review: ReviewBrief | null
  latest_review: ReviewBrief | null
  listed_at: ISOTime | null
  status_changed_at: ISOTime
  created_at: ISOTime
  updated_at: ISOTime
}

/** 管理端挂牌（ListingDTO + 卖家 + 完整地址） */
export interface AdminListing extends ListingDTO {
  seller: SellerBrief
  base_url: string
  base_host: string
  /** 近 7 天指标（同 metrics_1h 结构，sample_n 即请求数） */
  metrics_7d: WindowMetrics
  /** 最近一次已出结论的持续抽检；没抽检过为 null */
  last_sample: AdminLastSample | null
}

/** 管理端挂牌的最近抽检：时间、结论、计量偏差（V4，已扣除附加提示词；本次没测计量组为 null） */
export interface AdminLastSample {
  report_id: ID
  at: ISOTime
  verdict: Verdict
  in_deviation_ppm: number | null
  out_deviation_ppm: number | null
}

export interface AssetDTO {
  id: ID
  seller_id: ID
  name: string
  base_host: string
  base_url: string
  protocol: Protocol
  source_tag: SourceTag
  /** 官方直连时的端点厂商 */
  endpoint_vendor: string | null
  /** 只给脱敏值，运营看不到明文 */
  key_masked: string
  key_destroyed: boolean
  timeout_sec: number
  stream_timeout_sec: number
  listing_counts: Record<string, number>
  gross_24h_micros: Micro
  latest_probe: { task_id: ID; status: string; finished_at: ISOTime | null; connectivity: string | null } | null
  /** 卖家出站代理（不含凭证，含近 24 小时失败统计）；不配为 null */
  proxy: ProxyView | null
  /** 待生效的接入变更（换 Key、换地址、换代理等）；proxy_change 时带新代理或 proxy_cleared */
  pending_change: { kind: ReviewTypeCode; asset_version_id: ID; base_host?: string; key_masked?: string; full_review: boolean; proxy?: ProxyView; proxy_cleared?: boolean } | null
  created_at: ISOTime
}

export interface AdminAsset extends AssetDTO {
  seller: SellerBrief
  same_host_other_sellers: number
}

export interface ReviewPriceRow {
  item: 'in' | 'out' | 'cache_read' | 'cache_write'
  listing_micros_per_m: MicroPerMTok
  ref_micros_per_m: MicroPerMTok
  ratio_to_ref_ppm: Ppm
  cap_micros_per_m: MicroPerMTok | null
  floor_micros_per_m: MicroPerMTok | null
  market_min_micros_per_m: MicroPerMTok | null
}

/** 审核单（review.ReviewDTO） */
export interface ReviewItem {
  id: ID
  /** 审核单号（展示用） */
  no: string
  type: ReviewTypeCode
  status: ReviewStatusCode
  /** gray / low_price / below_market_half / first_listing / individual_seller / resubmitted / same_host_multi_account / official_impersonation / violation_history / official_no_fingerprint / overhead_increased */
  risk_tags: string[]
  submitted_at: ISOTime
  waited_minutes: number
  decided_at: ISOTime | null
  opinion: string | null
  reviewer_id: ID | null
  reused_report: boolean
  listing: ListingDTO
  asset: AssetDTO
  seller: SellerBrief
  seller_history: { listed: number; submissions: number; rejections: number; system_or_operator_pauses: number; fingerprint_hits: number }
  same_host_other_sellers: number
  pricing: ReviewPriceRow[]
  /** 本审核单引用的验真报告摘要；完整报告用 getVerification(report.id) */
  report: { id: ID; verdict: Verdict | null; gray_flag: boolean; suspicion_score: number | null; finished_at: ISOTime | null } | null
  seller_statements: { text?: string; file_keys?: string[]; at?: ISOTime }[] | null
  /** 该挂牌的全部审核单（按提交时间） */
  timeline: (Omit<ReviewBrief, 'id'> & { review_id: ID })[]
  can_approve: boolean
  approve_block_reason: string | null
  /** 唯一挡住通过的是「灰区尚未裁决放行」：可以「放行灰区并上架」一步完成；其他原因挡着时为 false */
  gray_decidable: boolean
  /** 免审开关打开时系统的判断（放行 / 转人工及原因）；开关关闭时为 null */
  auto_route: AutoRoute | null
  /** 免审抽查；没有为 null */
  audit: ListingAudit | null
}

/** 免审判断（review.AutoRoute） */
export interface AutoRoute {
  approved: boolean
  /** 转人工原因码，见 Reviews/helpers.ts AUTO_ROUTE_REASON */
  reasons: string[]
  new_seller?: boolean
  audit?: 'new_seller' | 'sampled'
  rule: string
  version: number
  at: ISOTime
}

/** 免审抽查（review.AuditDTO） */
export interface ListingAudit {
  review_id: ID
  listing_id: ID
  listing_short_code: string | null
  listing_name: string
  model_code: string
  seller_id: ID
  seller_name: string | null
  reason: 'new_seller' | 'sampled'
  created_at: ISOTime
  due_at: ISOTime
  result: 'ok' | 'pause' | null
  handled_by: string | null
  handled_at: ISOTime | null
  note: string | null
  listing_status: string
}

/** 上架审核页顶部免审统计（GET /admin/reviews/auto-summary） */
export interface ReviewAutoSummary {
  auto_approved: number
  /** 系统退回补充（名称或简介）与系统驳回（模型一致性存疑） */
  auto_returned: number
  to_manual: number
  reasons: Record<string, number>
  open_audits: number
  /** 需人工复核的暂停（计量、对账，及转人工的指纹、附加量） */
  paused_reviews: number
}

/** 需复核暂停的复核单（GET /admin/paused-reviews） */
export interface PausedReview {
  listing_id: ID
  listing_short_code: string | null
  listing_name: string
  model_code: string
  seller_id: ID
  seller_name: string | null
  pause_reason: string
  pause_note: string | null
  paused_at: ISOTime
  paused_hours: number
  fingerprint_reports: { report_id: ID; scope: string; verdict: Verdict | null; suspicion_score: number | null; finished_at: ISOTime | null }[]
  overhead?: { baseline_tokens: number | null; effective_tokens: number | null; last_tokens: number | null; measured_at: ISOTime | null; retested_after_pause: boolean; deviation_ppm: number | null }
  success_rate_ppm_before: Ppm | null
  risk_events: { rule_code: string; created_at: ISOTime; evidence: Record<string, unknown> }[]
  seller_note: { note: string; file_keys: string[]; created_at: ISOTime } | null
  /** 指纹、附加量暂停由系统自动重测中（无需人工处理） */
  auto_retest: boolean
  /** 指纹、附加量暂停转人工复核的原因 */
  human_reason: string | null
  /** lift 建议解除 / review 人工判断 */
  suggest: 'lift' | 'review'
  suggest_reason: string
}

export const getReviewAutoSummary = (opts?: RequestOptions) => http.get<ReviewAutoSummary>('/admin/reviews/auto-summary', opts)
export const listListingAudits = (q?: PageQuery & { status?: 'open' | 'done' | 'all' }, opts?: RequestOptions) =>
  http.get<Page<ListingAudit>>('/admin/listing-audits', { ...opts, query: { ...q } })
export const decideListingAudit = (reviewId: ID, body: { result: 'ok' | 'pause'; note?: string }) =>
  http.post<{ review_id: ID; result: string }>(p`/admin/reviews/${reviewId}/audit`, body)
export const listPausedReviews = (opts?: RequestOptions) => http.get<{ items: PausedReview[]; total: number }>('/admin/paused-reviews', opts)

export interface ReviewQuery extends PageQuery {
  /** 默认 pending；all 为全部 */
  status?: ReviewStatusCode | 'all'
  type?: ReviewTypeCode
  model?: string
  ownership?: 'self' | 'third'
  source?: SourceTag
  risk_tag?: string
  /** 卖方 / 资产名 / 域名 / 手机号 */
  q?: string
  submitted_from?: ISOTime
  submitted_to?: ISOTime
}

/** 审核动作请求体：通过时 opinion 可选（灰区、低价放行必填），驳回 / 要求补充必填 */
export interface DecideBody {
  opinion: string
  /** 驳回原因快捷项：model_identity / metering / price / contact_info / other */
  reasons?: string[]
  /** 本单验真是未裁决的灰区时，同一事务里先用这条意见登记灰区裁决（通过 = 放行，驳回 = 不予放行） */
  decide_gray?: boolean
}

export const listReviews = (q?: ReviewQuery, opts?: RequestOptions) => http.get<Page<ReviewItem>>('/admin/reviews', { ...opts, query: { ...q } })
/** 单条审核单（与列表同一结构） */
export const getReview = (id: ID, opts?: RequestOptions) => http.get<ReviewItem>(p`/admin/reviews/${id}`, opts)
export const approveReview = (id: ID, body: DecideBody, opts?: RequestOptions) => http.post<ReviewItem>(p`/admin/reviews/${id}/approve`, body, opts)
export const rejectReview = (id: ID, body: DecideBody) => http.post<ReviewItem>(p`/admin/reviews/${id}/reject`, body)
export const requestReviewInfo = (id: ID, body: DecideBody) => http.post<ReviewItem>(p`/admin/reviews/${id}/request-info`, body)

/* 验真报告                                                             */

export type GroupStatus = 'pending' | 'running' | 'pass' | 'fail' | 'gray' | 'skipped' | 'info'
export type VerifyGroupCode = 'address' | 'connectivity' | 'streaming' | 'capability' | 'long_context' | 'identity' | 'metering'

export interface VerifyCheck {
  /** 检测项编号 V0-2、V1…V15 */
  code: string
  status: GroupStatus
  reason?: string
  duration_ms: number
  metrics?: Record<string, unknown>
  /** 原始数据（逐题结果、样本对照），只给运营 */
  detail?: unknown
}

export interface VerifyGroup {
  code: VerifyGroupCode
  name: string
  status: GroupStatus
  reason: string | null
  reason_text: string | null
  suggestion: string | null
  summary: string
  duration_ms: number
  retested: boolean
  metrics: Record<string, unknown>
  checks?: VerifyCheck[]
  /** 灰区加测前第一轮的结果 */
  round1?: VerifyCheck[]
}

export interface AdminVerification {
  id: ID
  listing_id: ID
  trigger: 'listing' | 'sample' | 'manual' | 'dispute' | 'change'
  scope: 'full' | 'quick' | 'quick_identity' | 'identity' | 'meter' | 'official_tokenizer'
  requested_by: 'seller' | 'operator' | 'system'
  state: 'queued' | 'running' | 'finished' | 'cancelled' | 'error'
  verdict: Verdict | null
  gray_flag: boolean
  conclusion: string
  error_code: string | null
  official: boolean
  notes: string[]
  progress: { done: number; total: number }
  groups: VerifyGroup[]
  ttft_ms: number | null
  tokens_per_sec: number | null
  duration_ms: number | null
  /** 灰区复核结论 approved / rejected */
  decision: 'approved' | 'rejected' | null
  decision_note: string | null
  decided_at: ISOTime | null
  created_at: ISOTime
  started_at: ISOTime | null
  finished_at: ISOTime | null
  suspicion_score: number | null
  question_set_version: string | null
  baseline_version: string | null
  probe_calls: number
  tokens_used: number
  cost_micros: Micro
  note: string | null
  retest_of: ID | null
  requested_by_id: ID | null
  decided_by: ID | null
  listing?: {
    id: ID
    model_code: string
    short_code: string
    status: ListingStatusCode
    pause_reason: string | null
    verify_status: string
    source_tag: SourceTag
    seller_id: ID
    asset_id: ID
    asset_name: string
    base_host: string
    upstream_model: string
  }
}

export interface VerificationQuery extends PageQuery {
  listing_id?: ID
  seller_id?: ID
  model_code?: string
  state?: AdminVerification['state']
  verdict?: Verdict
  trigger?: AdminVerification['trigger']
  scope?: AdminVerification['scope']
  /** 只看待裁决的灰区 */
  gray_pending?: boolean
  from?: ISOTime
  to?: ISOTime
}

export const listVerifications = (q?: VerificationQuery, opts?: RequestOptions) =>
  http.get<Page<AdminVerification>>('/admin/verifications', { ...opts, query: { ...q } })
export const getVerification = (id: ID, opts?: RequestOptions) => http.get<AdminVerification>(p`/admin/verifications/${id}`, opts)
/** 在售 / 已暂停 / 审核中的挂牌「重新验真」；scope 默认 full */
export const triggerVerification = (body: { listing_id: ID; scope?: 'full' | 'identity' | 'meter'; note?: string }) =>
  http.post<AdminVerification>('/admin/verifications', body)
/** 灰区裁决：放行 / 不予放行，理由 2–1000 字 */
export const decideVerification = (id: ID, body: { decision: 'approve' | 'reject'; reason: string }) =>
  http.post<AdminVerification>(p`/admin/verifications/${id}/decide`, body)
/** 对已完成的报告加测一轮（灰区报告只重跑模型身份组） */
export const rerunVerification = (id: ID, body?: { note?: string }) => http.post<AdminVerification>(p`/admin/verifications/${id}/rerun`, body ?? {})

/* 全量资产与挂牌                                                        */

export interface AdminListingQuery extends PageQuery {
  status?: ListingStatusCode
  /** live 在售、reviewing 审核中、attention 需关注、draft 草稿、all */
  tab?: 'all' | 'live' | 'reviewing' | 'attention' | 'draft'
  model?: string
  ownership?: 'self' | 'third'
  source?: SourceTag
  seller_id?: ID
  pause_reason?: string
  /** 资产名 / 域名 */
  q?: string
  asset_id?: ID
}

export const listAdminAssets = (q?: PageQuery & { seller_id?: ID; source?: SourceTag; q?: string }, opts?: RequestOptions) =>
  http.get<Page<AdminAsset>>('/admin/assets', { ...opts, query: { ...q } })
export const listAdminListings = (q?: AdminListingQuery, opts?: RequestOptions) =>
  http.get<Page<AdminListing>>('/admin/listings', { ...opts, query: { ...q } })
/** 单个资产 / 挂牌（与列表同一结构） */
export const getAdminAsset = (id: ID, opts?: RequestOptions) => http.get<AdminAsset>(p`/admin/assets/${id}`, opts)
export const getAdminListing = (id: ID, opts?: RequestOptions) => http.get<AdminListing>(p`/admin/listings/${id}`, opts)
/** 手动权重：weight_override 1–1,000,000，null 恢复按公式计算 */
export const patchAdminListing = (id: ID, body: { weight_override: number | null; reason?: string }) =>
  http.patch<ListingDTO>(p`/admin/listings/${id}`, body)
/** 强制暂停（运营单人，必填原因 ≤500 字，写审计）：网关入口立即拦截，引擎侧约 30 秒内同步 */
export const forcePauseListing = (id: ID, body: { reason: string }) => http.post<unknown>(p`/admin/listings/${id}/force-pause`, body)
/** 解除暂停（必填复核结论）；卖家自己暂停的由卖家恢复 */
export const unpauseListing = (id: ID, body: { reason: string }) => http.post<unknown>(p`/admin/listings/${id}/unpause`, body)
/** 维持暂停并下架；violation 默认 true（确认违规） */
export const forceDelistListing = (id: ID, body: { reason: string; violation?: boolean }) =>
  http.post<unknown>(p`/admin/listings/${id}/force-delist`, body)

// ---- 与后端生成类型的编译期一致性检查（generated/review.ts 由 server/cmd/tsgen 生成，规则见 api/conform.ts） ----
export type ReviewContractChecks = [
  Expect<ConformsUnion<ListingStatusCode, E.ListingStatus>>,
  Expect<ConformsUnion<ReviewStatusCode, E.ReviewStatus>>,
  Expect<ConformsUnion<ReviewTypeCode, E.ReviewType>>,
  Expect<ConformsUnion<KycTypeCode, E.KYCType>>,
  Expect<ConformsUnion<Verdict, E.Verdict>>,
  Expect<Conforms<SellerBrief, G.SellerBrief>>,
  Expect<Conforms<ListingPrice, G.ListingPrice>>,
  Expect<Conforms<WindowMetrics, G.WindowMetrics>>,
  Expect<Conforms<ReviewBrief, G.ReviewBrief>>,
  Expect<Conforms<ListingDTO, G.ListingDTO>>,
  Expect<Conforms<NonNullable<ListingDTO['market_min']>, NonNullable<G.ListingDTO['market_min']>>>,
  Expect<Conforms<ListingDTO['stats_24h'], G.ListingDTO['stats_24h']>>,
  Expect<Conforms<AdminListing, G.AdminListing>>,
  Expect<Conforms<AdminLastSample, G.AdminLastSample>>,
  Expect<Conforms<ProxyView, G.ProxyView>>,
  Expect<Conforms<AssetDTO, G.AssetDTO>>,
  Expect<Conforms<NonNullable<AssetDTO['latest_probe']>, NonNullable<G.AssetDTO['latest_probe']>>>,
  Expect<Conforms<NonNullable<AssetDTO['pending_change']>, NonNullable<G.AssetDTO['pending_change']>>>,
  Expect<Conforms<AdminAsset, G.AdminAsset>>,
  Expect<Conforms<ReviewPriceRow, G.ReviewPriceRow>>,
  Expect<Conforms<ReviewItem, G.ReviewItem>>,
  Expect<Conforms<ReviewItem['seller_history'], G.ReviewItem['seller_history']>>,
  Expect<Conforms<NonNullable<ReviewItem['report']>, NonNullable<G.ReviewItem['report']>>>,
  Expect<Conforms<ReviewItem['timeline'][number], G.ReviewItem['timeline'][number]>>,
  Expect<Conforms<AutoRoute, G.AutoRoute>>,
  Expect<Conforms<ListingAudit, G.ListingAudit>>,
  Expect<Conforms<ReviewAutoSummary, G.ReviewAutoSummary>>,
  Expect<Conforms<PausedReview, G.PausedReview>>,
  Expect<Conforms<PausedReview['fingerprint_reports'][number], G.PausedReview['fingerprint_reports'][number]>>,
  Expect<Conforms<NonNullable<PausedReview['overhead']>, NonNullable<G.PausedReview['overhead']>>>,
  Expect<Conforms<PausedReview['risk_events'][number], G.PausedReview['risk_events'][number]>>,
  Expect<Conforms<NonNullable<PausedReview['seller_note']>, NonNullable<G.PausedReview['seller_note']>>>,
]
