/**
 * 认定程序管理端：运营立案、整理证据包、披露、撤销、登记复测、出结论；超管复核。
 * 字段以后端 server/internal/settlement/cases.go（CaseDTO、CaseListItem）与 cases_http.go（各 body）为准。
 * 证据附件先走 POST /api/admin/files（purpose=case_evidence，运营、超管），把返回的 key 放进 file_keys。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'

export type CaseStatus = 'draft' | 'disclosed' | 'appealed' | 'concluded' | 'closed' | 'cancelled'
export type CaseKind = 'adulteration' | 'metering' | 'duplicate_id' | 'tampering' | 'address' | 'source_breach' | 'other'
export type CaseResult = 'upheld' | 'dismissed'
export type RetestResult = 'confirmed' | 'not_confirmed' | 'inconclusive'

/** 证据包里的一条样本：四个文字项必填（各 1–4000 字），最多 200 条 */
export interface CaseSample {
  request_id?: string
  at?: ISOTime
  request_summary: string
  response_summary: string
  baseline: string
  diff: string
}

export interface CaseFile {
  key: string
  id: ID
  name: string
  size: number
  content_type: string
  /** 管理端 /api/admin/files/fil_…；卖家端证据与复测附件 /api/console/sell/cases/{cas}/files/{fil}，本人申诉附件 /api/console/files/fil_… */
  preview_url: string
}

export interface CaseEvidence {
  samples: CaseSample[]
  baseline_version: string
  note: string
  files: CaseFile[]
}

export interface CaseListing {
  id: ID
  short_code: string
  name: string
  model_code: string
  status: string
}

export interface CaseAppeal {
  text: string
  files: CaseFile[]
  request_retest: boolean
  appealed_at: ISOTime
}

export interface CaseRetest {
  result: RetestResult
  note: string
  files: CaseFile[]
  performed_at: ISOTime | null
  registered_by?: ID
  registered_by_name?: string | null
  registered_at: ISOTime
}

export interface CaseConclusion {
  result: CaseResult
  basis: string
  /** 成立时的冲正时段；不成立为 null */
  period_from: ISOTime | null
  period_to: ISOTime | null
  concluded_by?: ID
  concluded_by_name?: string | null
  concluded_at: ISOTime
}

export interface CaseOutcome {
  reversed_entries: number
  reversed_gross_micros: Micro
  reversed_income_micros: Micro
  refunded_micros: Micro
  debt_added_micros: Micro
  released_holds: number
}

export interface CaseEntryStats {
  count: number
  gross_micros: Micro
  held_count: number
  held_gross_micros: Micro
}

export interface CaseReview {
  decision: 'approve' | 'return'
  note: string | null
  reviewer_id: ID
  reviewer_name?: string | null
  created_at: ISOTime
  conclusion: { result: CaseResult; basis: string; period_from: ISOTime | null; period_to: ISOTime | null; concluded_by: ID | null } | null
}

export interface CaseCan {
  edit_evidence: boolean
  disclose: boolean
  cancel: boolean
  retest: boolean
  conclude: boolean
  /** 已排除出结论的人 */
  review: boolean
}

export interface CaseDTO {
  id: ID
  status: CaseStatus
  kind: CaseKind
  kind_label: string
  listing: CaseListing
  seller_id: ID
  /** 管理端 */
  seller_name?: string
  period_from: ISOTime
  period_to: ISOTime
  summary: string
  evidence: CaseEvidence | null
  /** 管理端 */
  opened_by?: ID
  opened_at: ISOTime
  disclosed_at: ISOTime | null
  appeal_deadline: ISOTime | null
  /** 现在还能提交 / 修改申诉 */
  appeal_open: boolean
  appeal: CaseAppeal | null
  retest: CaseRetest | null
  /** 卖家要求复测、还没登记结果 */
  retest_pending: boolean
  /** 卖家端只在结案后有 */
  conclusion: CaseConclusion | null
  reviewed_at?: ISOTime | null
  closed_at: ISOTime | null
  outcome: CaseOutcome | null
  entries: CaseEntryStats
  /** 管理端：结论时段内的明细（成立时冲正的范围） */
  concluded_entries?: CaseEntryStats
  /** 管理端：立案时该挂牌的暂停快照 */
  pause_ref?: { pause_reason?: string; paused_at?: ISOTime; pause_note?: string | null; seller_note?: string | null } | null
  reviews?: CaseReview[]
  cancel?: { reason: string; by: ID; by_name?: string | null; at: ISOTime }
  can?: CaseCan
  /** 管理端：已披露 / 已申诉但现在不能出结论的原因 */
  conclude_blocker?: string
}

export interface CaseListItem {
  id: ID
  status: CaseStatus
  kind: CaseKind
  kind_label: string
  listing: CaseListing
  seller_id: ID
  seller_name?: string
  period_from: ISOTime
  period_to: ISOTime
  summary: string
  opened_at: ISOTime
  disclosed_at: ISOTime | null
  appeal_deadline: ISOTime | null
  appeal_open: boolean
  appealed: boolean
  request_retest: boolean
  retest_done: boolean
  /** 卖家端只在结案后有 */
  result: CaseResult | null
  concluded_by?: ID
  concluded_by_name?: string | null
  closed_at: ISOTime | null
}

export interface AdminCaseQuery extends PageQuery {
  status?: CaseStatus
  /** conclude：已申诉，或已披露且申诉已截止；review：待超管复核 */
  queue?: 'conclude' | 'review'
  listing_id?: ID
  seller_id?: ID
  active?: 1
}

export interface EvidenceInput {
  samples: CaseSample[]
  baseline_version: string
  note: string
  file_keys: string[]
}

export interface OpenCaseReq {
  listing_id: ID
  kind: CaseKind
  period_from: ISOTime
  period_to: ISOTime
  /** 5–2000 字 */
  summary: string
  evidence?: EvidenceInput
}

export interface RetestReq {
  result: RetestResult
  /** 5–5000 字 */
  note: string
  file_keys?: string[]
  performed_at?: ISOTime
}

export interface ConcludeReq {
  result: CaseResult
  /** 10–5000 字 */
  basis: string
  /** 只在成立时有意义，只能收窄 */
  period_from?: ISOTime
  period_to?: ISOTime
}

export interface ReviewCaseReq {
  decision: 'approve' | 'return'
  /** 退回必填（≥2 字） */
  note?: string
}

export const listAdminCases = (q?: AdminCaseQuery, opts?: RequestOptions) => http.get<Page<CaseListItem>>('/admin/cases', { ...opts, query: { ...q } })
export const getAdminCase = (id: ID, opts?: RequestOptions) => http.get<CaseDTO>(p`/admin/cases/${id}`, opts)
export const openCase = (body: OpenCaseReq, opts?: RequestOptions) => http.post<CaseDTO>('/admin/cases', body, opts)
/** 草稿期整包替换证据包 */
export const updateCaseEvidence = (id: ID, body: EvidenceInput & { summary?: string }, opts?: RequestOptions) =>
  http.put<CaseDTO>(p`/admin/cases/${id}/evidence`, body, opts)
export const discloseCase = (id: ID, opts?: RequestOptions) => http.post<CaseDTO>(p`/admin/cases/${id}/disclose`, undefined, opts)
export const cancelCase = (id: ID, body: { reason: string }, opts?: RequestOptions) => http.post<CaseDTO>(p`/admin/cases/${id}/cancel`, body, opts)
export const retestCase = (id: ID, body: RetestReq, opts?: RequestOptions) => http.post<CaseDTO>(p`/admin/cases/${id}/retest`, body, opts)
export const concludeCase = (id: ID, body: ConcludeReq, opts?: RequestOptions) => http.post<CaseDTO>(p`/admin/cases/${id}/conclude`, body, opts)
/** 超管复核：复核人不能是出结论的人（403） */
export const reviewCase = (id: ID, body: ReviewCaseReq, opts?: RequestOptions) => http.post<CaseDTO>(p`/admin/cases/${id}/review`, body, opts)
