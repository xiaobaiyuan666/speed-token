/**
 * 可信报告与卖家等级。
 * 字段以后端为准：server/internal/market/trust.go（报告）、trust_method.go（方法说明）、grade.go（等级、卖家列表、卖家后台）、
 * trust_appeal.go（申诉）。
 * 比例一律 ppm（1,000,000 = 100%）；样本不足的指标 value = null、insufficient = true（显示「样本不足」，不出数字）。
 */
import { http, p, type RequestOptions } from './http'
import type { ID, ISOTime, OverheadBearer, Page, SourceTag, VerifyStatus } from './types'
import type { QuoteSupplier, SellerKycType, Verdict, VerifyTrigger } from './market'
import type { CapsPromise, CapsView } from '@/utils/caps'

/** 卖家等级：优选 / 正常 / 观察 / 暂停（不用「信用」二字） */
export type SellerGradeCode = 'preferred' | 'normal' | 'watch' | 'suspended'

/** 报价表、挂牌详情、报告页、卖家列表上的等级标；没算过等级的卖家后端给 normal + is_new */
export interface GradeBadge {
  grade: SellerGradeCode
  is_new: boolean
  computed_at: ISOTime | null
  /** 平台人工临时调整中 */
  manual?: boolean
}

/** 每日评定的卖家整体表现，空值表示没有足够的公开依据。 */
export interface RecordRate { n: number; ppm: number | null }
export interface SellerRecord {
  window_days: number
  success?: RecordRate
  metering?: RecordRate
  sampling?: RecordRate
  disputes?: { decided: number; upheld: number | null }
}

export type TrustUnit = 'ppm' | 'ms' | 'tps_milli' | 'tps' | 'rpm' | 'tpm' | 'tokens' | 'count' | 'days' | 'requests' | ''

export interface TrustMetric {
  value: number | null
  sample_n: number
  unit: TrustUnit
  insufficient: boolean
  baseline: number | null
  flagged: boolean
  flag_rule?: string
}

export interface BaselineMetrics {
  ttft_p50_ms: number | null
  ttft_p95_ms: number | null
  non_stream_p95_ms: number | null
  tokens_per_sec: number | null
  probe_samples: number | null
  probe_failed: number | null
  meter_status: string | null
  meter_in_deviation_ppm: number | null
  meter_out_deviation_ppm: number | null
  rate_limit_status: string | null
  rate_limit_declared_rpm: number | null
  rate_limit_target_rpm: number | null
  rate_limit_429_ppm: number | null
  overhead_max_tokens: number | null
  overhead_min_tokens: number | null
  overhead_median_tokens: number | null
  identity_status: string | null
  official: boolean | null
}

export interface TrustBaseline {
  established_at: ISOTime
  report_count: number
  metrics: BaselineMetrics
}

export interface TrustCheckRecord {
  trigger: VerifyTrigger
  verdict: Verdict | null
  approved: boolean
  finished_at: ISOTime
}

export interface TrustAuthenticity {
  verify_status: VerifyStatus | 'none'
  fingerprint_exempt: boolean
  identity_pass: TrustMetric
  verify_pass: TrustMetric
  identity_pending_n: number
  last_sample_at: ISOTime | null
  last_sample_verdict: Verdict | null
  last_full_verify_at: ISOTime | null
  baseline_identity_status: string | null
  recent_checks: TrustCheckRecord[] | null
  window_days: number
  sampling_count: number
  sampling_passed: number
  identity_passed_n: number
  /** 近 30 天只因上游当时不可用而没完成的验真 / 抽检次数（不进 verify_pass，显示在稳定组）；老接口没有 */
  upstream_unavailable_n?: number
  /** 能力抽测（固定题集）近 30 天的汇总；老接口没有这个字段 */
  capability?: TrustCapability
}

export interface TrustCapability {
  /** value = 正确率（ppm），sample_n = 作答题数，baseline = 同模型各挂牌里最高的正确率（没有可比的挂牌时为 null） */
  correct: TrustMetric
  correct_n: number
  runs: number
  /** 同模型里参与对照的挂牌数（含本挂牌） */
  peer_n: number
  by_category: { category: string; asked: number; correct: number }[] | null
}

export interface TrustMeterProbe {
  at: ISOTime | null
  status: string
  in_deviation_ppm: number | null
  out_deviation_ppm: number | null
}

export interface TrustMetering {
  count_method: 'tokenizer' | 'ratio' | string
  meter_rebill: boolean
  consistency_7d: TrustMetric
  consistency_30d: TrustMetric
  unverifiable_7d_n: number
  rebilled_7d_n: number
  record_only: boolean
  last_probe: TrustMeterProbe | null
  baseline: TrustMeterProbe | null
}

export interface TrustStability {
  success_rate: TrustMetric
  rate_429: TrustMetric
  ttft_p95: TrustMetric
  /** 输入不超过 ttft_compare_max_input 的请求，与基线比 */
  ttft_p95_short_input?: TrustMetric
  latency_p95: TrustMetric
  timeout_rate: TrustMetric
  out_tps: TrustMetric
  last_probe: { at: ISOTime; ttft_p95: TrustMetric; non_stream_p95_ms: number | null } | null
  /** 近 7 天买家请求的工具调用正确率、结构化输出正确率、缓存命中率；只展示 */
  tool_ok?: TrustMetric
  json_ok?: TrustMetric
  cache_hit?: TrustMetric
  /** 近 7 天平台探测（存活探测与例行抽检）的成功率、流式首字延迟中位数；只展示，不参与偏差判定 */
  probe?: { success_rate: TrustMetric; ttft_p50: TrustMetric }
}

export type CapacityVerdict = 'ok' | 'below_declared' | 'unproven' | 'insufficient'

export interface TrustCapacity {
  declared_rpm: number
  declared_tpm: number
  peak_rpm: TrustMetric
  peak_tpm: TrustMetric
  rpm_achieved_ppm: number | null
  tpm_achieved_ppm: number | null
  rate_429: TrustMetric
  verdict: CapacityVerdict
  probe_status: string | null
  probe_target_rpm: number | null
  probe_429_ppm: number | null
}

export interface TrustOverhead {
  bearer: OverheadBearer
  min_tokens: number | null
  median_tokens: number | null
  max_tokens: number | null
  unstable: boolean
  baseline_max_tokens: number | null
  last_measured: TrustMetric
  measured_at: ISOTime | null
  traffic_median: TrustMetric
  traffic_p90: number | null
  traffic_max: number | null
  live_min: number | null
  live_max: number | null
  live_n: number
}

export type TrustGroup = 'authenticity' | 'metering' | 'stability' | 'capacity' | 'overhead'

export interface TrustDeviation {
  group: TrustGroup | string
  metric: string
  rule: string
  baseline: number | null
  observed: number | null
  unit: TrustUnit
}

export interface TrustCorrection {
  appeal_no: string
  target: AppealTarget | string
  note: string
  decided_at: ISOTime
}

export interface TrustParams {
  window_days: number
  auth_window_days: number
  min_checks: number
  ttft_slower_ppm: number
  ttft_slower_abs_ms: number
  tps_slower_ppm: number
  success_flag_ppm: number
  timeout_ms: number
  timeout_flag_ppm: number
  capacity_429_ppm: number
  capacity_low_ppm: number
  overhead_increase_ppm: number
  overhead_increase_abs: number
}

export interface TrustReport {
  seller_ref?: string
  listing_id: ID
  short_code: string
  model_code: string
  model_display_name: string
  /** 平台采购挂牌为平台展示名，不暴露供应商资产名 */
  asset_name: string
  seller_display_name: string
  /** 「卖家 · 分组」：同报价表；旧缓存可能缺省 */
  seller_name?: string
  group_name?: string | null
  /** 分组说明（前台标「卖家自述」） */
  group_note?: string | null
  /** 暂停原因码；upstream_cost = 卖家调价中 */
  pause_reason?: string | null
  seller_kyc_type: SellerKycType
  self_operated: boolean
  supplier: QuoteSupplier | null
  source_tag: SourceTag
  status: string
  listed_at: ISOTime | null
  seller_grade: GradeBadge
  seller_record?: SellerRecord | null
  computed_at: ISOTime
  window_days: number
  min_samples: number
  /** 查看者就是该卖家：显示「申诉」入口 */
  mine: boolean
  methodology_url: string
  params: TrustParams
  meter_mismatch_warn_ppm: number
  baseline: TrustBaseline | null
  authenticity: TrustAuthenticity
  metering: TrustMetering
  stability: TrustStability
  capacity: TrustCapacity
  overhead: TrustOverhead | null
  deviations: TrustDeviation[] | null
  notes: TrustDeviation[] | null
  appeals: { open_n: number; corrections: TrustCorrection[] | null }
  /** 能力标记与「承诺 vs 实测」；旧缓存缺省 */
  caps?: { capabilities: CapsView; promise: CapsPromise } | null
}

export type GradeRules = Record<string, number>

export interface Methodology {
  principles: string[]
  sections: { key: string; title: string; items: { key: string; name: string; how: string }[] }[]
  rules: Record<string, string>
  params: TrustParams
  grade_rules: GradeRules
  grade_labels: Record<SellerGradeCode, string>
  min_samples: number
  meter_mismatch_warn_ppm: number
  watch_weight_ppm: number
}

export interface PublicSeller {
  seller_ref: string
  display_name: string
  kyc_type: SellerKycType
  self_operated: boolean
  grade: GradeBadge
  seller_record?: SellerRecord | null
  listing_count: number
  models: string[] | null
  listings: { short_code: string; model_code: string }[] | null
  sample_n_30d: number
  success_rate_30d_ppm: number | null
  /** 卖家全部在售挂牌近 7 天平台探测的成功率与次数；买家样本不足时显示并标「探测」 */
  probe_success_rate_7d_ppm?: number | null
  probe_n_7d?: number
}

export interface SellerList extends Page<PublicSeller> {
  grade_counts: Partial<Record<SellerGradeCode, number>>
}

export interface SellerListQuery {
  grade?: SellerGradeCode[]
  model?: string
  page?: number
  page_size?: number
}

const pub = { skipAuthRedirect: true } as const

export const getTrustReport = (shortCode: string, opts?: RequestOptions) =>
  http.get<TrustReport>(p`/market/listings/${shortCode}/trust-report`, { ...opts, ...pub })
export const getMethodology = (opts?: RequestOptions) => http.get<Methodology>('/market/trust-methodology', { ...opts, ...pub })
export const getSellers = (q: SellerListQuery, opts?: RequestOptions) =>
  http.get<SellerList>('/market/sellers', {
    ...opts,
    ...pub,
    query: { grade: q.grade?.length ? q.grade.join(',') : undefined, model: q.model || undefined, page: q.page, page_size: q.page_size },
  })

/* ---------------- 卖家后台（/api/console/sell/grade、/sell/trust-appeals） ---------------- */

export type CriterionKey =
  | 'success_rate'
  | 'meter_consistency'
  | 'sampling_pass'
  | 'dispute_upheld'
  | 'dispute_upheld_rate'
  | 'violations'
  | 'listed_days'
  | 'requests'
  | 'listed_now'
  | 'buyers'
  | 'pending_risk'

export interface GradeCriterion {
  key: CriterionKey | string
  value: number | null
  sample_n: number
  unit: TrustUnit
  insufficient: boolean
  /** 整项暂不参与计算（兼容字段；现在申诉只剔除对应挂牌的数据） */
  excluded: boolean
  /** 申诉成立、暂不计入这一项的挂牌数 */
  excluded_listings?: number
  /** 申诉更正剔除了几段时间的样本 */
  excluded_periods?: number
  /** 因主导买家另算过「去掉后」的值并取了低的 */
  dominant_adjusted?: boolean
  better: 'higher' | 'lower'
  watch_threshold: number | null
  preferred_threshold: number | null
  watch_hit: boolean
  preferred_met: boolean
  /** ≥ 0：离观察还有这么多余量；< 0：已命中 */
  watch_margin: number | null
  /** ≤ 0：已达到优选；> 0：还差这么多 */
  preferred_gap: number | null
}

export interface SellerGrade {
  grade: SellerGradeCode
  is_new: boolean
  suspend_reason?: 'seller_frozen' | 'seller_exited' | 'account_disabled' | string
  window_days: number
  criteria: GradeCriterion[] | null
  computed_at: ISOTime
  grade_day: string
  /** 公式结果（人工调整时 grade 是调整后的） */
  formula_grade?: SellerGradeCode
  /** 生效中的人工调整（理由卖家能看到） */
  override?: OverrideBrief | null
}

export interface OverrideBrief {
  id: ID
  override_no: string
  target_grade: SellerGradeCode
  reason: string
  approved_at: ISOTime
  expires_at: ISOTime
}

export interface MyGrade {
  /** 每日计算、对外展示的那次；没算过为 null */
  official: SellerGrade | null
  /** 按现在数据实时重算（只给卖家自己看） */
  live: SellerGrade | null
  rules: GradeRules
  history: { day: string; grade: SellerGradeCode; is_new: boolean }[] | null
  labels: Record<SellerGradeCode, string>
}

export type AppealTarget = 'authenticity' | 'metering' | 'stability' | 'capacity' | 'overhead' | 'dispute' | 'grade'
/** 待受理 / 处理中 / 待复核 / 更正 / 维持 / 驳回 / 已撤回 */
export type AppealStatus = 'open' | 'processing' | 'reviewing' | 'corrected' | 'maintained' | 'rejected' | 'withdrawn'
export type AppealStage = 'submitted' | 'accepted' | 'reviewing' | 'concluded' | 'withdrawn'
export type AppealDecision = 'correct' | 'maintain' | 'reject'

export interface AppealEvent {
  action: 'submit' | 'accept' | 'propose' | 'return' | 'conclude' | 'withdraw' | 'recompute' | string
  at: ISOTime
  /** 只有管理端有：经办人 */
  actor?: string
  note?: string | null
  data?: Record<string, unknown> | null
}

export interface AppealProposal {
  decision: AppealDecision
  reason: string
  public_note?: string
  exclude_from?: ISOTime | null
  exclude_to?: ISOTime | null
  exclude_criteria?: string[] | null
  recompute: boolean
}

export interface TrustAppeal {
  id: ID
  appeal_no: string
  listing_id: ID | null
  short_code: string | null
  target: AppealTarget
  statement: string
  evidence_keys: string[] | null
  status: AppealStatus
  stage: AppealStage
  decision_basis: string | null
  public_note: string | null
  /** 旧口径（之前）：这之前不计入等级 */
  exclude_until: ISOTime | null
  exclude_from: ISOTime | null
  exclude_to: ISOTime | null
  exclude_criteria: string[] | null
  recomputed_at: ISOTime | null
  handled_at: ISOTime | null
  decided_at: ISOTime | null
  reply_deadline: ISOTime
  overdue: boolean
  due_soon: boolean
  created_at: ISOTime
  events: AppealEvent[] | null
  /** 提交即由系统受理 */
  auto_accepted?: boolean
  /* 以下只有管理端有 */
  /** 同一卖家 7 天内第 4 条起不自动受理，留在待受理 */
  repeat?: boolean
  /** 系统预填的结论草案与依据（只是草案，初审仍由运营提交、另一人复核） */
  system_draft?: AppealSystemDraft | null
  seller_id?: ID
  seller_name?: string
  handler_name?: string | null
  proposer_id?: ID | null
  proposer_name?: string | null
  proposed_at?: ISOTime | null
  proposal?: AppealProposal | null
  reviewer_name?: string | null
  review_note?: string | null
}

/** 系统核到的平台自身故障记录 */
export interface AppealFault {
  kind: 'egress' | 'engine_sync' | 'probe_budget' | 'reconcile'
  label: string
  from: ISOTime
  to: ISOTime
  count: number
  criterion: string
}

export interface AppealSystemDraft {
  rule: string
  version: number
  proposal: AppealProposal
  faults: AppealFault[]
  window_days: number
  repeat?: boolean
  at: ISOTime
}

export interface CreateAppealBody {
  listing_id?: ID
  target: AppealTarget
  statement: string
  evidence_keys: string[]
}

export const getMyGrade = (opts?: RequestOptions) => http.get<MyGrade>('/console/sell/grade', opts)
export const listMyAppeals = (page = 1, opts?: RequestOptions) => http.get<Page<TrustAppeal>>('/console/sell/trust-appeals', { ...opts, query: { page } })
export const createAppeal = (body: CreateAppealBody, opts?: RequestOptions) => http.post<TrustAppeal>('/console/sell/trust-appeals', body, opts)
export const withdrawAppeal = (id: ID, opts?: RequestOptions) => http.post<TrustAppeal>(p`/console/sell/trust-appeals/${id}/withdraw`, {}, opts)
