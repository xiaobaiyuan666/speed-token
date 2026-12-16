/**
 * 用量明细（/api/console/buy/usage、/buy/logs）；总览也读这里。
 * 字段以后端为准：聚合 server/internal/report/console.go（buyUsage），逐请求 server/internal/billing/logs.go。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, OverheadBearer, Page, PageQuery, SourceTag } from '../types'
import type { DisputeStatusCode } from './disputes'

/* ---------------- 聚合 GET /buy/usage ---------------- */

export interface UsageQuery {
  /** YYYY-MM-DD（北京时间自然日），默认近 7 天，最长 31 天 */
  from?: string
  to?: string
  /** tag = 按用量标签（读明细，最多 200 个标签，其余合并成 other 行） */
  group_by?: 'day' | 'model' | 'key' | 'listing' | 'tag' | 'project'
  model?: string
  /** Key ID（注意参数名是 key，不是 key_id） */
  key?: ID
  /** 按挂牌 / 卖家筛选 */
  listing_id?: ID
  seller_id?: ID
  /** 用量标签精确匹配；untagged=true 只看没打标签的（两者不能同时给） */
  tag?: string
  untagged?: boolean
  /** 项目（prj_…；none = 未分组）；group_by=project 按项目分组 */
  project_id?: ID
}

export interface BuyStat {
  req_n: number
  success_n: number
  /** ppm；没有请求为 null */
  success_rate_ppm: number | null
  avg_duration_ms: number | null
  avg_ttft_ms: number | null
  in_tokens: number
  out_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  total_tokens: number
  cost_micros: Micro
  estimated_n: number
  platform_billed_n: number
}

export interface UsageListingRef {
  listing_id: ID
  short_code: string
  model_code: string
  asset_name: string
  source_tag: SourceTag
}

export interface UsageItem extends BuyStat {
  /** group_by=day */
  day?: string
  /** group_by=model */
  model_code?: string
  /** group_by=key */
  api_key_id?: ID
  key_name?: string
  /** group_by=listing；没有命中挂牌的请求（拦截、失败）为一行无 listing 的汇总 */
  listing?: UsageListingRef
  /** group_by=tag：用量标签，'' = 没打标签；other 行（超出前 200 个标签的合并）没有 tag */
  tag?: string
  other?: boolean
  /** group_by=project：未分组的一行没有 project_id、unassigned = true */
  project_id?: ID
  project_name?: string
  unassigned?: boolean
  /** 占区间消费金额的比例（ppm） */
  share_ppm: number | null
}

export interface UsageSummary {
  from: string
  to: string
  group_by: string
  summary: BuyStat
  items: UsageItem[]
}

/* ---------------- 逐请求 GET /buy/logs ---------------- */

/** 后端计费状态码（billing.BillingLabel） */
export type BillingState = 'charged' | 'charged_platform' | 'charged_estimated' | 'failed' | 'blocked' | 'probe'
export type UsageSource = 'upstream' | 'estimated' | 'platform' | 'platform_estimated'

export interface LogQuery extends PageQuery {
  /** RFC3339 或 YYYY-MM-DD；默认近 24 小时；最长 31 天 */
  from?: string
  to?: string
  model?: string
  api_key_id?: ID
  listing_id?: ID
  /** blocked = 被拦截（转发前就拒了、没发往上游） */
  status?: 'success' | 'failed' | 'blocked'
  billing_state?: Exclude<BillingState, 'probe'>
  /** 前缀匹配 */
  request_id?: string
  /** 按卖家筛选（usr_…） */
  seller_id?: ID
  /** 买家自带的追踪号（请求头 X-Request-Id），精确匹配 */
  client_request_id?: string
  /** 用量标签（X-ST-Tag / 请求体 user）精确匹配；untagged=true 只看没打标签的 */
  tag?: string
  untagged?: boolean
  /** 项目（prj_…；none = 未分组） */
  project_id?: ID
}

export interface CallLog {
  request_id: string
  request_time: ISOTime
  ended_at: ISOTime | null
  model_code: string
  listing_id: ID | null
  listing_short_code: string | null
  /** 卖家展示名（资产名称） */
  seller_name: string | null
  /** 卖家用户 ID（勾选多笔发起争议时按它分组；旧接口没有） */
  seller_id?: ID | null
  self_operated: boolean
  source_tag: SourceTag | null
  route_mode: 'smart' | 'pinned'
  api_key_id: ID | null
  api_key_name: string | null
  /** 不含缓存命中部分 */
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  /** 逐请求费用（微元），6 位小数显示 */
  cost_micros: Micro
  /** 按该模型当前官方参考价估算的同量成本（「较官方参考价」列）；失败、未计费或模型没有参考价为 null */
  ref_cost_micros?: Micro | null
  duration_ms: number | null
  ttft_ms: number | null
  status_code: number | null
  /** 完整交付。已扣费的流式中断也可能为 false。 */
  success: boolean
  client_disconnected?: boolean
  error_code: string | null
  billing_state: BillingState
  usage_source: UsageSource
  /** chat → /v1/chat/completions；messages → /v1/messages */
  call_type: 'chat' | 'messages' | 'responses' | 'embeddings' | 'rerank'
  stream: boolean
  /** 附加提示词：seller 已从输入里扣除、不计费；buyer 含在输入里。旧记录 bearer 为 null */
  overhead_tokens?: number
  overhead_bearer?: OverheadBearer | null
  /** 可勾选发起争议（已计费、有费用、在争议期内、没有进行中的争议；与详情同口径） */
  can_dispute?: boolean
  /** 失败的改法与控制台去处（按 error_code）；成功的没有 */
  fix?: string
  help?: string
  /** 买家追踪号（X-Request-Id）与用量标签（X-ST-Tag / 请求体 user）；没带为 null（旧接口没有） */
  client_request_id?: string | null
  tag?: string | null
  /** 请求时 Key 所属的项目；未分组为 null */
  project_id?: ID | null
  project_name?: string | null
}

export interface LogSummary {
  requests: number
  /** 0~1；没有请求为 null */
  success_rate: number | null
  avg_duration_ms: number | null
  total_tokens: number
  cost_micros: Micro
}

export interface LogPage extends Page<CallLog> {
  /** 随筛选联动的汇总 */
  summary: LogSummary
  updated_at: ISOTime
}

export interface LogLineItem {
  item: 'input' | 'output' | 'cache_read' | 'cache_write'
  tokens: number
  unit_price_micros_per_m: MicroPerMTok
  /** 分项四舍五入，仅展示；合计以 cost_micros 为准 */
  subtotal_micros: Micro
}

export interface LogMeter {
  usage_source: UsageSource
  upstream_input_tokens: number | null
  upstream_output_tokens: number | null
  platform_input_tokens: number | null
  platform_output_tokens: number | null
  meter_state: 'consistent' | 'rebilled' | 'under_report' | 'unverifiable' | 'deviation_raw' | null
  count_skipped: boolean
  /** 该侧平台计数没有校准：交叉校验对该侧只记录、不改判 */
  in_uncalibrated?: boolean
  out_uncalibrated?: boolean
  /** seller 方式（纯净计费）已扣除、不计费的附加 token；其他为 null */
  overhead_deducted?: number | null
  /** buyer 方式计入的附加 token；其他为 null */
  overhead_included?: number | null
}

export interface RouteReceipt {
  requested_model_code?: string | null
  requested_listing_short_code?: string | null
  fallback_allowed?: boolean | null
  fallback_reason?: 'pinned_failure' | 'model_unavailable' | 'model_failed' | null
}

/** 一次调用尝试。单次指定也可保留回执。 */
export interface LogAttempt {
  attempt: number
  model_code?: string | null
  route_receipt?: RouteReceipt | null
  listing_short_code: string | null
  status_code: number | null
  error_code?: string | null
}

export interface CallLogDetail extends CallLog, RouteReceipt {
  latest_dispute?: { id: ID; dispute_no: string; status: DisputeStatusCode; active: boolean }
  /** 只取调用时保存的选择和价格版本。旧记录可能没有选择快照。 */
  route_changed?: boolean | null
  price_id?: ID | null
  price_effective_from?: ISOTime | null
  /** 对应冲正实际退回的买家流水，原扣款 cost_micros 不变。 */
  refund?: {
    amount_micros: Micro
    cash_refundable_micros: Micro
    cash_transferred_micros: Micro
    gift_micros: Micro
  }
  items: LogLineItem[]
  paid_by_cash_micros: Micro
  paid_by_cash_refundable_micros: Micro
  paid_by_cash_transferred_micros: Micro
  paid_by_gift_micros: Micro
  meter: LogMeter
  /** 切换尝试链路；拿不到中间记录时为空数组 */
  attempts: LogAttempt[] | null
  client_disconnected: boolean
  can_dispute: boolean
  dispute_deadline: ISOTime | null
}

export interface ChargeCheck extends Pick<CallLog, 'request_id' | 'model_code' | 'request_time' | 'cost_micros' | 'status_code'> {
  dispute_deadline: ISOTime
  disconnected: boolean
  issues: ('status_error' | 'response_error' | 'stream_interrupted' | 'client_disconnected' | 'output_blocked' | 'token_mismatch' | 'token_mismatch_estimate')[]
  detail: string
}

export interface ChargeReport {
  from: ISOTime
  as_of: ISOTime
  items: ChargeCheck[]
  truncated: boolean
}

export const getChargeChecks = (opts?: RequestOptions, after?: string) =>
  http.get<ChargeReport>('/console/buy/charge-checks', { ...opts, query: { after } })

export const getUsage = (q?: UsageQuery, opts?: RequestOptions) =>
  http.get<UsageSummary>('/console/buy/usage', { ...opts, query: { ...q } })
export const listLogs = (q?: LogQuery, opts?: RequestOptions) => http.get<LogPage>('/console/buy/logs', { ...opts, query: { ...q } })
export const getLog = (requestId: string, opts?: RequestOptions) => http.get<CallLogDetail>(p`/console/buy/logs/${requestId}`, opts)

/* ---- 按请求 ID 查原因、拒绝日志 ---- */

export interface RequestLookup {
  found: boolean
  /** usage 用量记录（含转发前被拦截的）；rejection 拒绝日志（Key 不可用，鉴权阶段就拒了） */
  source?: 'usage' | 'rejection'
  request_id: string
  request_time?: ISOTime
  model_code?: string
  api_key_id?: ID
  api_key_name?: string | null
  /** 用量记录走的挂牌（拒绝日志没有） */
  listing_id?: ID | null
  status_code?: number
  success: boolean
  billing_state?: BillingState
  error_code?: string
  /** 拒绝日志里网关的原文（固定中文） */
  message?: string
  fix?: string
  help?: string
  /** 同一分钟同一错误又被拒的次数 */
  repeat_count?: number
  /** 没查到时的说明 */
  hint?: string
  /** 按平台请求 ID 还是买家追踪号（X-Request-Id）命中的 */
  matched_by?: 'request_id' | 'client_request_id'
  /** 命中记录的平台请求 ID（按追踪号命中时与 request_id 不同，打开详情用它） */
  platform_request_id?: string
  client_request_id?: string | null
  tag?: string | null
  /** 同一追踪号的记录条数（按追踪号命中时给） */
  client_match_count?: number
}
export const lookupRequest = (requestId: string, opts?: RequestOptions) =>
  http.get<RequestLookup>('/console/buy/lookup', { ...opts, query: { request_id: requestId } })

export interface RejectionItem {
  request_id: string
  request_time: ISOTime
  api_key_id: ID
  api_key_name: string | null
  call_type: 'chat' | 'messages' | 'responses' | 'embeddings' | 'rerank'
  status_code: number
  error_code: string
  message: string
  fix: string
  help: string
  repeat_count: number
}
export const listRejections = (q: PageQuery & { api_key_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<RejectionItem>>('/console/buy/rejections', { ...opts, query: { ...q } })
