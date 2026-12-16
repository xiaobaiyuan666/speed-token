/**
 * 争议裁决（运营裁决、超管处理复核申请、财务只读）。
 * 字段以后端 server/internal/dispute（dispute.go DTO、module.go decideBody / appealDecideBody）为准。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'
import type { DisputeEvent, DisputeMaterial } from '@/utils/dispute-timeline'

export type AdminDisputeStatus = 'open' | 'seller_reply' | 'arbitrating' | 'rejected' | 'partial_refund' | 'full_refund' | 'withdrawn'
export type DisputeReasonCode = 'overcharge' | 'abnormal' | 'quality' | 'adulterated'
/** 证据项（dispute.EvidenceRefs）：至少勾选一项才能退款，没有证据项时只能驳回 */
export type EvidenceRef = 'metering_diff' | 'status_latency' | 'verification_report' | 'seller_material' | 'buyer_material'

export interface DisputeItem {
  request_id: string
  entry_id?: ID
  listing_id: ID | null
  listing_short_code?: string | null
  model_code: string
  amount_micros: Micro
  refunded_micros: Micro
  request_time: ISOTime
  ended_at: ISOTime | null
  active: boolean
}

export interface DisputeAppeal {
  reason: string
  at: ISOTime
}

/** 平台留存的元数据证据（不含正文） */
export interface PlatformEvidenceItem {
  request_id: string
  in_tokens?: number
  out_tokens?: number
  cache_read_tokens?: number
  cache_write_tokens?: number
  upstream_in_tokens?: number | null
  upstream_out_tokens?: number | null
  meter_in?: number | null
  meter_out?: number | null
  meter_state?: string
  usage_source?: string
  status_code?: number | null
  duration_ms?: number | null
  ttft_ms?: number | null
  is_stream?: boolean
  client_disconnected?: boolean
  buyer_cost_micros?: Micro
}

export interface AdminDispute {
  id: ID
  dispute_no: string
  buyer_id?: ID
  seller_id: ID
  /** 管理端：双方企业名称 / 脱敏姓名 / 展示名 / 脱敏手机号 */
  buyer_name?: string | null
  seller_admin_name?: string | null
  /** 卖家对买家的展示名 */
  seller_name?: string | null
  reason: DisputeReasonCode
  buyer_statement: string | null
  buyer_evidence_keys: string[] | null
  seller_reply: string | null
  seller_evidence_keys: string[] | null
  seller_reply_deadline: ISOTime | null
  platform_evidence: { items?: PlatformEvidenceItem[]; collected_at?: ISOTime } | null
  status: AdminDisputeStatus
  decision_basis: string | null
  evidence_refs: EvidenceRef[] | null
  refund_amount_micros: Micro | null
  arbiter_id?: ID | null
  /** 裁决人后台账号显示名 */
  arbiter_name?: string | null
  decided_at: ISOTime | null
  buyer_appeal: DisputeAppeal | null
  seller_appeal: DisputeAppeal | null
  appeal_decision: string | null
  appeal_decided_at: ISOTime | null
  appeal_deadline: ISOTime | null
  can_appeal: boolean
  amount_micros: Micro
  items: DisputeItem[] | null
  /** 待裁决超期（只标红，不自动判） */
  escalated_at: ISOTime | null
  decision_reminder_at?: ISOTime
  withdrawn_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
  /** 系统自动结案的规则（dispute.auto_refund / dispute.auto_reject）；人工或卖家同意为 null */
  auto_rule?: string | null
  auto_decided?: boolean
  /** 系统初筛判断（只给管理端） */
  auto_triage?: DisputeTriage | null
  /** 卖家同意退款 */
  seller_offer?: DisputeOffer | null
  resubmit_of?: ID | null
  seller_compensation_micros?: Micro | null
  /** 裁决证据卡（只在单条详情里） */
  evidence_card?: DisputeEvidenceCard | null
  /** 双方材料（文件名、大小、预览地址；双方互相可见，下载按争议当事人鉴权） */
  buyer_materials?: DisputeMaterial[]
  seller_materials?: DisputeMaterial[]
  /** 时间线事件（dispute_events，按时间先后；只给管理端的不出现在双方视图） */
  events?: DisputeEvent[]
}

export type DisputeSuggest = 'full_refund' | 'partial_refund' | 'reject' | 'forward' | 'review'

export interface DisputeTriageItem {
  request_id: string
  listing_id: ID | null
  amount_micros: Micro
  count_method: 'tokenizer' | 'ratio' | 'unknown'
  /** 响应、流式中断、断开、输出拦截、重复扣费和计量偏差等核对项 */
  anomalies: string[]
  proven: boolean
  detail: string
}

export interface DisputeTriage {
  rule: string
  version: number
  at: ISOTime
  items: DisputeTriageItem[]
  all_proven: boolean
  proven_amount_micros: Micro
  normal: boolean
  has_material: boolean
  suggest: DisputeSuggest
  suggest_amount_micros: Micro
  suggest_refs: EvidenceRef[]
  suggest_basis: string
  /** 系统做了什么：auto_refund / auto_reject / forward / manual */
  action: string
  manual_reasons: string[]
}

export interface DisputeOffer {
  kind: 'full' | 'partial'
  amount_micros: Micro
  at: ISOTime
  buyer_deadline?: ISOTime
  buyer_response?: 'accept' | 'contest' | 'deemed'
  responded_at?: ISOTime
  manual_reason?: string
}

export interface DisputeEvidenceCard {
  items: (DisputeTriageItem & { billed_in_tokens: number; billed_out_tokens: number; upstream_in_tokens: number | null; upstream_out_tokens: number | null; meter_in: number | null; meter_out: number | null; status_code: number | null; duration_ms: number | null })[]
  patrol: { report_id: ID; listing_id: ID; trigger: string; scope: number; verdict: string | null; finished_at: ISOTime | null }[]
  retests: { report_id: ID; listing_id: ID; trigger: string; scope: number; verdict: string | null; finished_at: ISOTime | null }[]
  success: { listing_id: ID; requests: number; success_rate_ppm: number | null }[]
  seller_no_reply: boolean
  suggest: DisputeSuggest
  suggest_amount_micros: Micro
  suggest_refs: EvidenceRef[]
  suggest_basis: string
}

export interface AdminDisputeQuery extends PageQuery {
  status?: AdminDisputeStatus
  reason?: DisputeReasonCode
  buyer_id?: ID
  seller_id?: ID
  /** 买家或卖家任一方是该用户 */
  user_id?: ID
  /** true：升级过的（含已结案）；active：升级过且还没结案（超管待办落点） */
  escalated?: 'true' | 'active'
  appeal_pending?: 'true'
  queue?: 'decide' | 'confirm'
}

/**
 * 裁决：OPEN 时 forward（通知卖家回应）/ reject / full_refund；ARBITRATING 时 reject / partial_refund / full_refund。
 * 退款必须勾选至少一项证据；部分退款金额须小于可退金额。
 */
export interface DecideDisputeReq {
  decision: 'forward' | 'reject' | 'partial_refund' | 'full_refund'
  basis: string
  evidence_refs: EvidenceRef[]
  refund_amount_micros?: Micro
}

export interface AppealDecideReq {
  conclusion: string
  /** compensate_seller：系统自动退款经卖家申请复核认定不该退，平台赔付卖家，不向买家追扣 */
  decision: 'maintain' | 'partial_refund' | 'full_refund' | 'compensate_seller'
  /** partial_refund：本次追加退款 */
  refund_amount_micros?: Micro
  evidence_refs?: EvidenceRef[]
}

export const listAdminDisputes = (q?: AdminDisputeQuery, opts?: RequestOptions) =>
  http.get<Page<AdminDispute>>('/admin/disputes', { ...opts, query: { ...q } })
export const getAdminDispute = (id: ID, opts?: RequestOptions) => http.get<AdminDispute>(p`/admin/disputes/${id}`, opts)
export const decideDispute = (id: ID, body: DecideDisputeReq, opts?: RequestOptions) =>
  http.post<AdminDispute>(p`/admin/disputes/${id}/decide`, body, opts)
/** 超管复核：每笔争议只复核一次 */
export const appealDecideDispute = (id: ID, body: AppealDecideReq, opts?: RequestOptions) =>
  http.post<AdminDispute>(p`/admin/disputes/${id}/appeal-decide`, body, opts)
