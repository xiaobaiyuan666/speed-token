/**
 * 自动处理（规则一律内置、没有开关）：系统内置规则与熔断概况、用户的人工复核申请、自动处理记录。
 * 字段以后端 server/internal/automation/module.go 为准。运营、财务、超管可用。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'

export type AutoOutcome = 'done' | 'repeat' | 'tripped'

export interface AutoAction {
  id: ID
  rule: string
  rule_label: string
  rule_version: number
  object_type: string
  object_id: string
  user_id: ID | null
  user_name: string | null
  /** done 系统已办；repeat 反复出现转人工；tripped 单日熔断转人工 */
  outcome: AutoOutcome
  amount_micros: Micro
  fund: boolean
  basis: Record<string, unknown>
  created_at: ISOTime
}

/** 一条系统内置规则（没有开关，只读） */
export interface AutoRuleSummary {
  name: string
  label: string
  /** 做了什么 */
  desc: string
  version: number
  fund: boolean
  /** 不利结论，用户可申请人工复核 */
  adverse: boolean
  breaker?: string
  done_today: number
  done_7d: number
  /** 近 7 天因反复出现或超出单日限额转人工 */
  manual_7d: number
  last_at: ISOTime | null
}

export interface BreakerState {
  group: string
  label: string
  cap_micros: Micro
  used_micros: Micro
  tripped: boolean
}

export interface AutomationSummary {
  rules: AutoRuleSummary[]
  breakers: BreakerState[]
  pending_reviews: number
  repeat_window_days: number
  repeat_max: number
}

export interface AutoReview {
  id: ID
  request_no: string
  user_id?: ID
  user_name?: string | null
  rule: string
  rule_label: string
  object_type: string
  object_id: string
  reason: string
  /** pending 待复核；upheld 维持系统结论；overturned 改判 */
  status: 'pending' | 'upheld' | 'overturned'
  conclusion: string | null
  handler_name?: string | null
  handled_at: ISOTime | null
  created_at: ISOTime
  auto_action_id?: ID
  auto_basis?: Record<string, unknown> | null
}

export interface AutoActionQuery extends PageQuery {
  rule?: string
  object_type?: string
  object_id?: string
  outcome?: AutoOutcome
}

export const getAutomationSummary = (opts?: RequestOptions) => http.get<AutomationSummary>('/admin/automation/summary', opts)
export const listAutoActions = (q?: AutoActionQuery, opts?: RequestOptions) =>
  http.get<Page<AutoAction>>('/admin/auto-actions', { ...opts, query: { ...q } })
export const listAutoReviews = (q?: PageQuery & { status?: 'pending' | 'upheld' | 'overturned' | 'all' }, opts?: RequestOptions) =>
  http.get<Page<AutoReview>>('/admin/auto-reviews', { ...opts, query: { ...q } })
/** 人工复核结论覆盖系统结论（用户能看到结论原文） */
export const decideAutoReview = (id: ID, body: { decision: 'uphold' | 'overturn'; conclusion: string }, opts?: RequestOptions) =>
  http.post<AutoReview>(p`/admin/auto-reviews/${id}/decide`, body, opts)
