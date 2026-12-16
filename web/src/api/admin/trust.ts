/**
 * 申诉处理、卖家等级。字段以后端 server/internal/market（trust_appeal.go、grade_admin.go、grade_override.go）为准。
 * 运营、超管可用；人工调整的审批、驳回只限超管。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Page, PageQuery } from '../types'
import type {
  AppealDecision,
  AppealStatus,
  AppealTarget,
  GradeRules,
  OverrideBrief,
  SellerGrade,
  SellerGradeCode,
  TrustAppeal,
  TrustCheckRecord,
  TrustReport,
} from '../trust'

/* ---------------- 申诉 ---------------- */

export interface AdminAppealQuery extends PageQuery {
  /** 逗号分隔；另有 pending（未结三态）、closed（已出结论） */
  status?: AppealStatus | 'pending' | 'closed' | string
  target?: AppealTarget
  seller_id?: ID
  short_code?: string
  overdue?: 'true'
}

export interface AppealDay {
  day: string
  requests: number
  success: number
  err_429: number
  success_rate_ppm: number | null
  meter_judged: number
  meter_consistent: number
  checks: number
  checks_passed: number
}

export interface AppealCheck extends TrustCheckRecord {
  report_id: ID
  short_code: string
}

export interface AdminAppealDetail {
  appeal: TrustAppeal
  report: TrustReport | null
  grade: SellerGrade | null
  daily: AppealDay[]
  checks: AppealCheck[]
  others: TrustAppeal[]
  target_labels: Record<string, string>
}

/** 出结论（一次生效，原「初审 → 复核」合成一步） */
export interface ConcludeAppealReq {
  decision: AppealDecision
  reason: string
  public_note?: string
  exclude_from?: ISOTime
  exclude_to?: ISOTime
  exclude_criteria?: string[]
  recompute: boolean
  /** 内部备注（选填，卖家不可见） */
  note?: string
}

export const listAdminAppeals = (q?: AdminAppealQuery, opts?: RequestOptions) =>
  http.get<Page<TrustAppeal>>('/admin/trust-appeals', { ...opts, query: { ...q } })
export const getAdminAppeal = (id: ID, opts?: RequestOptions) => http.get<AdminAppealDetail>(p`/admin/trust-appeals/${id}`, opts)
export const concludeAppeal = (id: ID, body: ConcludeAppealReq, opts?: RequestOptions) =>
  http.post<TrustAppeal>(p`/admin/trust-appeals/${id}/conclude`, body, opts)

/* ---------------- 等级 ---------------- */

export interface AdminGradeQuery extends PageQuery {
  grade?: SellerGradeCode
  formula_grade?: SellerGradeCode
  is_new?: 'true' | 'false'
  manual?: 'true'
  pending?: 'true'
  keyword?: string
}

export interface AdminGradeRow {
  seller_id: ID
  display_name: string
  grade: SellerGradeCode
  formula_grade: SellerGradeCode
  prev_grade: SellerGradeCode | null
  is_new: boolean
  grade_day: string
  computed_at: ISOTime
  changed_at: ISOTime
  override: OverrideBrief | null
  pending_override: boolean
  detail: SellerGrade
}

export interface GradeRun {
  grade_day: string
  sellers: number
  changed: number
  finished_at: ISOTime
}

export interface GradeSummary {
  last_run: GradeRun | null
  counts: Record<SellerGradeCode, number>
  manual_active: number
  pending_approval: number
}

export interface AdminGradeDay {
  day: string
  grade: SellerGradeCode
  formula_grade: SellerGradeCode
  is_new: boolean
  manual: boolean
  values: Record<string, number | null>
  hits: string[]
  suspend_reason?: string
}

export interface GradeChange {
  day: string
  from: SellerGradeCode
  to: SellerGradeCode
  manual: boolean
  reasons: string[]
}

export interface BuyerShare {
  /** 合并成关联组时是组里请求最多的那个账号 */
  buyer_id: ID
  /** 同一关联账户组的多个账号合并成一行 */
  group_id?: ID | null
  /** 合并的账号数（不在组里为 1） */
  members?: number
  requests: number
  success: number
  share_ppm: number
  dominant: boolean
}

export interface BuyerSpread {
  window_days: number
  buyer_share_ppm: number
  total_requests: number
  buyers: number
  top: BuyerShare[]
  /** 与卖家同一关联组的买家（视同自买）的有效请求，不计入分散度 */
  self_group_requests?: number
}

export type OverrideStatus = 'pending' | 'active' | 'rejected' | 'ended' | 'void'

export interface GradeOverride {
  id: ID
  override_no: string
  seller_id: ID
  seller_name: string
  from_grade: SellerGradeCode
  target_grade: SellerGradeCode
  days: number
  reason: string
  status: OverrideStatus
  requested_by: ID
  requested_by_name: string
  approver_id: ID | null
  approver_name: string | null
  approve_note: string | null
  approved_at: ISOTime | null
  expires_at: ISOTime | null
  ended_at: ISOTime | null
  end_reason: 'expired' | 'revoked' | 'hard_rule' | 'canceled' | 'lapsed' | null
  end_note: string | null
  ended_by_name: string | null
  created_at: ISOTime
}

export interface GradeDisputeCase {
  id: ID
  dispute_no: string
  status: 'rejected' | 'partial_refund' | 'full_refund'
  decided_at: ISOTime
  excluded_by?: 'listing' | 'period'
}

/** 仅实时评定提供，含因申诉被剔除的结案。以实时评定对应指标的 sample_n 为实际分母。 */
export interface GradeDisputes extends Page<GradeDisputeCase> {
  from: ISOTime
  to: ISOTime
}

export interface AdminGradeDetail {
  seller_id: ID
  storefront?: {
    seller_ref: string
    visible: boolean
    picks: { short_code: string; model_code: string; active: boolean }[]
  }
  display_name: string
  official: SellerGrade | null
  live: SellerGrade | null
  live_disputes?: GradeDisputes
  rules: GradeRules
  history: AdminGradeDay[]
  changes: GradeChange[]
  buyers: BuyerSpread
  overrides: GradeOverride[]
  appeals: TrustAppeal[]
  last_run: GradeRun | null
}

export const listAdminGrades = (q?: AdminGradeQuery, opts?: RequestOptions) =>
  http.get<Page<AdminGradeRow>>('/admin/seller-grades', { ...opts, query: { ...q } })
export const getGradeSummary = (opts?: RequestOptions) => http.get<GradeSummary>('/admin/seller-grades/summary', opts)
export const getAdminGrade = (sellerId: ID, opts?: RequestOptions) => http.get<AdminGradeDetail>(p`/admin/seller-grades/${sellerId}`, opts)
export const recomputeAllGrades = (opts?: RequestOptions) =>
  http.post<{ sellers: number; changed: number; grade_day: string }>('/admin/seller-grades/recompute', {}, opts)
export const recomputeSellerGrade = (sellerId: ID, opts?: RequestOptions) =>
  http.post<{ grade: SellerGrade; changed: boolean }>(p`/admin/seller-grades/${sellerId}/recompute`, {}, opts)
export const requestGradeOverride = (sellerId: ID, body: { target_grade: SellerGradeCode; days: number; reason: string }, opts?: RequestOptions) =>
  http.post<GradeOverride>(p`/admin/seller-grades/${sellerId}/overrides`, body, opts)
export const listGradeOverrides = (q?: { status?: OverrideStatus; seller_id?: ID }, opts?: RequestOptions) =>
  http.get<{ items: GradeOverride[]; total: number }>('/admin/grade-overrides', { ...opts, query: { ...q } })
export const overrideAction = (id: ID, action: 'approve' | 'reject' | 'cancel' | 'revoke', note = '', opts?: RequestOptions) =>
  http.post<GradeOverride>(p`/admin/grade-overrides/${id}/${action}`, { note }, opts)
