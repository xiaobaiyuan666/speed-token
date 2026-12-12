/**
 * 充值订单（财务、超管）。
 * 字段以后端 server/internal/payment/module.go（adminOrderView、refundView）为准：金额 *_micros，状态英文小写码。
 */
import { http, p, type RequestOptions } from '../http'
import type { BatchResult } from './batch'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'
import type { Conforms, ConformsUnion, Expect } from '../conform'
import type * as E from '../generated/enums'
import type * as G from '../generated/recharge'

/** 充值订单 7 态（enum.RechargeStatus） */
export type AdminRechargeStatus = 'pending' | 'paid' | 'closed' | 'abnormal' | 'refunding' | 'part_refunded' | 'refunded'
/** 支付方式（enum.PayChannel） */
export type PayChannel = 'wechat' | 'alipay' | 'offline'
/** 退款单（enum.RefundStatus） */
export type RefundStatus = 'settling' | 'reviewing' | 'processing' | 'done' | 'rejected' | 'canceled'

export interface RefundBrief {
  refund_no: string
  status: RefundStatus
  requested_micros: Micro
  refundable_micros: Micro | null
  settle_wait_until: ISOTime
}

/** 对公入账第一步提交的参数（confirm_payload） */
export interface OfflineConfirmPayload {
  bank_trade_no: string
  amount_micros: Micro
  payer_name: string
  arrived_on: string
  receipt_file_id?: string
  note?: string
  /** 系统 7 天自动关闭后才到账的补单（先恢复待支付再经办，说明必填） */
  late_after_close?: boolean
}

export interface AdminRechargeOrder {
  order_no: string
  amount_micros: Micro
  gift_amount_micros: Micro
  /** 渠道实收（与申报不一致时有值） */
  paid_amount_micros: Micro | null
  channel: PayChannel
  status: AdminRechargeStatus
  display_status: string
  refunded_micros: Micro
  refundable_micros: Micro
  can_refund: boolean
  pay_url: string | null
  /** 对公转账备注码 */
  transfer_remark: string | null
  voucher_submitted: boolean
  expired_at: ISOTime | null
  paid_at: ISOTime | null
  close_reason: string | null
  entry: 'wallet' | 'quick_buy'
  active_refund: RefundBrief | null
  created_at: ISOTime
  user_id: ID
  user_phone_masked: string
  /** 已企业实名的企业名 */
  enterprise_name: string | null
  channel_trade_no: string | null
  abnormal_reason: string | null
  /** 对象键，如 transfer_voucher/2026/11/fil_xxx.png */
  voucher_key: string | null
  /** 全部凭证文件（最多 3 个，第一个同 voucher_key） */
  voucher_keys: string[]
  voucher_submitted_at: ISOTime | null
  /** 对公入账已提交、待复核 */
  confirm_pending: boolean
  confirm_payload: OfflineConfirmPayload | null
  confirmed_by: ID | null
  confirm_reviewed_by: ID | null
  query_count: number
  last_query_at: ISOTime | null
  repair_note: string | null
  /** 系统判过这张异常单的时间与结果（自动补单入账、自动原路退回或留给财务的原因） */
  abnormal_auto_at: ISOTime | null
  abnormal_auto_note: string | null
  /** 经办记录由导入的网银流水生成（bank_import:<导入单号>#<行号>）；为空 = 财务手填 */
  confirm_source: string | null
  /** 这张订单的原路退回单（异常退回、重复支付） */
  returns: RechargeReturn[]
  /** 引擎侧额度已同步 */
  engine_budget_synced: boolean
  /** 未处理的「转人工」记录（不改订单状态）；没有为 null */
  handoff: RechargeHandoff | null
}

/** 充值单转人工：登记说明交人工跟进，不改订单状态；未处理的进财务待办「充值单转人工」 */
export interface RechargeHandoff {
  note: string
  /** 登记人用户名 */
  created_by: string
  created_at: ISOTime
}

export interface ChannelQueryResult {
  paid: boolean
  amount_micros: Micro
  channel_trade_no?: string
  paid_at: ISOTime | null
}

export interface AdminRechargeRefund {
  id: ID
  refund_no: string
  order_no: string
  user_id: ID
  status: RefundStatus
  requested_micros: Micro
  /** 等待在途结算后重算的可退金额；settling 时为 null */
  refundable_micros: Micro | null
  gift_clawback_micros: Micro
  gift_clawed_micros: Micro
  settle_wait_until: ISOTime
  settled_at: ISOTime | null
  channel_refund_no: string | null
  /** 渠道退款失败（回到待审核并标红，用「重试」） */
  channel_failed: boolean
  reject_reason: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
  focus_review?: boolean
  focus_reason?: string
  cash_at_request_micros?: Micro
  cash_at_settle_micros?: Micro
  refunds_30d?: number
  /** refunds_30d 超过它标橙（系统设置 refund_frequent_30d，默认 3） */
  refunds_30d_threshold?: number
  has_open_dispute?: boolean
  /** 争议中金额（重算时已从可退额扣除） */
  disputed_micros?: Micro
  /** 重算时已扣掉的争议中金额；现在点通过会被拒的原因（重算后新增争议留不出） */
  disputed_at_settle_micros?: Micro
  approve_blocked?: string
  /** 系统判定不停 Key 时的规则名（「系统自动」标签） */
  keep_keys_rule_label?: string
  /** 「退回全部」批次号、是否暂停 Key、申请时冻结额 */
  batch_no: string | null
  keys_paused: boolean
  held_micros: Micro
  debt_micros?: Micro
  order_amount_micros?: Micro
  order_channel?: PayChannel
  /** 脱敏手机号、已企业实名的企业名称 */
  user_phone_masked?: string
  enterprise_name?: string
  /** 系统处理用的规则（「系统自动」标签）、没自动退的原因、自动重试 */
  auto_rule?: string
  auto_rule_label?: string
  manual_reason?: string
  channel_error?: string
  retry_count?: number
  next_retry_at?: ISOTime
  /** 渠道失败类别能否原单号重试 */
  retryable?: boolean
  /** 不能重试时建议的线下退法 */
  suggestion?: string
}

export type RechargeTab = 'all' | 'abnormal' | 'offline_pending' | 'offline_review'

export interface RechargeOrderQuery extends PageQuery {
  tab?: RechargeTab
  status?: AdminRechargeStatus
  channel?: PayChannel
  /** 订单号 / 渠道流水号 / 11 位手机号 / 用户 ID（usr_…） */
  q?: string
  /** RFC3339 */
  from?: string
  to?: string
  /** 按支付时间（RFC3339；未支付的单子带了就筛掉） */
  paid_from?: string
  paid_to?: string
  /** open = 只看有未处理「转人工」的 */
  handoff?: 'open'
}

export const listAdminRechargeOrders = (q?: RechargeOrderQuery, opts?: RequestOptions) =>
  http.get<Page<AdminRechargeOrder>>('/admin/recharge-orders', { ...opts, query: { ...q } })

/** 补单：query 实时查单（在线订单）；credit 按渠道实收入账（ABNORMAL，按渠道流水号幂等）；return 已线下原路退回（ABNORMAL → REFUNDED） */
/**
 * action：query 查单 | credit 补单 | return 原路退回（调渠道退款，开发环境模拟成功；失败转「退回失败」可重试）
 * | return_manual 已在商户后台退回（人工登记，可填退款单号）
 */
export const repairRechargeOrder = (
  orderNo: string,
  body: { action: 'query' | 'credit' | 'return' | 'return_manual'; note?: string; channel_refund_no?: string },
  opts?: RequestOptions,
) => http.post<{ order: AdminRechargeOrder; channel_query: ChannelQueryResult | null }>(p`/admin/recharge-orders/${orderNo}/repair`, body, opts)

/** 原路退回单：kind abnormal 异常订单退回 | duplicate 重复支付 */
export interface RechargeReturn {
  id: ID
  return_no: string
  order_no: string
  user_id: ID
  kind: 'abnormal' | 'duplicate'
  status: 'pending' | 'processing' | 'done' | 'failed' | 'manual'
  status_text: string
  channel: PayChannel
  /** 要退的那一笔渠道流水（重复支付是多出来的那一笔，不是订单本身那一笔） */
  channel_trade_no: string
  amount_micros: Micro
  paid_at: ISOTime | null
  channel_refund_no: string | null
  channel_error: string | null
  note: string | null
  /** 为空 = 系统记下 */
  created_by: ID | null
  handled_by: ID | null
  handled_at: ISOTime | null
  done_at: ISOTime | null
  created_at: ISOTime
  /** 系统自动原路退回用的规则；为空 = 财务操作 */
  auto_rule: string | null
  auto_rule_label: string | null
  /** 退回失败时建议的线下退法 */
  suggestion: string | null
}
/** status=open：待退回 + 退回失败（财务待办「重复支付待退回」口径） */
export const listRechargeReturns = (
  q?: PageQuery & { kind?: 'abnormal' | 'duplicate'; status?: 'open' | RechargeReturn['status']; order_no?: string },
  opts?: RequestOptions,
) => http.get<Page<RechargeReturn>>('/admin/recharge-returns', { ...opts, query: { ...q } })
/** 重复支付一键原路退回（待退回、退回失败的可点；失败重试沿用同一退款单号） */
export const refundRechargeReturn = (id: ID, body: { note?: string } = {}, opts?: RequestOptions) =>
  http.post<RechargeReturn>(p`/admin/recharge-returns/${id}/refund`, body, opts)
/** 已在商户后台退回（人工登记） */
export const manualRechargeReturn = (id: ID, body: { note: string; channel_refund_no?: string }, opts?: RequestOptions) =>
  http.post<RechargeReturn>(p`/admin/recharge-returns/${id}/manual`, body, opts)

/** 对公转账第一步：经办提交复核，不入账 */
export const confirmOffline = (orderNo: string, body: OfflineConfirmPayload, opts?: RequestOptions) =>
  http.post<AdminRechargeOrder>(p`/admin/recharge-orders/${orderNo}/confirm-offline`, body, opts)
/** 对公转账第二步：复核通过后入账；复核人不得是经办人；驳回必填意见 */
export const reviewConfirmOffline = (orderNo: string, body: { decision: 'approve' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<AdminRechargeOrder>(p`/admin/recharge-orders/${orderNo}/confirm-offline/review`, body, opts)
/** 对公入账批量复核通过（财务、超管）。confirm_total_micros 是界面上确认过的合计；超线、金额不一致的整批拒绝 */
export const batchReviewOffline = (body: { ids: string[]; note?: string; confirm_total_micros: number }, opts?: RequestOptions) =>
  http.post<BatchResult>('/admin/recharge-orders/batch-review-offline', body, opts)
/** 驳回对公转账（PENDING → CLOSED），原因必填 */
export const rejectOffline = (orderNo: string, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminRechargeOrder>(p`/admin/recharge-orders/${orderNo}/reject-offline`, body, opts)

/** 筛选：refund_no、order_no 精确；user_id；keyword = 11 位手机号 / 尾号 4 位 / 企业名称包含 */
export interface RefundQuery extends PageQuery {
  status?: RefundStatus
  refund_no?: string
  order_no?: string
  user_id?: ID
  keyword?: string
}
export const listAdminRechargeRefunds = (q?: RefundQuery, opts?: RequestOptions) =>
  http.get<Page<AdminRechargeRefund>>('/admin/recharge-refunds', { ...opts, query: { ...q } })
export const approveRechargeRefund = (id: ID, opts?: RequestOptions) =>
  http.post<AdminRechargeRefund>(p`/admin/recharge-refunds/${id}/approve`, {}, opts)
export const rejectRechargeRefund = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<AdminRechargeRefund>(p`/admin/recharge-refunds/${id}/reject`, body, opts)
/** 退款详情时间线的一条 */
export interface RefundEvent {
  at: ISOTime
  /** recharge 充值到账 | apply 申请 | keep_keys 不停 Key | settled 在途结算完成 | approve 通过 | retry 重试 | channel_failed 渠道失败 | done 已退回 | reject 驳回 | cancel 取消 */
  kind: string
  label: string
  /** 买家 | 系统 | 后台账号用户名 */
  actor: string
  /** 系统按规则自动处理 */
  auto: boolean
  detail: string | null
}
/** 退款详情：列表行字段 + 时间线、等待期内落账的消费（申请时刻 → 重算时刻；还在等的算到现在） */
export interface AdminRechargeRefundDetail extends AdminRechargeRefund {
  events: RefundEvent[]
  consumed_during_wait_micros: Micro
  consumed_during_wait_count: number
  consumed_window_end: ISOTime
}
export const getAdminRechargeRefund = (id: ID, opts?: RequestOptions) =>
  http.get<AdminRechargeRefundDetail>(p`/admin/recharge-refunds/${id}`, opts)
/** 充值单转人工（说明必填，不改订单状态）；已转人工未处理的再登记返回 409 */
export const handoffRechargeOrder = (orderNo: string, body: { note: string }, opts?: RequestOptions) =>
  http.post<AdminRechargeOrder>(p`/admin/recharge-orders/${orderNo}/handoff`, body, opts)
/** 转人工已处理（处理结果必填）；补单入账、原路退回、登记已在商户后台退回时系统会自动关闭 */
export const closeRechargeHandoff = (orderNo: string, body: { note: string }, opts?: RequestOptions) =>
  http.post<AdminRechargeOrder>(p`/admin/recharge-orders/${orderNo}/handoff/close`, body, opts)
export const retryRechargeRefund = (id: ID, opts?: RequestOptions) =>
  http.post<AdminRechargeRefund>(p`/admin/recharge-refunds/${id}/retry`, {}, opts)

// ---- 与后端生成类型的编译期一致性检查（generated/recharge.ts 由 server/cmd/tsgen 生成，规则见 api/conform.ts） ----
export type RechargeContractChecks = [
  Expect<ConformsUnion<AdminRechargeStatus, E.RechargeStatus>>,
  Expect<ConformsUnion<PayChannel, E.PayChannel>>,
  Expect<ConformsUnion<RefundStatus, E.RefundStatus>>,
  Expect<Conforms<RefundBrief, G.RefundBrief>>,
  Expect<Conforms<AdminRechargeOrder, G.AdminRechargeOrder>>,
  Expect<Conforms<RechargeHandoff, G.RechargeHandoff>>,
  Expect<Conforms<ChannelQueryResult, G.ChannelQueryResult>>,
  Expect<Conforms<RechargeReturn, G.RechargeReturn>>,
  Expect<Conforms<AdminRechargeRefund, G.AdminRechargeRefund>>,
  Expect<Conforms<RefundEvent, G.RefundEvent>>,
  Expect<Conforms<AdminRechargeRefundDetail, G.AdminRechargeRefundDetail>>,
]
