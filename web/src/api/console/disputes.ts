/**
 * 争议记录「我发起的」/api/console/buy/disputes*，「我收到的」/api/console/sell/disputes*。
 * 用量明细「发起争议」也调用 createDispute。
 * 字段以后端 server/internal/dispute/dispute.go 的 DTO 为准；状态码是小写（open、seller_reply…），
 * 用 StatusTag kind="dispute" 时转大写（disputeTagValue）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'
import type { DisputeEvent, DisputeMaterial } from '@/utils/dispute-timeline'

/** 争议原因：多扣费、响应异常、质量不符、模型一致性存疑（规则名「疑似掺假」） */
export type DisputeReason = 'overcharge' | 'abnormal' | 'quality' | 'adulterated'

export const DISPUTE_REASON_LABEL: Record<DisputeReason, string> = {
  overcharge: '多扣费',
  abnormal: '响应异常',
  quality: '质量不符',
  adulterated: '模型一致性存疑',
}

export type DisputeStatusCode =
  | 'open'
  | 'seller_reply'
  | 'arbitrating'
  | 'rejected'
  | 'partial_refund'
  | 'full_refund'
  | 'withdrawn'

/** StatusTag（utils/status.ts DISPUTE_STATUS）用大写码 */
export const disputeTagValue = (s: string | null | undefined) => (s ? s.toUpperCase() : s)

/** 裁决可勾选的证据项 */
export const EVIDENCE_REF_LABEL: Record<string, string> = {
  metering_diff: '计量差异记录',
  status_latency: '状态码与耗时异常',
  verification_report: '验真与抽检报告',
  seller_material: '卖家材料',
  buyer_material: '买家材料',
}

/** 仅收到争议的卖家在详情里可见。单价为微元 / 百万 Token。 */
export interface SellerTrade {
  usage_record_id: ID
  in_tokens: number
  out_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  price_in: Micro | null
  price_out: Micro | null
  price_cache_read: Micro | null
  price_cache_write: Micro | null
  platform_fee_micros: Micro
  seller_income_micros: Micro
  reversals_micros: Micro
  hold_flags: string[]
  status: 'booked' | 'reconciled' | 'released' | 'reversed'
  statement_no: string | null
  release_at: ISOTime | null
  released_at: ISOTime | null
}

export interface DisputeItem {
  seller_trade?: SellerTrade
  request_id: string
  listing_id: ID | null
  /** 挂牌短码 */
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

/** 买家发起后补充的一次材料（POST /buy/disputes/{id}/evidence），evidence_keys 是这次新增的文件 */
export interface DisputeSupplement {
  at: ISOTime
  note: string
  evidence_keys: string[]
}

export interface Dispute {
  id: ID
  dispute_no: string
  /** 卖家视角不返回 */
  buyer_id?: ID
  seller_id: ID
  /** 卖家展示名（买家视角；卖家本人查看为 null）。 */
  seller_name?: string | null
  reason: DisputeReason
  buyer_statement: string | null
  /** 文件对象键（POST /api/console/files 返回的 key） */
  buyer_evidence_keys: string[]
  /** 买家补充材料记录（按时间先后，旧数据为 []） */
  buyer_supplements?: DisputeSupplement[]
  seller_reply: string | null
  seller_evidence_keys: string[]
  seller_reply_deadline: ISOTime | null
  /** 平台采集的元数据证据：{ items: [...], collected_at, seller_no_reply?, verification_reports? } */
  platform_evidence: Record<string, unknown>
  status: DisputeStatusCode
  decision_basis: string | null
  evidence_refs: string[]
  refund_amount_micros: Micro | null
  decided_at: ISOTime | null
  buyer_appeal: DisputeAppeal | null
  seller_appeal: DisputeAppeal | null
  appeal_decision: string | null
  appeal_decided_at: ISOTime | null
  appeal_deadline: ISOTime | null
  can_appeal: boolean
  amount_micros: Micro
  items: DisputeItem[]
  escalated_at: ISOTime | null
  withdrawn_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
  /** 系统自动结案的规则（dispute.auto_refund 自动退款 / dispute.auto_reject 自动驳回） */
  auto_rule?: string | null
  auto_decided?: boolean
  /** 卖家同意退款 */
  seller_offer?: {
    kind: 'full' | 'partial'
    amount_micros: Micro
    at: ISOTime
    buyer_deadline?: ISOTime
    buyer_response?: 'accept' | 'contest' | 'deemed'
    responded_at?: ISOTime
    manual_reason?: string
  } | null
  /** 被系统自动驳回后补证据重提的原争议 */
  resubmit_of?: ID | null
  /** 买家：被系统自动驳回、期限内可补证据重提一次 */
  can_resubmit?: boolean
  resubmit_deadline?: ISOTime | null
  /** 自动退款经复核认定不该退时平台赔付卖家的金额 */
  seller_compensation_micros?: Micro | null
  /** 双方材料（文件名、大小、预览地址；双方互相可见，下载按争议当事人鉴权） */
  buyer_materials?: DisputeMaterial[]
  seller_materials?: DisputeMaterial[]
  /** 时间线事件（dispute_events，按时间先后；只给管理端的不出现在双方视图） */
  events?: DisputeEvent[]
}

/** 列表与详情同一形状 */
export type DisputeDetail = Dispute

export interface CreateDisputeReq {
  /** 一笔可含多个请求 ID（1–50），必须属于同一卖家 */
  request_ids: string[]
  reason: DisputeReason
  statement: string
  /** /api/console/files（purpose=evidence）返回的 key */
  evidence_keys?: string[]
  /** 被系统自动驳回后补证据重提（填原争议 ID，不受原 7 天发起窗口限制，每笔一次） */
  resubmit_of?: ID
}

export interface DisputeQuery extends PageQuery {
  status?: DisputeStatusCode
  reason?: DisputeReason
  queue?: 'reply' | 'confirm'
}

// 我发起的
export const listMyDisputes = (q?: DisputeQuery, opts?: RequestOptions) =>
  http.get<Page<Dispute>>('/console/buy/disputes', { ...opts, query: { ...q } })
export const createDispute = (body: CreateDisputeReq, opts?: RequestOptions) =>
  http.post<Dispute>('/console/buy/disputes', body, { idempotencyKey: true, ...opts })
export const getMyDispute = (id: ID, opts?: RequestOptions) => http.get<Dispute>(p`/console/buy/disputes/${id}`, opts)
export const withdrawDispute = (id: ID, opts?: RequestOptions) => http.post<Dispute>(p`/console/buy/disputes/${id}/withdraw`, undefined, opts)
export const appealMyDispute = (id: ID, reason: string, opts?: RequestOptions) =>
  http.post<Dispute>(p`/console/buy/disputes/${id}/appeal`, { reason }, opts)
/** 裁决前补充说明或材料（说明与文件至少一项；文件并入 buyer_evidence_keys，状态不变） */
export const addDisputeEvidence = (id: ID, body: { note?: string; evidence_keys?: string[] }, opts?: RequestOptions) =>
  http.post<Dispute>(p`/console/buy/disputes/${id}/evidence`, body, opts)

// 我收到的（回应、复核需已开通卖出）
export const listReceivedDisputes = (q?: DisputeQuery, opts?: RequestOptions) =>
  http.get<Page<Dispute>>('/console/sell/disputes', { ...opts, query: { ...q } })
export const getReceivedDispute = (id: ID, opts?: RequestOptions) => http.get<Dispute>(p`/console/sell/disputes/${id}`, opts)
/** decision 取 contest（不同意，默认）/ agree_full（同意全额退款）/ agree_partial（同意部分退款，填金额） */
export const replyDispute = (
  id: ID,
  body: { reply: string; evidence_keys?: string[]; decision?: 'contest' | 'agree_full' | 'agree_partial'; refund_amount_micros?: Micro },
  opts?: RequestOptions,
) =>
  http.post<Dispute>(p`/console/sell/disputes/${id}/reply`, body, opts)
export const appealReceivedDispute = (id: ID, reason: string, opts?: RequestOptions) =>
  http.post<Dispute>(p`/console/sell/disputes/${id}/appeal`, { reason }, opts)
/** 买家对卖家部分退款表态（接受并结案 / 不接受，请平台裁决） */
export const respondDisputeOffer = (id: ID, accept: boolean, opts?: RequestOptions) =>
  http.post<Dispute>(p`/console/buy/disputes/${id}/offer`, { accept }, opts)
