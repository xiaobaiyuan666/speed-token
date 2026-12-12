// 由 server/cmd/tsgen 生成。修改后端 DTO 后，在 server/ 下执行 make tsgen。
// 充值与退款：server/internal/payment（module.go、refund_detail.go、handoff.go、service.go）
import type { ISOTime } from '../types'
import type { PayChannel, RechargeEntry, RechargeStatus, RefundStatus } from './enums'

/** Go：payment.adminOrderView */
export interface AdminRechargeOrder {
  order_no: string
  amount_micros: number
  gift_amount_micros: number
  paid_amount_micros: number | null
  channel: PayChannel
  status: RechargeStatus
  display_status: string
  refunded_micros: number
  refundable_micros: number
  can_refund: boolean
  pay_url: string | null
  transfer_remark: string | null
  payee: { name: string; bank: string; account: string } | null
  voucher_submitted: boolean
  voucher_count: number
  expired_at: ISOTime | null
  paid_at: ISOTime | null
  close_reason: string | null
  entry: RechargeEntry
  active_refund: RefundBrief | null
  can_cancel: boolean
  created_at: ISOTime
  user_id: string
  user_phone_masked: string
  enterprise_name: string | null
  channel_trade_no: string | null
  abnormal_reason: string | null
  voucher_key: string | null
  voucher_keys: string[]
  voucher_submitted_at: ISOTime | null
  confirm_pending: boolean
  confirm_payload: unknown
  confirmed_by: string | null
  confirm_reviewed_by: string | null
  query_count: number
  last_query_at: ISOTime | null
  repair_note: string | null
  abnormal_auto_at: ISOTime | null
  abnormal_auto_note: string | null
  confirm_source: string | null
  engine_budget_synced: boolean
  returns: RechargeReturn[]
  handoff: RechargeHandoff | null
}

/** Go：payment.refundBrief */
export interface RefundBrief {
  refund_no: string
  status: RefundStatus
  requested_micros: number
  refundable_micros: number | null
  settle_wait_until: ISOTime
  batch_no: string | null
  keys_paused: boolean
}

/** Go：payment.handoffView */
export interface RechargeHandoff {
  note: string
  created_by: string
  created_at: ISOTime
}

/** Go：payment.QueryResult */
export interface ChannelQueryResult {
  paid: boolean
  amount_micros: number
  channel_trade_no?: string
  paid_at: ISOTime | null
}

/** Go：payment.returnView */
export interface RechargeReturn {
  id: string
  return_no: string
  order_no: string
  user_id: string
  kind: string
  status: string
  status_text: string
  channel: PayChannel
  channel_trade_no: string
  amount_micros: number
  paid_at: ISOTime | null
  channel_refund_no: string | null
  channel_error: string | null
  note: string | null
  created_by: string | null
  handled_by: string | null
  handled_at: ISOTime | null
  done_at: ISOTime | null
  created_at: ISOTime
  auto_rule: string | null
  auto_rule_label: string | null
  suggestion: string | null
}

/** Go：payment.refundView */
export interface AdminRechargeRefund {
  id: string
  refund_no: string
  order_no: string
  user_id: string
  status: RefundStatus
  requested_micros: number
  refundable_micros: number | null
  gift_clawback_micros: number
  gift_clawed_micros: number
  settle_wait_until: ISOTime
  settled_at: ISOTime | null
  channel_refund_no: string | null
  channel_failed: boolean
  reject_reason: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
  batch_no: string | null
  keys_paused: boolean
  held_micros: number
  canceled_count?: number
  focus_review?: boolean
  focus_reason?: string
  cash_at_request_micros?: number
  cash_at_settle_micros?: number
  refunds_30d?: number
  refunds_30d_threshold?: number
  has_open_dispute?: boolean
  disputed_micros?: number
  disputed_at_settle_micros?: number
  approve_blocked?: string
  keep_keys_rule_label?: string
  debt_micros?: number
  order_amount_micros?: number
  order_channel?: PayChannel
  user_phone_masked?: string
  enterprise_name?: string
  auto_rule?: string
  auto_rule_label?: string
  manual_reason?: string
  channel_error?: string
  retry_count?: number
  next_retry_at?: ISOTime
  retryable?: boolean
  suggestion?: string
}

/** Go：payment.refundDetailView */
export interface AdminRechargeRefundDetail extends AdminRechargeRefund {
  events: RefundEvent[]
  consumed_during_wait_micros: number
  consumed_during_wait_count: number
  consumed_window_end: ISOTime
}

/** Go：payment.refundEvent */
export interface RefundEvent {
  at: ISOTime
  kind: string
  label: string
  actor: string
  auto: boolean
  detail: string | null
}
