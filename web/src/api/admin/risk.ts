/**
 * 风控事件列表、人工处理与关联交易线索。
 * 字段以后端 server/internal/risk（risk.go EventDTO / LinkDTO、module.go）为准。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'

export type RiskStatus = 'pending' | 'confirmed' | 'dismissed'
export type RiskAction = 'record_only' | 'alert' | 'pause_listing' | 'pause_settlement' | 'block_key'
export type RiskSubjectType = 'user' | 'asset' | 'listing' | 'key'
/** 关联信号：前四项与 account_group（同一关联账户组）自动暂挂；设备、IP、上游主机名只进抽查清单 */
export type RelatedSignal = 'identity' | 'legal_person' | 'payout_account' | 'payer_account' | 'device' | 'ip' | 'upstream_host' | 'account_group'

export interface RiskEvent {
  id: ID
  /** related_party、self_purchase、buyer_concentration、key_usage_spike、wash_trade、suspect_related、egress_denied、metering_mismatch、fingerprint_mismatch… */
  rule_code: string
  /** 后端给的中文类型名 */
  summary: string
  subject_type: RiskSubjectType
  subject_id: string
  evidence?: Record<string, unknown> | null
  action: RiskAction
  status: RiskStatus
  reviewer_id: ID | null
  review_note: string | null
  reviewed_at: ISOTime | null
  created_at: ISOTime
  /** 对象可读名称：用户 = 脱敏手机号；资产 = 资产名；挂牌 =「资产名 / 模型 · 短码」；Key =「Key 名（前缀…尾号）」；对象已不存在为 null */
  subject_label?: string | null
  /** 对象所属用户（用户本人 / 资产与挂牌的卖家 / Key 持有人）及其名称（企业名称 / 脱敏个人姓名 / 展示名 / 脱敏手机号） */
  subject_user_id?: ID | null
  subject_user_name?: string | null
  /** 处理人显示名 */
  reviewer_name?: string | null
  /** 系统自动关闭用的规则与中文名（为空 = 人工处理）；反复出现（7 天内已自动关闭 3 次，这一条转人工）的时间 */
  auto_rule?: string | null
  auto_rule_label?: string | null
  auto_repeat_at?: ISOTime | null
  /** 处理弹窗可一键做的操作（待复核时才有）：unpause 解除暂停、delist 维持暂停并下架、pause 暂停该挂牌、disable_key 停用该 Key */
  quick_ops?: RiskQuickOp[]
}

export type RiskQuickOp = 'unpause' | 'delist' | 'pause' | 'disable_key'

export interface RelatedPartyLead {
  id: ID
  buyer_id: ID
  seller_id: ID
  signal: RelatedSignal
  auto_hold: boolean
  evidence: Record<string, unknown> | null
  status: RiskStatus
  /** 待超管复核的操作 */
  pending_action: 'confirm' | 'dismiss' | null
  applicant_id: ID | null
  requested_note: string | null
  requested_at: ISOTime | null
  reviewer_id: ID | null
  review_note: string | null
  decided_at: ISOTime | null
  detected_at: ISOTime
  held_entries: number
  held_gross_micros: Micro
  reversed_entries: number
  /** 双方名称（企业名称 / 脱敏个人姓名 / 展示名 / 脱敏手机号）、发起人与复核人显示名 */
  buyer_name?: string | null
  seller_name?: string | null
  applicant_name?: string | null
  reviewer_name?: string | null
}

export interface RiskEventQuery extends PageQuery {
  /** 按编号只取这一条（rsk_…，链接直达抽屉用） */
  id?: string
  status?: RiskStatus
  rule_code?: string
  action?: RiskAction
  subject_type?: RiskSubjectType
  subject_id?: string
  /** 事件对象所属用户（用户本人 / 资产与挂牌的卖家 / Key 的持有人） */
  user_id?: ID
  from?: string
  to?: string
  /** 只看需要人判断的待复核（与待办同口径） */
  human?: 'true'
  /** review 系统已处置、需复核；alert 告警类；all 全部 */
  view?: 'review' | 'alert' | 'all'
  /** severity 按处置严重程度（同级先来先处理） */
  sort?: 'time' | 'severity'
}

export const listRiskEvents = (q?: RiskEventQuery, opts?: RequestOptions) =>
  http.get<Page<RiskEvent>>('/admin/risk-events', { ...opts, query: { ...q } })
/** 登记处理结论：status 取 confirmed（确认）/ dismissed（排除），note 必填 */
export const reviewRiskEvent = (id: ID, body: { status: 'confirmed' | 'dismissed'; note: string; op?: RiskQuickOp }, opts?: RequestOptions) =>
  http.post<RiskEvent>(p`/admin/risk-events/${id}/review`, body, opts)

export interface RelatedPartyQuery extends PageQuery {
  status?: RiskStatus
  signal?: RelatedSignal
  /** auto 四项自动暂挂 / suspect 抽查线索 */
  kind?: 'auto' | 'suspect'
  seller_id?: ID
  buyer_id?: ID
  pending_review?: 'true'
}

export const listRelatedParties = (q?: RelatedPartyQuery, opts?: RequestOptions) =>
  http.get<Page<RelatedPartyLead>>('/admin/related-parties', { ...opts, query: { ...q } })
/** 财务发起确认关联（单管理员模式下立即生效；否则待超管复核）；确认后生成全额冲正（related_party） */
export const confirmRelatedParty = (id: ID, body: { note: string }, opts?: RequestOptions) =>
  http.post<RelatedPartyLead>(p`/admin/related-parties/${id}/confirm`, body, opts)
/** 财务发起排除（单管理员模式下立即生效；否则待超管复核） */
export const dismissRelatedParty = (id: ID, body: { note: string }, opts?: RequestOptions) =>
  http.post<RelatedPartyLead>(p`/admin/related-parties/${id}/dismiss`, body, opts)
/** 超管复核待处理的确认 / 排除：action 必须与发起时一致；复核人不能是发起人 */
export const reviewRelatedParty = (id: ID, action: 'confirm' | 'dismiss', body: { decision: 'approve' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<RelatedPartyLead>(action === 'confirm' ? p`/admin/related-parties/${id}/confirm` : p`/admin/related-parties/${id}/dismiss`, body, opts)

export type SampleWindow = '1h' | '24h'

export interface SamplePreview {
  listing_id: ID
  model_code: string
  short_code: string
  requests: number
  success: number
  short_count: number
  reciprocal: number
  both: number
  volume: number
  reciprocal_tokens: number
}

export interface SampleReport {
  items: SamplePreview[]
  total: number
  min_samples: number
  until: ISOTime
}

export const previewSamples = (window: SampleWindow) =>
  http.get<SampleReport>('/admin/risk/sample-preview', { query: { window }, silent: true })
