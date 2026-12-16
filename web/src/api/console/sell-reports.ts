/**
 * 质量报告（/api/console/sell/quality、/sell/logs）；总览、收入流水读 /sell/revenue；
 * /sell/risk-events 给挂牌和资产详情页展示暂停原因与复核进度。
 * 字段以后端为准：quality、revenue 在 server/internal/report/console.go，logs 在 server/internal/billing/logs.go。
 * 比例一律 ppm（1,000,000 = 100%），样本不足时为 null（显示「—」）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, OverheadBearer, Page, PageQuery, SourceTag } from '../types'

export type MetricWindow = '5m' | '1h' | '24h' | '7d' | '30d'

/** 挂牌某窗口的指标（listing_metrics） */
export interface WindowMetrics {
  window: MetricWindow
  success_rate_ppm: number | null
  ttft_p50_ms: number | null
  rate_429_ppm: number | null
  /** 估算计费占比 */
  estimated_usage_ratio_ppm: number | null
  /** 计量偏差超容差占比 */
  meter_dev_ratio_ppm: number | null
  volume_tokens: number
  sample_n: number
  computed_at: ISOTime | null
}

/** 最近一次已完成验真的摘要 */
export interface VerifySummary {
  trigger: VerifyTrigger
  verdict: 'pass' | 'fail' | 'gray'
  finished_at: ISOTime
  groups: Record<string, string>
}

/** normal 正常 / degraded 降权 / fallback 兜底 */
export type QualityTier = 'normal' | 'degraded' | 'fallback'

export type QualityIssue = 'failure' | 'throttle' | 'latency' | 'interrupted'

export interface QualityPeriod {
  requests: number
  failed: number
  limited: number
  interrupted: number
  streams?: number
  disconnected?: number
  success_rate_ppm: number | null
  ttft_ms: number | null
}

/** 连续两段完整的 60 分钟，共用两段之前的 24 小时基准。只用于卖家排查。 */
export interface RecentQuality {
  until: ISOTime
  current: QualityPeriod
  previous: QualityPeriod
  baseline: QualityPeriod
  issues: QualityIssue[]
  previous_issues: QualityIssue[]
  ongoing?: { issue: QualityIssue; trend: 'worse' | 'easing' | 'steady' }[]
  status: 'attention' | 'watch' | 'improved' | 'quiet'
}

export interface QualityItem {
  stream_warning?: import('@/components/streamReview').StreamWarning
  listing_id: ID
  /** 仅自有且可管理的资产提供跳转 */
  asset_id?: ID
  short_code: string
  model_code: string
  asset_name: string
  source_tag: SourceTag
  /** 挂牌状态（小写码，如 listed、paused） */
  status: string
  pause_reason: string | null
  verify_status: 'none' | 'verified' | 'rechecking' | 'suspended'
  last_verified_at: ISOTime | null
  quality_tier: QualityTier
  route_tier: 'normal' | 'fallback'
  weight: number
  metrics: WindowMetrics[]
  recent?: RecentQuality
  /** 同模型在售挂牌近 24 小时中位数（样本不足的挂牌不参与） */
  model_median_24h: { success_rate_ppm: number | null; ttft_p50_ms: number | null; listings: number }
  /** 近 24 小时失败请求按状态码分布 */
  errors_24h: { status_code: number | null; count: number }[]
  verification: VerifySummary | null
  /** 近 7 天计量偏差均值；老后端没有这个字段 */
  meter_bias_7d?: MeterBias
}

/**
 * 计量偏差均值：近 window_days 天按平台计数 token 加权的 (上游 − 平台) ÷ 平台，ppm 带符号（正 = 上游报多）。
 * 只算已计费、做了交叉校验、该侧平台计数已校准的调用；样本条数低于 min_samples 时 *_ppm 为 null（样本不足不出数）。
 */
export interface MeterBias {
  in_ppm: number | null
  out_ppm: number | null
  in_samples: number
  out_samples: number
  window_days: number
}

export interface QualityResp {
  /** 样本门槛：样本数低于此值的指标为 null */
  min_samples: number
  computed_at: ISOTime
  items: QualityItem[]
}

export type SellDeliveryOutcome = 'all' | 'delivered' | 'limited' | 'service_errors' | 'stream_errors' | 'disconnected' | 'other'

export interface SellLogQuery extends PageQuery {
  listing_id?: ID
  model?: string
  /** RFC3339 或 YYYY-MM-DD；默认近 24 小时，最长 31 天 */
  from?: string
  to?: string
  status?: 'success' | 'failed'
  /** 交付明细按最终调用去重，使用挂牌与报告的精确起止时间，不叠加计费状态。 */
  delivery_outcome?: SellDeliveryOutcome
  billing_state?: SellBillingState
}

/** charged 已计费 / charged_estimated 估算 / charged_platform 按平台计数 / failed / blocked / probe 验真与抽检（平台承担） */
export type SellBillingState = 'charged' | 'charged_estimated' | 'charged_platform' | 'failed' | 'blocked' | 'probe'

/** 卖出明细一行：不含买家身份、买家请求 ID 和正文；id 是用量记录 ID（use_…） */
export interface SellLog {
  id: ID
  request_time: ISOTime
  model_code: string
  listing_id: ID | null
  listing_short_code: string | null
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  gross_micros: Micro
  platform_fee_micros: Micro
  seller_income_micros: Micro
  fee_rate_ppm: number
  duration_ms: number | null
  ttft_ms: number | null
  status_code: number | null
  delivery_issue?: 'disconnected' | 'interrupted' | 'error'
  delivery_outcome?: Exclude<SellDeliveryOutcome, 'all'>
  billing_state: SellBillingState | ''
  meter: {
    usage_source: string
    upstream_input_tokens: number | null
    upstream_output_tokens: number | null
    platform_input_tokens: number | null
    platform_output_tokens: number | null
    meter_state: string | null
    count_skipped: boolean
    /** 该侧平台计数没有校准：交叉校验对该侧只记录、不改判 */
    in_uncalibrated?: boolean
    out_uncalibrated?: boolean
    /** seller 方式（纯净计费）已扣除、不计费的附加 token；其他为 null */
    overhead_deducted?: number | null
    /** buyer 方式计入的附加 token；其他为 null */
    overhead_included?: number | null
  }
  stream: boolean
  /** 内容安全拦截：输出中途未通过内容安全检查、平台中断了输出（照常结算）；没有时不返回 */
  content_blocked?: boolean
  /** 附加提示词：seller 已从输入里扣除、不计费；buyer 含在输入里。旧记录 bearer 为 null */
  overhead_tokens?: number
  overhead_bearer?: OverheadBearer | null
}

export interface ListingRef {
  listing_id: ID
  short_code: string
  model_code: string
  asset_name: string
  source_tag: SourceTag
}

/** 卖出侧指标：成交额 = 平台服务费 + 卖家应结（含平台承担的探针成交） */
export interface SellStat {
  req_n: number
  success_n: number
  success_rate_ppm: number | null
  in_tokens: number
  out_tokens: number
  gross_micros: Micro
  platform_fee_micros: Micro
  income_micros: Micro
}

export interface RevenueItem extends SellStat {
  day?: string
  model_code?: string
  listing?: ListingRef
  /** 当日生成的冲正（负数，按日分组时给出） */
  reversal_micros?: Micro
}

export interface RevenueResp {
  from: string
  to: string
  group_by: 'day' | 'model' | 'listing'
  summary: SellStat
  balances: {
    pending_micros: Micro
    payable_micros: Micro
    requested_micros: Micro
    settled_micros: Micro
    transferred_micros: Micro
    debt_micros: Micro
    probe_pending_micros?: Micro
  }
  /** 区间内的验真补偿（已含在 summary 的成交额与应结里） */
  probe_income_micros?: Micro
  /** 当前生效的平台服务费率 */
  fee_rate_ppm: number | null
  items: RevenueItem[]
}

export interface RevenueQuery {
  /** YYYY-MM-DD；默认近 7 天，最长 92 天 */
  from?: string
  to?: string
  group_by?: 'day' | 'model' | 'listing'
}

export type VerifyTrigger = 'listing' | 'sample' | 'manual' | 'dispute' | 'change'

/** 验真报告（卖家视图，不含题目原文；server/internal/verification/dto.go ReportView） */
export interface VerificationReport {
  id: ID
  listing_id: ID
  trigger: VerifyTrigger
  scope: 'full' | 'quick' | 'quick_identity' | 'identity' | 'meter' | 'official_tokenizer'
  requested_by: 'seller' | 'operator' | 'system'
  state: 'queued' | 'running' | 'finished' | 'cancelled' | 'error'
  verdict: 'pass' | 'fail' | 'gray' | null
  gray_flag: boolean
  conclusion: string
  error_code: string | null
  official: boolean
  notes: string[]
  progress: { done: number; total: number }
  groups: {
    code: string
    name: string
    status: string
    reason: string | null
    reason_text: string | null
    suggestion: string | null
    summary: string
    duration_ms: number
    retested: boolean
  }[]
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

export interface VerificationPage extends Page<VerificationReport> {
  quota: { daily_max: number; used: number; next_available_at: ISOTime | null }
}

export interface SellerRiskEvent {
  id: ID
  listing_id: ID | null
  type: string
  summary: string
  action_taken: string
  status: 'open' | 'resolved'
  created_at: ISOTime
}

export const getQuality = (opts?: RequestOptions) => http.get<QualityResp>('/console/sell/quality', opts)
export const listSellLogs = (q?: SellLogQuery, opts?: RequestOptions) =>
  http.get<Page<SellLog>>('/console/sell/logs', { ...opts, query: { ...q } })
export const getRevenue = (q?: RevenueQuery, opts?: RequestOptions) =>
  http.get<RevenueResp>('/console/sell/revenue', { ...opts, query: { ...q } })
/**
 * 挂牌验真报告（「验真与抽检」时间线按挂牌逐个拉取后合并）。
 * 按页返回记录与验真额度。
 */
export const listVerificationReports = (listingId: ID, q?: PageQuery, opts?: RequestOptions) =>
  http.get<VerificationPage>(p`/console/sell/listings/${listingId}/verifications`, { ...opts, query: { ...q } })
/** 卖家级验真与抽检时间线的一行：报告 + 所属挂牌摘要（GET /api/console/sell/verifications） */
export interface SellerVerificationRow extends VerificationReport {
  model_code: string
  /** 上架过才有 */
  short_code: string | null
  asset_id: ID
  asset_name: string
}

export interface SellerVerificationQuery extends PageQuery {
  listing_id?: ID
  asset_id?: ID
  /** listing / sample / manual / dispute / change，可逗号分隔多个 */
  trigger?: string
  verdict?: 'pass' | 'fail' | 'gray'
  /** RFC3339 */
  from?: string
  to?: string
}

/** 本人全部挂牌的验真与抽检报告（按创建时间倒序分页） */
export const listSellerVerifications = (q?: SellerVerificationQuery, opts?: RequestOptions) =>
  http.get<Page<SellerVerificationRow>>('/console/sell/verifications', { ...opts, query: { ...q } })
export const listSellerRiskEvents = (q?: PageQuery) => http.get<Page<SellerRiskEvent>>('/console/sell/risk-events', { query: { ...q } })
/** 卖家概览「卖出回报」轮询：light=1 只取最新几条（最多 20），不算总数（total 为 -1） */
export const getSellFeed = (pageSize = 8, opts?: RequestOptions) =>
  http.get<Page<SellLog>>('/console/sell/logs', { ...opts, query: { page_size: pageSize, light: 1 } })
