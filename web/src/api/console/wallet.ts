/**
 * 钱包（/api/console/wallet*）。字段以后端为准：server/internal/wallet/module.go、server/internal/payment/module.go。
 * 顶栏余额胶囊通过 stores/session 读 getWallet；快速买入面板、顶栏「充值」也调用 createRechargeOrder。
 * 口径：充值余额 cash_micros = cash_refundable_micros（充值所得，可为负 = 欠款）+ cash_transferred_micros（收入转入）；
 * 卖出收入读 income（未开通卖出能力为 null），可转入金额看 income.transfer.transferable_micros。
 * 状态与枚举一律小写英文码（server/internal/platform/enum/codes.go）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, Page, PageQuery } from '../types'

/** 收入转入的可转构成（wallet.Transferable） */
export interface IncomeTransferable {
  /** 可转入金额 */
  transferable_micros: Micro
  /** 已过观察期、未被对账单收录、无暂挂的明细之和 */
  released_unstated_micros: Micro
  /** 已转入（或复核中）但还没被对账单列为「已转入余额」的随时转 */
  pending_transfers_micros: Micro
  /** 已被未结清对账单收录的可用收入（只能在「收入与结算」中整单转入或结算） */
  in_statements_micros: Micro
  payable_micros: Micro
  daily_max_micros: Micro
  daily_used_micros: Micro
  daily_remaining_micros: Micro
  /** 单笔下限 */
  min_micros: Micro
  /** 前置校验不通过的原因（按钮置灰并说明）；通过时不返回 */
  blocked_reason?: string
}

/** 卖出收入各科目（seller_balances） */
export interface WalletIncome {
  /** 待结算（观察期内） */
  pending_micros: Micro
  /** 可用 */
  payable_micros: Micro
  /** 结算处理中 */
  requested_micros: Micro
  settled_micros: Micro
  transferred_micros: Micro
  debt_micros: Micro
  deposit_micros: Micro
  /** 待结算里属于验真补偿的部分（验真、抽检按挂牌价结给卖家，平台承担；展示口径） */
  probe_pending_micros?: Micro
  transfer: IncomeTransferable
  /** 观察期天数 */
  hold_days: number
}

export interface Wallet {
  /** 充值余额（合称） */
  cash_micros: Micro
  /** 其中充值所得（可为负 = 欠款） */
  cash_refundable_micros: Micro
  /** 其中收入转入（不可退款） */
  cash_transferred_micros: Micro
  /** 可申请退款的部分 */
  refundable_micros: Micro
  gift_micros: Micro
  /** 退款处理中 */
  frozen_micros: Micro
  /** 欠款 */
  debt_micros: Micro
  alert_threshold_micros: Micro | null
  /** 预警线是首次充值时系统自动设的，买家改过或关过为 false */
  alert_auto?: boolean
  /** 有退款在等待在途结算（Key 暂停） */
  refund_settling: boolean
  /** 进行中退款（等待结算 / 复核中 / 处理中）的申请额合计；等待结算阶段 frozen_micros 为 0，用它显示「退款处理中」 */
  refunding_micros?: Micro
  /** 钱包余额核对中，出账（退款、调减）被拒 */
  outflow_frozen: boolean
  engine_budget_synced: boolean
  /** 未开通卖出能力为 null */
  income: WalletIncome | null
  /** 近 30 天调用过、低余额阈值高于可用余额的模型，按调用次数降序；旧版接口没有该字段 */
  low_balance_models?: LowBalanceModel[]
  updated_at: ISOTime
}

/** 钱包「余额偏低」点开的一行（server/internal/wallet/low_balance.go） */
export interface LowBalanceModel {
  model_code: string
  display_name: string
  /** 模型的低余额阈值 */
  threshold_micros: Micro
  /** 按该模型口径的可用余额：第三方只算充值余额，在售挂牌全是自营时含赠送余额 */
  available_micros: Micro
  self_operated: boolean
  calls_30d: number
}

/** 钱包流水类型（WalletTxType） */
export type WalletTxType =
  | 'recharge'
  | 'consume'
  | 'refund'
  | 'gift'
  | 'income_transfer'
  | 'adjust_up'
  | 'adjust_down'
  | 'freeze'
  | 'unfreeze'
  | 'dispute_return'
  | 'void_return'
/** 卖出收入台账类型（SellerLedgerType） */
export type SellerLedgerType =
  | 'deal_posting'
  | 'release'
  | 'transfer'
  | 'request_hold'
  | 'request_release'
  | 'payout'
  | 'reversal'
  | 'compensation'
  | 'deposit_in'
  | 'deposit_out'
  | 'adjustment'

export interface WalletTxQuery extends PageQuery {
  /**
   * cash 充值余额 | gift 赠送余额 | frozen 退款处理中 | income 卖出收入 |
   * wallet 买家端的「全部科目」（充值、赠送、退款处理中，不含卖出收入）；不传为全部
   */
  account?: 'cash' | 'gift' | 'frozen' | 'income' | 'wallet'
  type?: WalletTxType | SellerLedgerType
  /** RFC3339 或 YYYY-MM-DD（北京时间；to 为日期时含当天） */
  from?: string
  to?: string
}

export interface WalletTx {
  id: ID
  created_at: ISOTime
  /** wallet 钱包 | income 卖出收入 */
  book: 'wallet' | 'income'
  /** 钱包：cash_refundable / cash_transferred / gift / frozen；卖出收入：pending / payable */
  account: string
  type: WalletTxType | SellerLedgerType | string
  /** 正为入账、负为支出 */
  amount_micros: Micro
  /** 对应科目变动后余额 */
  balance_after_micros: Micro
  /** usage_batch、recharge_order、recharge_refund、income_transfer、adjustment、dispute、post_batch … */
  ref_type: string
  ref_no: string
  remark: string | null
}

export type PayChannel = 'wechat' | 'alipay' | 'offline'
/** 7 态 */
export type RechargeOrderStatus = 'pending' | 'paid' | 'closed' | 'abnormal' | 'refunding' | 'part_refunded' | 'refunded'
/** 用户侧 5 个标签（后端 display_status） */
export type RechargeDisplayStatus = 'pending' | 'paid' | 'closed' | 'refunding' | 'refunded'
export type RefundStatus = 'settling' | 'reviewing' | 'processing' | 'done' | 'rejected' | 'canceled'

export interface RechargeRefundBrief {
  refund_no: string
  status: RefundStatus
  requested_micros: Micro
  /** 等待在途结算后重算的可退金额 */
  refundable_micros: Micro | null
  settle_wait_until: ISOTime
  /** 同一批「退回全部可退余额」的批次号；取消时整批一起取消 */
  batch_no?: string | null
  /** false = 申请时已冻结申请额、不停 Key */
  keys_paused?: boolean
}

export interface RechargeOrder {
  order_no: string
  amount_micros: Micro
  gift_amount_micros: Micro
  paid_amount_micros: Micro | null
  channel: PayChannel
  status: RechargeOrderStatus
  display_status: RechargeDisplayStatus
  refunded_micros: Micro
  /** 该单还可申请退款的上限（未退部分） */
  refundable_micros: Micro
  can_refund: boolean
  /** 在线支付地址（开发环境为 mockpay 页面，打开即支付成功）；只在待支付在线订单的下单与详情响应里给 */
  pay_url: string | null
  /** 对公转账备注码 */
  transfer_remark: string | null
  /** 对公转账的平台收款账户；在线支付或平台未配置为 null */
  payee?: OfflinePayee | null
  voucher_submitted: boolean
  /** 已提交的凭证文件数（0–3） */
  voucher_count?: number
  expired_at: ISOTime | null
  paid_at: ISOTime | null
  close_reason: string | null
  entry: 'wallet' | 'quick_buy'
  active_refund: RechargeRefundBrief | null
  /** 待支付、还没提交转账凭证，可以取消 */
  can_cancel?: boolean
  created_at: ISOTime
}

export interface OfflinePayee {
  name: string
  bank: string
  account: string
}

/** GET /console/wallet/recharge-limits：充值弹窗展示的限额（最终以下单校验为准） */
export interface RechargeLimits {
  min_micros: Micro
  max_online_micros: Micro
  /** 还没有已支付订单（首充上限生效） */
  first_recharge: boolean
  first_recharge_max_micros: Micro
  kyc_type: 'none' | 'individual' | 'enterprise'
  buy_requires_kyc: boolean
  kyc_required_amount_micros: Micro
  /** 已支付 + 待支付在线订单累计 */
  cumulative_micros: Micro
  /** 未实名时还能充多少；已实名为 null */
  kyc_remaining_micros: Micro | null
  balance_max_micros: Micro | null
  offline_requires_kyc: 'enterprise'
  offline_payee: OfflinePayee | null
  /** 这一次在线下单最多能充多少（单笔上限、首充上限、未实名剩余额度取最小；会自动关掉的旧待支付单不占额度） */
  online_max_micros: Micro
  /** 待支付的在线订单合计 */
  pending_online_micros: Micro
  /** 新下在线单时会先关掉之前未付的在线单 */
  supersede_pending: boolean
  /** 已开通的在线支付渠道（可以为空数组 = 只能对公转账）；老版本后端没有这个字段，按两个都开通处理 */
  online_channels?: Array<'wechat' | 'alipay'>
}

export interface CreateRechargeReq {
  /** 必须是 10,000 微元（1 分）的整数倍 */
  amount_micros: Micro
  channel: PayChannel
  /** 下单入口，默认 wallet；面板传 quick_buy */
  entry?: 'wallet' | 'quick_buy'
}

export interface RechargeRefund {
  id: ID
  refund_no: string
  order_no: string
  status: RefundStatus
  requested_micros: Micro
  refundable_micros: Micro | null
  gift_clawback_micros: Micro
  gift_clawed_micros: Micro
  settle_wait_until: ISOTime
  settled_at: ISOTime | null
  channel_refund_no: string | null
  channel_failed: boolean
  reject_reason: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
  /** 「退回全部」的批次号；逐单申请为 null */
  batch_no?: string | null
  /** 等待结算期间是否暂停 Key（false = 申请额已冻结、不停 Key） */
  keys_paused?: boolean
  held_micros?: Micro
  /** 取消接口：同一批实际一起取消的张数 */
  canceled_count?: number
}

/** 「退回全部可退余额」拆到某一笔充值上的金额（从新到旧） */
export interface RefundAllOrder {
  order_no: string
  channel: PayChannel
  paid_at: ISOTime | null
  amount_micros: Micro
  remain_micros: Micro
}

/** 退款预览（退回全部弹窗与逐单退款弹窗共用） */
export interface RefundAllPreview {
  /** 充值所得（可退现金） */
  cash_refundable_micros: Micro
  /** 争议中，暂不可退 */
  disputed_micros: Micro
  /** 其他等待结算、还没冻结的申请 */
  pending_micros: Micro
  /** 此刻还能申请的 = 充值所得 − 争议中 − 其他申请 */
  available_micros: Micro
  /** 这次一键退回的合计 */
  total_micros: Micro
  orders: RefundAllOrder[]
  /** 超过一次最多拆的笔数（50），其余下次再申请 */
  more_orders: boolean
  /** 充值余额 + 赠送（判断会不会停 Key） */
  balance_micros: Micro
  /** 按 total_micros 申请时结算预计扣回的赠送（不算进退后余额） */
  gift_clawback_micros: Micro
  low_balance_threshold_micros: Micro
  /** 按 total_micros 申请时是否不停 Key */
  keep_keys: boolean
  settle_wait_minutes: number
  /** 不能申请的原因 */
  blocked?: string
  /** 带 order_no + amount_micros 时：按这一笔这个金额申请会不会停 Key（后端算，含预计扣回的赠送、已有暂停 Key 的单子） */
  apply_keep_keys?: boolean
  apply_gift_clawback_micros?: Micro
}

export interface RefundAllResult {
  batch_no: string
  total_micros: Micro
  keys_paused: boolean
  disputed_micros: Micro
  refunds: RechargeRefund[]
}

/** 逐单申请会不会停 Key（与后端 keepKeysFor 同口径：申请额全部有可退现金覆盖，且申请后余额仍高于低余额阈值） */
/** 逐单申请会不会停 Key：以后端按这一笔这个金额算的 apply_keep_keys 为准（含结算时扣回的赠送），没算到时按暂停 Key 提示。
 *  「不停 Key」规则内置（不再有开关 / keep_keys_enabled），只看后端算的这一笔。 */
export function refundKeepsKeys(p: RefundAllPreview | null, amount: Micro): boolean {
  if (!p || amount <= 0) return false
  return p.apply_keep_keys === true
}

export type IncomeTransferStatus = 'done' | 'pending_review' | 'rejected'

export interface IncomeTransfer {
  id: ID
  transfer_no: string
  user_id: ID
  /** anytime 随时转；statement 整单转 */
  mode: 'anytime' | 'statement'
  statement_id: ID | null
  amount_micros: Micro
  status: IncomeTransferStatus
  available_before_micros: Micro | null
  cash_after_micros: Micro | null
  review_reason: string | null
  reject_reason: string | null
  created_at: ISOTime
  completed_at: ISOTime | null
  /** 余额不足时系统按规则自动转入（只会是随时转）；旧版接口没有该字段 */
  auto?: boolean
}

export type CreateIncomeTransferReq = { mode: 'anytime'; amount_micros: Micro } | { mode: 'statement'; statement_id: ID }

export const getWallet = (opts?: RequestOptions) => http.get<Wallet>('/console/wallet', opts)
export const listWalletTransactions = (q?: WalletTxQuery, opts?: RequestOptions) =>
  http.get<Page<WalletTx>>('/console/wallet/transactions', { ...opts, query: { ...q } })
/** 预警线必须非负且到分；null 关闭预警 */
export const putWalletAlert = (body: { alert_threshold_micros: Micro | null }, opts?: RequestOptions) =>
  http.put<{ alert_threshold_micros: Micro | null }>('/console/wallet/alert', body, opts)

export const listRechargeOrders = (q?: PageQuery & { status?: RechargeDisplayStatus }, opts?: RequestOptions) =>
  http.get<Page<RechargeOrder>>('/console/wallet/recharge-orders', { ...opts, query: { ...q } })
/**
 * 超过 kyc_required_amount 未实名、或对公转账未完成企业实名时 403 kyc_required（error.next = kyc）；
 * 金额低于下限、超过在线单笔上限、超过首充上限时 400 invalid_request（message 为中文原因）。
 */
export const getRechargeLimits = (opts?: RequestOptions) => http.get<RechargeLimits>('/console/wallet/recharge-limits', { silent: true, ...opts })
export const createRechargeOrder = (body: CreateRechargeReq, opts?: RequestOptions) =>
  http.post<RechargeOrder>('/console/wallet/recharge-orders', body, opts)
/** query: true 触发一次查单（「我已完成支付」） */
export const getRechargeOrder = (orderNo: string, q?: { query?: boolean }, opts?: RequestOptions) =>
  http.get<RechargeOrder>(p`/console/wallet/recharge-orders/${orderNo}`, { ...opts, query: q?.query ? { query: 1 } : undefined })
/**
 * 对公转账凭证：file_ids 是 POST /api/console/files（purpose = transfer_voucher）返回的 id，1–3 个，整组替换上次提交的；
 * 旧写法 file_id（单个）仍可用
 */
/** 取消待支付订单（在线单先向渠道关单；已提交转账凭证的对公单不能取消） */
export const cancelRechargeOrder = (orderNo: string, opts?: RequestOptions) =>
  http.post<RechargeOrder>(p`/console/wallet/recharge-orders/${orderNo}/cancel`, {}, opts)
export const submitRechargeVoucher = (orderNo: string, body: { file_ids?: ID[]; file_id?: ID }, opts?: RequestOptions) =>
  http.post<RechargeOrder>(p`/console/wallet/recharge-orders/${orderNo}/voucher`, body, opts)
export const requestRechargeRefund = (orderNo: string, body: { amount_micros: Micro }, opts?: RequestOptions) =>
  http.post<RechargeRefund>(p`/console/wallet/recharge-orders/${orderNo}/refund`, body, opts)
export const getRechargeRefund = (refundNo: string, opts?: RequestOptions) =>
  http.get<RechargeRefund>(p`/console/wallet/recharge-refunds/${refundNo}`, opts)
/** 退回全部可退余额（预览 / 提交） */
/** 逐单退款弹窗带 order_no + amount_micros，另返回这一笔会不会停 Key（apply_keep_keys） */
export const getRefundAllPreview = (opts?: RequestOptions, q?: { order_no: string; amount_micros: Micro }) =>
  http.get<RefundAllPreview>('/console/wallet/refund-all', q ? { ...opts, query: { ...q } } : opts)
export const applyRefundAll = (opts?: RequestOptions) => http.post<RefundAllResult>('/console/wallet/refund-all', {}, opts)
/** 等待在途结算阶段（settling）可取消，恢复调用；「退回全部」的同一批一起取消 */
export const cancelRechargeRefund = (refundNo: string, opts?: RequestOptions) =>
  http.post<RechargeRefund>(p`/console/wallet/recharge-refunds/${refundNo}/cancel`, {}, opts)

/** Idempotency-Key 必填：调用方在打开确认弹窗时生成一次，重试沿用同一个（同键不同参数 409 idempotency_conflict） */
export const createIncomeTransfer = (body: CreateIncomeTransferReq, idempotencyKey: string, opts?: RequestOptions) =>
  http.post<IncomeTransfer>('/console/wallet/income-transfers', body, { ...opts, idempotencyKey })
export const listIncomeTransfers = (q?: PageQuery, opts?: RequestOptions) =>
  http.get<Page<IncomeTransfer>>('/console/wallet/income-transfers', { ...opts, query: { ...q } })

/** 自动转入最近一次结果。done 已转入 | review 转人工复核 | skipped 跳过（无可转、到上限）| blocked 不能转（前置校验） */
export type AutoTransferResult = 'done' | 'review' | 'skipped' | 'blocked'

/** 余额不足时自动转入卖出收入的规则（server/internal/wallet/auto_transfer.go AutoTransferView） */
export interface AutoTransferRule {
  /** 平台总开关 income_auto_transfer_enabled（默认打开；运营关掉时不能开启） */
  platform_enabled: boolean
  /** 保存过；false 时下面三项是预填的默认值 */
  configured: boolean
  enabled: boolean
  /** 充值余额（不含赠送）低于它时触发 */
  threshold_micros: Micro
  /** 每次最多转入 */
  amount_micros: Micro
  /** 本人每天自动转入上限（北京时间自然日；与平台单日上限取小） */
  daily_max_micros: Micro
  today_used_micros: Micro
  /** 单笔下限 income_transfer_min */
  min_micros: Micro
  /** 平台随时转单日上限（手动、自动合计） */
  platform_daily_max_micros: Micro
  cash_micros: Micro
  last_run_at: ISOTime | null
  last_result: AutoTransferResult | null
  last_message: string | null
  last_transfer_no: string | null
  /** 现在手动转入也不能转的原因（欠款、冻结、实名失效等） */
  transfer_blocked?: string
  updated_at: ISOTime | null
}

export interface PutAutoTransferReq {
  enabled: boolean
  threshold_micros: Micro
  amount_micros: Micro
  daily_max_micros: Micro
}

export const getAutoTransfer = (opts?: RequestOptions) => http.get<AutoTransferRule>('/console/wallet/income-auto-transfer', opts)
/** 开启时平台未开放或未开通卖出能力 409 conflict；金额不合规 400 invalid_request（message 为中文原因） */
export const putAutoTransfer = (body: PutAutoTransferReq, opts?: RequestOptions) =>
  http.put<AutoTransferRule>('/console/wallet/income-auto-transfer', body, opts)
