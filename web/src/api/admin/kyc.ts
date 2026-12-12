/**
 * 实名审核。
 * 字段以后端为准：server/internal/kyc/admin.go（adminItemDTO、adminDetailDTO）、related.go（RelatedHit、ReferenceSignal）。
 * 状态英文小写码：pending / need_more / approved / rejected / expired；类型 individual / enterprise。
 * 审核意见三个动作都必填（≤500 字）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'
import type { Conforms, ConformsUnion, Expect } from '../conform'
import type * as E from '../generated/enums'
import type * as G from '../generated/kyc'

export type KycStatusCode = 'pending' | 'need_more' | 'approved' | 'rejected' | 'expired'
export type KycKind = 'individual' | 'enterprise'
/** 抽查结论：ok 无问题 / revoked 已撤销实名 / nothing_to_revoke 有问题，但这条早已失效、也没有凭它生效的实名 */
/** 事后抽查结论（取消抽查，只读历史；cancelled 为取消时尚未处理） */
export type KycAuditResult = 'ok' | 'revoked' | 'nothing_to_revoke' | 'cancelled'

export interface KycMaterial {
  key: string
  name: string
  content_type: string
  /** /api/admin/files/{id}，经鉴权下载，查看写审计 */
  preview_url: string | null
}

export interface RelatedHit {
  /** identity / legal_person / payout_account / pay_account */
  kind: string
  user_id: ID
  user_kyc_type: 'none' | 'individual' | 'enterprise'
  has_listed: boolean
  detail: string
  other_kyc_status: KycStatusCode | null
}

export interface AdminKycItem {
  /** 申请单号 */
  id: ID
  user: { id: ID; phone_masked: string; registered_at: ISOTime }
  user_id: ID
  kind: KycKind
  /** 列表里个人姓名脱敏（张*），详情给全名 */
  real_name: string
  id_no_masked: string
  valid_until: string | null
  legal_person_name: string | null
  operator_name: string | null
  operator_phone: string | null
  operator_email: string | null
  status: KycStatusCode
  provider: string | null
  provider_result: 'not_called' | 'passed' | 'failed'
  /** 转人工原因：enterprise（企业一律人工）、provider_failed、related_hit、provider_error… */
  manual_reason: string | null
  auto_approved: boolean
  expire_reason: string | null
  materials: KycMaterial[]
  related_hits: RelatedHit[]
  supplement_note: string | null
  submitted_at: ISOTime
  supplemented_at: ISOTime | null
  /** 待审核的已等待秒数（从提交或补交起算） */
  waiting_seconds: number
  /** 待审核超过 24 小时 */
  overdue: boolean
  decided_at: ISOTime | null
  opinion: string | null
  reviewer_id: ID | null
  /** 自动核验详情：逐项比对、经办人是否法定代表人本人、转人工原因；没调过渠道的老记录为 null */
  verify_detail: KycVerifyDetail | null
  /** 事后抽查：没被抽中为 null */
  audit: { reason: 'auto' | 'operator_not_legal'; due_at: ISOTime; result: KycAuditResult | null; handled_at: ISOTime | null } | null
}

/** 一项比对（Submitted / Registered 只有脱敏值或公开信息） */
export interface KycCheck {
  item: string
  label: string
  match: boolean
  submitted?: string
  registered?: string
}

export interface KycVerifyDetail {
  provider: string
  /** 开关打开、真的调了核验渠道 */
  called: boolean
  /** 服务不可用（未接入、超时、出错） */
  unavailable: boolean
  error?: string
  outcome: 'not_called' | 'passed' | 'failed'
  checks: KycCheck[]
  note?: string
  /** 企业：经办人是否法定代表人本人 */
  operator?: { match: boolean; items: KycCheck[] }
  related_hits: number
  route: 'auto' | 'manual'
  reason?: string
  rule: string
  version: number
  at: ISOTime
}

export interface AdminKycDetail extends AdminKycItem {
  user_summary: {
    registered_days: number
    total_consumed_micros: Micro
    /** 卖出资格状态码（enum.SellerStatus） */
    sell_status: E.SellerStatus
    can_sell: boolean
    listed_count: number
    agreement_signed: boolean
  }
  /** 设备、IP 只供参考：与多少个其他账号共用 */
  reference_signals: { kind: 'device' | 'login_ip' | 'pay_account' | 'upstream_host' | 'call_ip'; other_users: number }[]
  timeline: {
    action: string
    from_status: KycStatusCode | null
    to_status: KycStatusCode
    actor_type: 'user' | 'staff' | 'system'
    actor_id: ID | null
    opinion: string | null
    at: ISOTime
  }[]
  /** 该用户的其他实名记录 */
  history: { id: ID; kind: KycKind; status: KycStatusCode; submitted_at: ISOTime; decided_at: ISOTime | null }[]
}

export interface KycPage extends Page<AdminKycItem> {
  /** 各状态条数（页签角标） */
  counts: Record<KycStatusCode, number>
  /** 待审核按转人工原因的条数（人工队列按原因分组） */
  reason_counts: Record<string, number>
}

export interface KycQuery extends PageQuery {
  /** 默认 pending */
  status?: KycStatusCode
  kind?: KycKind
  /** 名称或证件号后四位 */
  keyword?: string
  /** 转人工原因 */
  reason?: string
  from?: ISOTime
  to?: ISOTime
}

export const listKyc = (q?: KycQuery, opts?: RequestOptions) => http.get<KycPage>('/admin/kyc', { ...opts, query: { ...q } })
export const getKyc = (id: ID, opts?: RequestOptions) => http.get<AdminKycDetail>(p`/admin/kyc/${id}`, opts)
/** 通过：opinion 选填（空串时后端记「通过」）；驳回、要求补充必填 */
export const approveKyc = (id: ID, body: { opinion: string }, opts?: RequestOptions) => http.post<AdminKycDetail>(p`/admin/kyc/${id}/approve`, body, opts)
export const rejectKyc = (id: ID, body: { opinion: string }) => http.post<AdminKycDetail>(p`/admin/kyc/${id}/reject`, body)
/** PENDING → NEED_MORE，必填补充说明 */
export const requestKycInfo = (id: ID, body: { opinion: string }) => http.post<AdminKycDetail>(p`/admin/kyc/${id}/request-info`, body)

// ---- 与后端生成类型的编译期一致性检查（generated/kyc.ts 由 server/cmd/tsgen 生成，规则见 api/conform.ts） ----
export type KycContractChecks = [
  Expect<ConformsUnion<KycStatusCode, E.KYCStatus>>,
  Expect<ConformsUnion<KycKind, E.IdentityKind>>,
  Expect<Conforms<KycMaterial, G.KycMaterial>>,
  Expect<Conforms<RelatedHit, G.RelatedHit>>,
  Expect<Conforms<AdminKycItem, G.AdminKycItem>>,
  Expect<Conforms<AdminKycItem['user'], G.AdminKycItem['user']>>,
  Expect<Conforms<NonNullable<AdminKycItem['audit']>, NonNullable<G.AdminKycItem['audit']>>>,
  Expect<Conforms<KycCheck, G.KycCheck>>,
  Expect<Conforms<KycVerifyDetail, G.KycVerifyDetail>>,
  Expect<Conforms<AdminKycDetail, G.AdminKycDetail>>,
  Expect<Conforms<AdminKycDetail['user_summary'], G.AdminKycDetail['user_summary']>>,
  Expect<Conforms<AdminKycDetail['reference_signals'][number], G.ReferenceSignal>>,
  Expect<Conforms<AdminKycDetail['timeline'][number], G.AdminKycDetail['timeline'][number]>>,
  Expect<Conforms<AdminKycDetail['history'][number], G.AdminKycDetail['history'][number]>>,
  Expect<Conforms<KycPage, G.KycPage>>,
]
