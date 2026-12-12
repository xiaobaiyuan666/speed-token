// 由 server/cmd/tsgen 生成。修改后端 DTO 后，在 server/ 下执行 make tsgen。
// 实名审核：server/internal/kyc（admin.go、console.go、related.go、auto.go）
import type { ISOTime, Micro } from '../types'
import type { ActorType, IdentityKind, KYCStatus, KYCType, ProviderResult, SellerStatus, SignalKind } from './enums'

/** Go：kyc.adminItemDTO */
export interface AdminKycItem {
  id: string
  user: { id: string; phone_masked: string; registered_at: ISOTime }
  user_id: string
  kind: IdentityKind
  real_name: string
  id_no_masked: string
  valid_until: string | null
  legal_person_name: string | null
  operator_name: string | null
  operator_phone: string | null
  operator_email: string | null
  status: KYCStatus
  provider: string | null
  provider_result: ProviderResult
  manual_reason: string | null
  auto_approved: boolean
  expire_reason: string | null
  materials: KycMaterial[]
  related_hits: RelatedHit[]
  supplement_note: string | null
  submitted_at: ISOTime
  supplemented_at: ISOTime | null
  waiting_seconds: number
  overdue: boolean
  decided_at: ISOTime | null
  opinion: string | null
  reviewer_id: string | null
  verify_detail: KycVerifyDetail | null
  audit: { reason: string; due_at: ISOTime; result: string | null; handled_at: ISOTime | null } | null
}

/** Go：kyc.adminDetailDTO */
export interface AdminKycDetail extends AdminKycItem {
  user_summary: { registered_days: number; total_consumed_micros: Micro; sell_status: SellerStatus; can_sell: boolean; listed_count: number; agreement_signed: boolean }
  reference_signals: ReferenceSignal[]
  timeline: { action: string; from_status: KYCStatus | null; to_status: KYCStatus; actor_type: ActorType; actor_id: string | null; opinion: string | null; at: ISOTime }[]
  history: { id: string; kind: IdentityKind; status: KYCStatus; submitted_at: ISOTime; decided_at: ISOTime | null }[]
}

/** Go：kyc.adminList */
export interface KycPage {
  items: AdminKycItem[]
  total: number
  page: number
  page_size: number
  counts: Record<string, number>
  reason_counts: Record<string, number>
}

/** Go：kyc.materialDTO */
export interface KycMaterial {
  key: string
  name: string
  content_type: string
  preview_url: string | null
}

/** Go：kyc.RelatedHit */
export interface RelatedHit {
  kind: string
  user_id: string
  user_kyc_type: KYCType
  has_listed: boolean
  detail: string
  other_kyc_status: string | null
}

/** Go：kyc.ReferenceSignal */
export interface ReferenceSignal {
  kind: SignalKind
  other_users: number
}

/** Go：kyc.providerDetail */
export interface KycVerifyDetail {
  provider: string
  called: boolean
  unavailable: boolean
  error?: string
  outcome: string
  checks: KycCheck[]
  note?: string
  operator?: KycOperatorCheck
  related_hits: number
  route: string
  reason?: string
  rule: string
  version: number
  at: ISOTime
}

/** Go：kyc.operatorCheck */
export interface KycOperatorCheck {
  match: boolean
  items: KycCheck[]
}

/** Go：kycprovider.Check */
export interface KycCheck {
  item: string
  label: string
  match: boolean
  submitted?: string
  registered?: string
}
