// 由 server/cmd/tsgen 生成。修改后端 DTO 后，在 server/ 下执行 make tsgen。
// 挂牌管理与上架审核：server/internal/review（handlers.go、audits.go、auto_approve.go）、asset（dto.go、admin.go）
import type { ISOTime } from '../types'
import type { AssetType, EngineState, KYCType, ListingStatus, ModelKind, OverheadBearer, PausedBy, Protocol, ProxyScheme, ReviewStatus, ReviewType, RouteTier, SourceTag, Verdict, VerifyStatus } from './enums'

/** Go：review.ReviewDTO */
export interface ReviewItem {
  id: string
  no: string
  type: ReviewType
  status: ReviewStatus
  risk_tags: string[]
  submitted_at: ISOTime
  waited_minutes: number
  decided_at: ISOTime | null
  opinion: string | null
  reviewer_id: string | null
  reused_report: boolean
  asset_version_id: string | null
  listing: ListingDTO
  asset: AssetDTO
  seller: SellerBrief
  seller_history: { listed: number; submissions: number; rejections: number; system_or_operator_pauses: number; fingerprint_hits: number }
  same_host_other_sellers: number
  pricing: ReviewPriceRow[]
  report: { id: string; verdict: Verdict | null; gray_flag: boolean; suspicion_score: number | null; finished_at: ISOTime | null; items: unknown } | null
  seller_statements: unknown
  timeline: { review_id: string; type: ReviewType; status: ReviewStatus; submitted_at: ISOTime; decided_at: ISOTime | null; opinion: string | null }[]
  can_approve: boolean
  approve_block_reason: string | null
  gray_decidable: boolean
  auto_route: AutoRoute | null
  audit: ListingAudit | null
}

/** Go：review.priceRow */
export interface ReviewPriceRow {
  item: string
  listing_micros_per_m: number
  ref_micros_per_m: number
  ratio_to_ref_ppm: number
  cap_micros_per_m: number | null
  floor_micros_per_m: number | null
  market_min_micros_per_m: number | null
}

/** Go：review.AutoRoute */
export interface AutoRoute {
  approved: boolean
  outcome?: string
  reasons: string[]
  new_seller?: boolean
  audit?: string
  low_price_watch?: boolean
  rule: string
  version: number
  at: ISOTime
}

/** Go：review.AuditDTO */
export interface ListingAudit {
  review_id: string
  listing_id: string
  listing_short_code: string | null
  listing_name: string
  model_code: string
  seller_id: string
  seller_name: string | null
  reason: string
  created_at: ISOTime
  due_at: ISOTime
  result: string | null
  handled_by: string | null
  handled_at: ISOTime | null
  note: string | null
  listing_status: string
}

/** Go：review.AutoSummary */
export interface ReviewAutoSummary {
  auto_approved: number
  auto_returned: number
  to_manual: number
  reasons: Record<string, number>
  open_audits: number
  paused_reviews: number
}

/** Go：review.PausedReviewDTO */
export interface PausedReview {
  auto_retest: boolean
  human_reason: string | null
  listing_id: string
  listing_short_code: string | null
  listing_name: string
  model_code: string
  seller_id: string
  seller_name: string | null
  pause_reason: string
  pause_note: string | null
  paused_at: ISOTime
  paused_hours: number
  fingerprint_reports: { report_id: string; scope: string; verdict: string | null; suspicion_score: number | null; finished_at: ISOTime | null }[]
  overhead?: { baseline_tokens: number | null; effective_tokens: number | null; last_tokens: number | null; measured_at: ISOTime | null; retested_after_pause: boolean; deviation_ppm: number | null }
  success_rate_ppm_before: number | null
  risk_events: { rule_code: string; created_at: ISOTime; evidence: unknown }[]
  seller_note: { note: string; file_keys: string[]; created_at: ISOTime } | null
  suggest: string
  suggest_reason: string
}

/** Go：asset.ListingDTO */
export interface ListingDTO {
  id: string
  asset_id: string
  asset_name: string
  seller_id: string
  model_code: string
  model_display_name: string
  upstream_model: string
  short_code: string | null
  status: ListingStatus
  sub_status: string | null
  paused_by: PausedBy | null
  pause_reason: string | null
  pause_note: string | null
  paused_at: ISOTime | null
  verify_status: VerifyStatus
  last_verified_at: ISOTime | null
  last_report_id: string | null
  protocol: Protocol
  source_tag: SourceTag
  rpm_limit: number
  tpm_limit: number
  price: ListingPrice | null
  scheduled_price: ListingPrice | null
  price_changes_left: number
  price_changes_system: number
  market_min: { price_in_micros_per_m: number; price_out_micros_per_m: number } | null
  is_market_min: boolean
  price_rank: number
  price_rank_total: number
  below_floor: boolean
  above_cap: boolean
  low_price_watch_until: ISOTime | null
  metrics_1h: WindowMetrics
  quality_tier: string
  metrics_24h: WindowMetrics
  stats_24h: { requests: number; successes: number; volume_tokens: number; gross_amount_micros: number }
  weight: number
  weight_override: number | null
  route_tier: RouteTier
  route_score_ppm: number | null
  engine_state: EngineState
  auto_approved: boolean
  delist_violation: boolean
  active_review: ReviewBrief | null
  latest_review: ReviewBrief | null
  reject_reason: string | null
  reject_source: string | null
  pending_change: { kind: ReviewType; asset_version_id: string; rpm_limit?: number; tpm_limit?: number; upstream_model?: string; base_host?: string; key_masked?: string; full_review: boolean; requested_at?: ISOTime; proxy?: ProxyView; proxy_cleared?: boolean } | null
  overhead_bearer: OverheadBearer
  overhead_bearer_pending: OverheadBearer | null
  overhead_bearer_effective_at: ISOTime | null
  overhead_tokens: number | null
  overhead_last_tokens: number | null
  overhead_baseline_tokens: number | null
  overhead_measured_at: ISOTime | null
  overhead_min_tokens: number | null
  overhead_median_tokens: number | null
  overhead_unstable: boolean
  overhead_cache_hit_ppm: number | null
  overhead_cache_source: string | null
  overhead_cost_micros: number | null
  overhead_cost_max_micros: number | null
  data_policy: { retention: string | null; retention_days: number | null; training: boolean | null; region: string | null; policy_url: string | null; note: string | null } | null
  data_policy_pending: { retention: string | null; retention_days: number | null; training: boolean | null; region: string | null; policy_url: string | null; note: string | null } | null
  data_policy_effective_at: ISOTime | null
  data_policy_updated_at: ISOTime | null
  listed_at: ISOTime | null
  auto_retest: { enabled: boolean; attempts: number; last_result?: string; next_at: ISOTime | null; last_at: ISOTime | null; budget_stopped_today: boolean; repeated: boolean; delist_at: ISOTime | null; needs_new_key: boolean; review_needed: boolean; human_reason: string | null; note_at: ISOTime | null } | null
  recovery_task?: { kind: string; status: string; id: string }
  recovery_result?: { kind: string; id: string; result: string; finished_at: ISOTime }
  model_kind: ModelKind
  capabilities: { tools: string; vision: string; json_mode: string; declared: { tools: boolean; vision: boolean; json_mode: boolean; context_length: number | null; max_output: number | null; ttft_p50_ms: number | null }; verified_at: ISOTime | null }
  status_changed_at: ISOTime
  created_at: ISOTime
  updated_at: ISOTime
}

/** Go：asset.adminListingDTO */
export interface AdminListing extends ListingDTO {
  seller: SellerBrief
  base_url: string
  base_host: string
  metrics_7d: WindowMetrics
  last_sample: AdminLastSample | null
}

/** Go：asset.lastSampleDTO */
export interface AdminLastSample {
  report_id: string
  at: ISOTime
  verdict: Verdict
  in_deviation_ppm: number | null
  out_deviation_ppm: number | null
}

/** Go：asset.AssetDTO */
export interface AssetDTO {
  id: string
  seller_id: string
  type: AssetType
  name: string
  summary: string | null
  source_note: string | null
  base_host: string
  base_url?: string
  resolved_ips?: string[]
  protocol: Protocol
  source_tag: SourceTag
  endpoint_vendor: string | null
  key_masked: string
  key_destroyed: boolean
  proxy: ProxyView | null
  timeout_sec: number
  stream_timeout_sec: number
  current_version_id: string | null
  listing_counts: Record<string, number>
  gross_24h_micros: number
  pending_change: { kind: ReviewType; asset_version_id: string; rpm_limit?: number; tpm_limit?: number; upstream_model?: string; base_host?: string; key_masked?: string; full_review: boolean; requested_at?: ISOTime; proxy?: ProxyView; proxy_cleared?: boolean } | null
  latest_probe: { task_id: string; status: string; finished_at: ISOTime | null; connectivity: string | null } | null
  listings?: ListingDTO[]
  po_reservations?: { purchase_order_id: string; po_no: string; model_code: string; reserved_rpm: number; reserved_tpm: number; exclusive: boolean }[]
  created_at: ISOTime
  updated_at: ISOTime
  responses_native: boolean
  responses_native_auto: boolean
  platform_id: string | null
  platform_name: string | null
  group_name: string | null
  group_note: string | null
}

/** Go：asset.adminAssetDTO */
export interface AdminAsset extends AssetDTO {
  seller: SellerBrief
  same_host_other_sellers: number
}

/** Go：asset.sellerBrief */
export interface SellerBrief {
  id: string
  phone_masked: string
  real_name: string | null
  kyc_type: KYCType
  seller_since: ISOTime | null
  self_operated: boolean | null
}

/** Go：asset.metricsDTO */
export interface WindowMetrics {
  success_rate_ppm: number | null
  ttft_p50_ms: number | null
  rate_429_ppm: number | null
  sample_n: number
}

/** Go：asset.reviewBrief */
export interface ReviewBrief {
  id: string
  type: ReviewType
  status: ReviewStatus
  opinion: string | null
  submitted_at: ISOTime
  decided_at: ISOTime | null
}

/** Go：asset.ProxyView */
export interface ProxyView {
  scheme: ProxyScheme
  host: string
  port: number
  auth_configured: boolean
  failures_24h?: number
  last_failure_reason?: string
  last_failure_at?: ISOTime
}

/** Go：pricing.VersionDTO */
export interface ListingPrice {
  id: string
  price_in_micros_per_m: number
  price_out_micros_per_m: number
  price_cache_read_micros_per_m: number
  price_cache_write_micros_per_m: number
  cache_supported: boolean
  effective_from: ISOTime
  effective_to: ISOTime | null
  change_kind: string
  canceled: boolean
  created_at: ISOTime
}
