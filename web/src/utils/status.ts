/**
 * 状态标签对照表：状态码 → 界面文案 + 颜色。
 * 状态码与迁移以为准，文案与颜色以为准。
 * StatusTag 组件读这里；筛选下拉也可以用 statusOptions() 生成选项，保证全站一致。
 */

export type TagColor = 'gray' | 'orange' | 'green' | 'red' | 'blue'

export interface StatusDef {
  label: string
  color: TagColor
  /** 里的名字（与界面文案不同时注明） */
  ruleName?: string
}

/** 挂牌 7 态（listings.status） */
export const LISTING_STATUS = {
  DRAFT: { label: '草稿', color: 'gray' },
  VERIFYING: { label: '审核中·验真中', color: 'orange', ruleName: '验真中' },
  PENDING_REVIEW: { label: '审核中·待人工审核', color: 'orange', ruleName: '待审核' },
  LISTED: { label: '已上架', color: 'green' },
  REJECTED: { label: '已驳回', color: 'red' },
  PAUSED: { label: '已暂停', color: 'gray' },
  DELISTED: { label: '已下架', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type ListingStatus = keyof typeof LISTING_STATUS

/** 挂牌暂停原因（末表；listings.pause_reason）。PAUSED 标签后跟这段文字。 */
export const PAUSE_REASON = {
  seller: '卖家暂停',
  unavailable: '系统暂停：连通失败',
  upstream_auth: '系统暂停：上游鉴权失败',
  low_success: '系统暂停：成功率过低',
  fingerprint: '系统暂停：模型一致性复核中',
  metering: '系统暂停：计量偏差复核中',
  overhead: '系统暂停：附加提示词变大，运营复核中',
  address: '系统暂停：接口地址异常',
  reconcile: '系统暂停：对账异常',
  idle: '系统暂停：长期无调用',
  price_cap: '系统暂停：挂牌价超出限价',
  seller_frozen: '卖出能力已冻结',
  account_disabled: '账号已禁用',
  operator: '运营暂停',
  po_exclusive: '独家平台采购期间暂停，采购单结束后自动恢复',
  po_exhausted: '平台采购预付已用完',
  po_supplier: '平台采购挂牌暂停（供应商卖出能力冻结）',
  upstream_cost: '系统暂停：售价低于上游成本', // 上游成本高于净收入（亏损时暂停挂牌）；买家侧另显示「卖家调价中，暂停服务」（seller-group.ts）
} as const
export type PauseReason = keyof typeof PAUSE_REASON

/** 验真状态（listings.verify_status，报价表展示） */
export const VERIFY_STATUS = {
  verified: { label: '已验真', color: 'green' },
  rechecking: { label: '复验中', color: 'orange' },
  suspended: { label: '已暂停', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type VerifyStatus = keyof typeof VERIFY_STATUS

/** 充值订单 7 态——管理端标签 */
export const RECHARGE_STATUS_ADMIN = {
  PENDING: { label: '待支付', color: 'orange' },
  PAID: { label: '已支付', color: 'green' },
  CLOSED: { label: '已关闭', color: 'gray' },
  ABNORMAL: { label: '异常待处理', color: 'red' },
  REFUNDING: { label: '退款中', color: 'orange' },
  PART_REFUNDED: { label: '部分退款', color: 'gray' },
  REFUNDED: { label: '已退款', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type RechargeStatus = keyof typeof RECHARGE_STATUS_ADMIN

/**
 * 充值订单——用户侧标签（7 态合并为 5 个标签）。
 * ABNORMAL 沿用进入异常前的标签（由 StatusTag 的 prevStatus 决定），附灰字「支付结果核对中」；
 * PART_REFUNDED 显示「已退款」，并由调用方另显示已退金额。
 */
export const RECHARGE_STATUS_USER = {
  PENDING: { label: '待支付', color: 'orange' },
  PAID: { label: '已支付', color: 'green' },
  CLOSED: { label: '已关闭', color: 'gray' },
  ABNORMAL: { label: '待支付', color: 'orange' },
  REFUNDING: { label: '退款中', color: 'orange' },
  PART_REFUNDED: { label: '已退款', color: 'gray' },
  REFUNDED: { label: '已退款', color: 'gray' },
} as const satisfies Record<RechargeStatus, StatusDef>

/** 对账单 */
export const STATEMENT_STATUS = {
  PENDING_CONFIRM: { label: '待确认', color: 'orange' },
  CONFIRMED: { label: '已确认', color: 'blue' },
  LOCKED: { label: '已锁定', color: 'blue' },
  PAID: { label: '已结清', color: 'green' },
  DISPUTED: { label: '有异议', color: 'red' },
} as const satisfies Record<string, StatusDef>
export type StatementStatus = keyof typeof STATEMENT_STATUS

/** 结算申请 7 态 */
export const SETTLEMENT_STATUS = {
  INVOICE_PENDING: { label: '待开票', color: 'orange' },
  REVIEWING: { label: '待审核', color: 'orange' },
  APPROVED: { label: '待付款', color: 'blue' },
  DONE: { label: '已付款', color: 'green' },
  REJECTED: { label: '已驳回', color: 'red' },
  FAILED: { label: '付款失败', color: 'red' },
  CANCELED: { label: '已取消', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type SettlementStatus = keyof typeof SETTLEMENT_STATUS

/** 争议 7 态 */
export const DISPUTE_STATUS = {
  OPEN: { label: '待初筛', color: 'orange' },
  SELLER_REPLY: { label: '待卖家回应', color: 'orange' },
  ARBITRATING: { label: '待裁决', color: 'orange' },
  REJECTED: { label: '已驳回', color: 'gray' },
  PARTIAL_REFUND: { label: '部分退款', color: 'green' },
  FULL_REFUND: { label: '全额退款', color: 'green' },
  WITHDRAWN: { label: '已撤回', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type DisputeStatus = keyof typeof DISPUTE_STATUS

/** 实名认证（identity_verifications.status）。NONE 是前端补的「无记录」。 */
export const KYC_STATUS = {
  NONE: { label: '未实名', color: 'gray' },
  PENDING: { label: '审核中', color: 'orange' },
  NEED_MORE: { label: '待补充', color: 'orange' },
  APPROVED: { label: '已实名', color: 'green', ruleName: '已通过' },
  REJECTED: { label: '已驳回', color: 'red' },
  EXPIRED: { label: '已失效', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type KycStatus = keyof typeof KYC_STATUS

/** users.kyc_type：0 未实名、1 个人、2 企业 */
export const KYC_TYPE_LABEL: Record<0 | 1 | 2, string> = { 0: '未实名', 1: '个人', 2: '企业' }
/** 后端 JSON 是英文码 none / individual / enterprise；数字形式保留兼容 */
export type KycType = 0 | 1 | 2 | 'none' | 'individual' | 'enterprise'
/** kyc_type（数字或英文码）→ 0 / 1 / 2 */
export function kycTypeNum(t: KycType | string | null | undefined): 0 | 1 | 2 {
  if (t === 2 || t === 'enterprise') return 2
  if (t === 1 || t === 'individual' || t === 'personal') return 1
  return 0
}
export const kycTypeLabel = (t: KycType | string | null | undefined) => KYC_TYPE_LABEL[kycTypeNum(t)]

/** 卖出能力（seller_profiles.status） */
export const SELL_ABILITY_STATUS = {
  NONE: { label: '未开通', color: 'gray', ruleName: '未申请' },
  REVIEWING: { label: '审核中', color: 'orange' },
  APPROVED: { label: '已开通', color: 'green', ruleName: '已通过' },
  REJECTED: { label: '已驳回', color: 'red' },
  FROZEN: { label: '已冻结', color: 'red' },
  EXITING: { label: '退出中', color: 'gray' },
  EXITED: { label: '已退出', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type SellAbilityStatus = keyof typeof SELL_ABILITY_STATUS

/** 收款账户（payout_accounts.status）。接口使用英文状态码。 */
export const PAYOUT_ACCOUNT_STATUS = {
  PENDING: { label: '待验证', color: 'orange' },
  VERIFIED: { label: '已验证', color: 'green' },
  FAILED: { label: '验证失败', color: 'red' },
  DISABLED: { label: '已停用', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type PayoutAccountStatus = keyof typeof PAYOUT_ACCOUNT_STATUS

/** 卖出收入流水派生标签（由 settlement_entries 的 status、hold_flags、statement_id 推导，不是状态机） */
export const INCOME_ENTRY_LABEL = {
  holding: { label: '待结算·观察期中', color: 'orange' },
  available: { label: '可用', color: 'blue' },
  transferred: { label: '已转入余额', color: 'gray' },
  in_statement: { label: '已出对账单', color: 'gray' },
  settled: { label: '已结清', color: 'green' },
  on_hold: { label: '暂停结算·人工复核', color: 'red' },
  reversed: { label: '已冲正', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type IncomeEntryLabel = keyof typeof INCOME_ENTRY_LABEL

/** 调用计费状态（用量明细、卖出明细） */
export const BILLING_STATUS = {
  billed: { label: '已计费', color: 'green' },
  billed_estimated: { label: '已计费·估算', color: 'orange' },
  billed_platform: { label: '已计费·按平台计数', color: 'orange' },
  failed: { label: '未计费·失败', color: 'gray' },
  blocked: { label: '未计费·拦截', color: 'gray' },
} as const satisfies Record<string, StatusDef>
export type BillingStatus = keyof typeof BILLING_STATUS

export const STATUS_MAPS = {
  listing: LISTING_STATUS,
  verify: VERIFY_STATUS,
  recharge: RECHARGE_STATUS_USER,
  rechargeAdmin: RECHARGE_STATUS_ADMIN,
  statement: STATEMENT_STATUS,
  settlement: SETTLEMENT_STATUS,
  dispute: DISPUTE_STATUS,
  kyc: KYC_STATUS,
  sellAbility: SELL_ABILITY_STATUS,
  payoutAccount: PAYOUT_ACCOUNT_STATUS,
  incomeEntry: INCOME_ENTRY_LABEL,
  billing: BILLING_STATUS,
} as const
export type StatusKind = keyof typeof STATUS_MAPS

export function getStatusDef(kind: StatusKind, value: string | null | undefined): StatusDef | undefined {
  if (!value) return undefined
  const map = STATUS_MAPS[kind] as Record<string, StatusDef>
  // 后端状态码是小写英文码（"approved"），这里的键多为大写：两种都认
  return map[value] ?? map[value.toUpperCase()] ?? map[value.toLowerCase()]
}

/** 生成筛选下拉选项：[{ label, value }]。用户侧充值订单合并后有重复文案，按文案去重。 */
export function statusOptions(kind: StatusKind): { label: string; value: string }[] {
  const seen = new Set<string>()
  const out: { label: string; value: string }[] = []
  for (const [value, def] of Object.entries(STATUS_MAPS[kind] as Record<string, StatusDef>)) {
    if (seen.has(def.label)) continue
    seen.add(def.label)
    out.push({ label: def.label, value })
  }
  return out
}
