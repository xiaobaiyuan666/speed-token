// 由 server/cmd/tsgen 生成。修改后端 DTO 后，在 server/ 下执行 make tsgen。
// 结算：server/internal/settlement（requests.go、dto.go、approvals.go、deemed.go、payout.go、generate_preview.go、invoice_verify.go）
import type { ISOTime } from '../types'
import type { ApprovalStatus, EntryStatus, EntryType, HoldFlag, KYCType, PaidVia, PayoutAccountKind, PayoutAccountStatus, ReversalReason, SettlementStatus, StatementStatus, VoucherType } from './enums'

/** Go：settlement.SettlementRequest */
export interface AdminSettlementRequest {
  id: string
  request_no: string
  seller_id: string
  statements: RequestStatement[] | null
  amount_micros: number
  payout_account: Record<string, unknown>
  voucher_type: VoucherType | null
  invoice: RequestInvoice | null
  invoice_state: string
  status: SettlementStatus
  needs_second_review: boolean
  awaiting_second_review: boolean
  reviewer_id: string | null
  second_reviewer_id: string | null
  reviewer_name?: string
  second_reviewer_name?: string
  review_note: string | null
  reject_reason: string | null
  fail_reason: string | null
  invoice_return_reason: string | null
  voucher_key: string | null
  voucher_url: string | null
  bank_serial: string | null
  paid_on: string | null
  paid_at: ISOTime | null
  reviewed_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
  invoice_deadline: ISOTime | null
  auto_rule: string | null
  auto_rule_label: string | null
  auto_review_note: string | null
  returned_invoice: RequestInvoice | null
  can_recheck: boolean
  seller_name?: string
  seller_kyc_type?: KYCType
  risk_checks?: RiskChecks
}

/** Go：settlement.RequestStatement */
export interface RequestStatement {
  id: string
  statement_no: string
  period: string
  payable_micros: number
}

/** Go：settlement.RequestInvoice */
export interface RequestInvoice {
  id: string
  invoice_no: string | null
  amount_micros: number
  file_key: string
  file_keys: string[]
  invoice_date: string | null
  tax_micros: number | null
  verified_at: ISOTime | null
  state: string
  return_reason: string | null
  created_at: ISOTime
  verify_outcome: string | null
  verify_outcome_text: string | null
  verify_note: string | null
  verify_provider: string | null
  checked_at: ISOTime | null
  auto_rule: string | null
  manual_checked: boolean
  manual_check_note: string | null
  recheck_requested_at: ISOTime | null
  recheck_reason: string | null
  checks?: InvoiceCheckRecord[]
}

/** Go：settlement.InvoiceCheckDTO */
export interface InvoiceCheckRecord {
  id: string
  provider: string
  outcome: string
  outcome_text: string
  reasons: string[]
  query: unknown
  result: unknown
  actor: string | null
  created_at: ISOTime
}

/** Go：settlement.RiskChecks */
export interface RiskChecks {
  open_disputes: number
  debt_micros: number
  investigation: boolean
  po_overdue_micros: number
}

/** Go：settlement.StatementDTO */
export interface AdminStatement {
  id: string
  statement_no: string
  seller_id: string
  period: string
  period_start: string
  period_end: string
  status: StatementStatus
  paid_via: PaidVia | null
  gross_total_micros: number
  platform_fee_total_micros: number
  probe_total_micros: number
  reversal_total_micros: number
  adjustment_total_micros: number
  reversal_external_total_micros: number
  transferred_amount_micros: number
  debt_offset_micros: number
  carry_in_micros: number
  subtotal_micros: number
  payable_amount_micros: number
  rounding_carry_micros: number
  deficit_to_debt_micros: number
  entry_count: number
  seller_dispute_note: string | null
  seller_dispute_attachments: string[]
  finance_note: string | null
  confirmed_at: ISOTime | null
  locked_at: ISOTime | null
  locked_by: string | null
  auto_locked: boolean
  lock_check: unknown
  concentration_reviewed: boolean
  settlement_request_id: string | null
  can_request: boolean
  can_transfer: boolean
  replaced_by: string | null
  regenerate_reason: string | null
  created_at: ISOTime
  updated_at: ISOTime
  after_lock: string | null
  after_lock_note: string | null
  after_lock_done: boolean
  progress: ProgressStep[]
  deemed_confirmed_at: ISOTime | null
  deemed_deadline: ISOTime | null
  late_dispute_until: ISOTime | null
  can_late_dispute: boolean
  late_dispute: StatementLateDispute | null
  concentration_auto_at: ISOTime | null
  seller_name?: string
  held_entries?: number
  pending_concentration_review?: ConcentrationReview
  listings?: StatementListingRow[]
  entries?: SettlementEntry[]
}

/** Go：settlement.StatementListingRow */
export interface StatementListingRow {
  listing_id: string | null
  short_code: string | null
  asset_name: string | null
  model_code: string | null
  requests: number
  gross_micros: number
  platform_fee_micros: number
  seller_income_micros: number
  reversal_count: number
}

/** Go：settlement.ProgressStep */
export interface ProgressStep {
  key: string
  label: string
  state: string
  at: ISOTime | null
  by?: string
  waiting?: string
}

/** Go：settlement.LateDispute */
export interface StatementLateDispute {
  id: string
  statement_id: string
  note: string
  attachments: string[]
  status: string
  resolution_note: string | null
  adjustment_id: string | null
  resolved_at: ISOTime | null
  created_at: ISOTime
}

/** Go：settlement.ConcentrationReview */
export interface ConcentrationReview {
  id: string
  statement_id: string
  conclusion: string
  basis: string
  whitelist_buyer_id: string | null
  status: ApprovalStatus
  applicant_id: string
  reviewer_id: string | null
  review_note: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
}

/** Go：settlement.EntryDTO */
export interface SettlementEntry {
  id: string
  type: EntryType
  status: EntryStatus
  hold_flags: HoldFlag[]
  seller_id: string
  seller_self_operated?: boolean
  seller_name?: string
  listing_short_code?: string
  buyer_id?: string
  request_id: string | null
  usage_record_id: string | null
  listing_id: string | null
  model_code: string | null
  gross_amount_micros: number
  platform_fee_micros: number
  seller_income_micros: number
  fee_rate_ppm: number | null
  paid_by_cash_refundable_micros?: number
  paid_by_cash_transferred_micros?: number
  paid_by_gift_micros?: number
  reverses_entry_id: string | null
  reversal_seq: number | null
  reversal_reason: ReversalReason | null
  statement_id: string | null
  statement_no: string | null
  release_at: ISOTime | null
  released_at: ISOTime | null
  settle_at: ISOTime | null
  posted: boolean
  pending_action?: string
  created_at: ISOTime
}

/** Go：settlement.EntryAction */
export interface EntryAction {
  id: string
  entry_id: string
  action: string
  flag: string | null
  reason: string
  status: ApprovalStatus
  applicant_id: string
  reviewer_id: string | null
  review_note: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
  reversal?: { entry_id: number; gross_micros: number; fee_micros: number; income_micros: number; seq: number; full: boolean; refunded_micros: number; remaining_micros: number }
}

/** Go：settlement.PayoutAccount */
export interface AdminPayoutAccount {
  id: string
  user_id: string
  holder_name: string
  bank_name: string
  account_kind: PayoutAccountKind
  account_no_tail: string
  status: PayoutAccountStatus
  is_default: boolean
  verified_at: ISOTime | null
  verify_method: string | null
  verify_note: string | null
  changed_at: ISOTime
  cooldown_until: ISOTime
  in_cooldown: boolean
  usable: boolean
  created_at: ISOTime
  subject_name?: string
  kyc_type?: KYCType
  name_matches?: boolean
  channel_outcome: string | null
  channel_source: string | null
  channel_note: string | null
  channel_checked_at: ISOTime | null
}

/** Go：settlement.PayoutHistoryItem */
export interface PayoutHistoryItem {
  occurred_at: ISOTime
  event: string
  method: string
  channel_source: string
  channel_outcome: string
  timed_out: boolean
  reason: string
}

/** Go：settlement.GeneratePreview */
export interface GeneratePreview {
  period: string
  sellers: number
  statements_count: number
  payable_total_micros: number
  held_entries: number
  held_micros: number
  skipped_exists: number
  failures: number
  items: GeneratePreviewSeller[]
}

/** Go：settlement.PreviewSeller */
export interface GeneratePreviewSeller {
  seller_id: string
  seller_name: string | null
  statements: number
  skip?: string
  skip_reason?: string
  existing_statement_no?: string
  entry_count: number
  gross_micros: number
  platform_fee_micros: number
  probe_micros: number
  reversal_micros: number
  adjustment_micros: number
  transferred_micros: number
  carry_in_micros: number
  debt_offset_micros: number
  deficit_micros: number
  payable_micros: number
  held_entries: number
  held_micros: number
}
