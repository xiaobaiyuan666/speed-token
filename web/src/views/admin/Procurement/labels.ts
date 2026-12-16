/**
 * 管理端「平台采购」页面组共用的文案、颜色与小算法（只给 views/admin/Procurement*.vue 与本目录用）。
 * 状态名按状态机；颜色沿用 （进行中蓝、待处理橙、完成绿、终止红、关闭灰）。
 */
import type { LabelMap } from '../admin2/helpers'
import type {
  POLedgerKind,
  POPaymentKind,
  POPaymentTerms,
  POStatus,
  POUnusedPolicy,
  Prices4,
  SupplierType,
} from '@/api/admin/procurement'
import { microToUnitPrice } from '@/utils/format'

export const PO_STATUS: LabelMap = {
  draft: { label: '草稿', color: 'gray' },
  approving: { label: '待审批', color: 'orange' },
  supplier_confirming: { label: '待供应商确认', color: 'orange' },
  paying: { label: '待付款', color: 'orange' },
  going_live: { label: '上线验真', color: 'blue' },
  active: { label: '执行中', color: 'green' },
  exhausted: { label: '已用完暂停', color: 'red' },
  settling: { label: '到期结清', color: 'blue' },
  closed: { label: '已关闭', color: 'gray' },
  terminated: { label: '已终止', color: 'red' },
  canceled: { label: '已取消', color: 'gray' },
}
export const PO_STATUS_ORDER: POStatus[] = [
  'draft',
  'approving',
  'supplier_confirming',
  'paying',
  'going_live',
  'active',
  'exhausted',
  'settling',
  'closed',
  'terminated',
  'canceled',
]
export const poStatusLabel = (s: string | null | undefined) => (s ? PO_STATUS[s]?.label ?? s : '—')

export const PAYMENT_TERMS: Record<POPaymentTerms, string> = {
  prepay_full: 'A 全额预付',
  prepay_tranche: 'B 分批预付',
  postpay_monthly: 'C 后付月结',
}
export const PAYMENT_TERMS_HINT: Record<POPaymentTerms, string> = {
  prepay_full: '签约后一次付清',
  prepay_tranche: '分批预付，消耗达触发比例时生成下一批',
  postpay_monthly: '按月对账后付款',
}

export const SUPPLIER_TYPE: Record<SupplierType, string> = { vendor: '原厂', cloud: '云厂商', service_provider: '服务商' }

export const UNUSED_POLICY: Record<POUnusedPolicy, string> = {
  extend_then_refund: '顺延一次再退还',
  refund: '到期直接退还',
  forfeit: '到期作废',
}

export const PAY_KIND: Record<POPaymentKind, string> = { prepay: '预付', refund: '退还未用预付', payable_settle: '结清应付' }

export const PAY_STATUS: LabelMap = {
  planned: { label: '计划中', color: 'gray' },
  due: { label: '待付款', color: 'orange' },
  pending_review: { label: '待复核', color: 'orange' },
  done: { label: '已完成', color: 'green' },
  failed: { label: '登记失败', color: 'red' },
  canceled: { label: '已取消', color: 'gray' },
}

export const LEDGER_KIND: Record<POLedgerKind, string> = {
  prepay: '预付到账',
  consume: '调用抵扣',
  payable: '记应付',
  overshoot: '超额使用（记应付）',
  offset: '到账抵扣应付',
  refund: '退还未用预付',
  payable_settle: '应付结清',
  extend: '到期顺延',
  forfeit: '到期作废',
  refund_excess: '多退部分转应付',
}

export const EVENT_ACTION: Record<string, string> = {
  created: '创建草稿',
  updated: '修改草稿',
  submitted: '提交审批',
  reviewed: '财务复核通过',
  approved: '审批通过，发给供应商',
  returned: '退回修改',
  supplier_confirmed: '供应商确认并签署',
  supplier_rejected: '供应商拒绝',
  confirm_timeout: '供应商超时未确认',
  canceled: '取消',
  payment_registered: '登记付款',
  payment_failed: '付款登记失败',
  approval_note: '审批意见',
  payment_review_rejected: '付款复核驳回',
  prepay_paid: '预付到账',
  going_live: '进入上线验真',
  listing_created: '生成平台采购挂牌',
  activated: '挂牌上线，开始执行',
  exhausted: '预付用完，挂牌暂停',
  resumed: '恢复执行',
  tranche_due: '下一批预付到期',
  overage_changed: '修改超额设置',
  top_up_requested: '申请追加预付',
  top_up_approved: '追加预付审批通过',
  top_up_rejected: '追加预付被驳回',
  payable_settlement_created: '新建应付结清批次',
  payable_settled: '应付结清',
  sale_price_requested: '发起售价调整',
  sale_price_approved: '售价调整复核通过',
  sale_price_rejected: '售价调整被驳回',
  expired: '到期',
  extended: '到期顺延',
  refund_received: '未用预付退还到账',
  closed: '关闭',
  reopened: '补录调用费用，重新打开待结清',
  terminated: '终止',
  // 提交即发出、发起即生效后补记到时间线的内部动作
  precheck_acked: '已知悉系统预检提示后提交',
  related_note: '关联采购提交说明',
  override_note: '售价下限豁免提交说明',
  deduction_manual: '扣款转财务确认（原因见备注）',
  statement_invoice_reminded: '提醒供应商开票',
  statement_payment_manual: '付款批次未自动生成（原因见备注）',
}
export const eventLabel = (a: string) => EVENT_ACTION[a] ?? a

export const DATA_RETENTION: Record<string, string> = { none: '不留存', temporary: '临时留存', stored: '长期留存' }
export const DATA_REGION: Record<string, string> = { domestic: '境内', overseas: '境外' }

/** 采购单的默认质量条款和响应时限。 */
export const DEFAULT_QUALITY_TERMS =
  '服务质量：近 7 天成功率不低于 99%，首字延迟与平台验真基线一致；模型一致性、计量偏差以平台验真与抽检为准。\n' +
  '故障响应：4 小时内响应，24 小时内给出方案，72 小时内修复。\n' +
  '质量扣款与追偿按《平台采购协议》执行。'

/** 综合单价（3 × 输入 + 输出），与后端参考价折扣同口径，只用来估算 */
export const blend = (p: Prices4 | null | undefined) => (p ? 3 * p.in_micros_per_m + p.out_micros_per_m : 0)

export function prices4Text(p: Prices4 | null | undefined): string {
  if (!p) return '—'
  return `${microToUnitPrice(p.in_micros_per_m)} / ${microToUnitPrice(p.out_micros_per_m)}`
}
export function prices4Full(p: Prices4 | null | undefined): string {
  if (!p) return '—'
  return `输入 ${microToUnitPrice(p.in_micros_per_m)}、输出 ${microToUnitPrice(p.out_micros_per_m)}、缓存读 ${microToUnitPrice(
    p.cache_read_micros_per_m,
  )}、缓存写 ${microToUnitPrice(p.cache_write_micros_per_m)}`
}

/** 单价输入（元 / 百万 token，最多 4 位小数）→ 微元；不合法返回 null */
export function unitPriceToMicros(v: string | number | null | undefined): number | null {
  if (v === null || v === undefined || v === '') return null
  const s = String(v).trim()
  if (!/^\d+(\.\d{0,4})?$/.test(s)) return null
  const [i, f = ''] = s.split('.')
  const n = Number(i) * 1_000_000 + Number((f + '0000').slice(0, 4)) * 100
  return Number.isSafeInteger(n) ? n : null
}
/** 微元 → 输入框里的元字符串（去掉多余 0） */
export function microsToUnitInput(v: number | null | undefined): string {
  if (v === null || v === undefined) return ''
  const s = (v / 1_000_000).toFixed(4)
  return s.replace(/\.?0+$/, '')
}
/** 金额（元，精确到分）→ 微元 */
export function yuanFenToMicros(v: string | number | null | undefined): number | null {
  if (v === null || v === undefined || v === '') return null
  const s = String(v).trim().replace(/,/g, '')
  if (!/^\d+(\.\d{0,2})?$/.test(s)) return null
  const [i, f = ''] = s.split('.')
  const n = Number(i) * 1_000_000 + Number((f + '00').slice(0, 2)) * 10_000
  return Number.isSafeInteger(n) ? n : null
}
export function microsToYuanInput(v: number | null | undefined): string {
  if (v === null || v === undefined) return ''
  return (v / 1_000_000).toFixed(2).replace(/\.00$/, '')
}

/** 后端阈值默认值（系统设置可改，以后端校验为准，这里只做页面提示） */
export const PO_REVIEW_THRESHOLD = 50_000_000_000 // 预付总额超 5 万元须超管审批
export const PO_PAYMENT_REVIEW_THRESHOLD = 50_000_000_000 // 单笔付款登记超 5 万元须复核
export const PO_PREPAY_CAP = 200_000_000_000 // 未消耗预付上限 20 万元
export const PO_PREPAY_DAYS = 30 // 不超过近 30 天日均成交 × 30 天
export const PO_PREPAY_NEW_CAP = 10_000_000_000 // 没有成交的新供应商首单 1 万元

/* ================= 第二步================= */

/** 付款批次类型（含第二步）；用 PAY_KIND2[kind] ?? kind 取 */
export const PAY_KIND2: Record<string, string> = {
  ...PAY_KIND,
  deposit_in: '收取履约保证金',
  deposit_refund: '退还履约保证金',
  recovery: '追偿收款',
}
/** 资金方向是「供应商 → 平台」的批次（登记的是到账） */
export const PAY_INCOMING = new Set(['refund', 'deposit_in', 'recovery'])
const INCOMING_STATUS: LabelMap = {
  ...PAY_STATUS,
  due: { ...PAY_STATUS.due, label: '待到账' },
}
export const paymentStatusMap = (kind: string) => PAY_INCOMING.has(kind) ? INCOMING_STATUS : PAY_STATUS
export const payKindLabel = (k: string | null | undefined) => (k ? PAY_KIND2[k] ?? k : '—')

export const LEDGER_KIND2: Record<string, string> = {
  ...LEDGER_KIND,
  deduct_prepay: '质量扣款（从预付余额扣）',
  deduct_payable: '质量扣款（冲抵应付）',
  round_off: '尾差抹零',
  stmt_recovery: '对账单负净额转追偿（+应付）',
  recovery_credit: '已收回追偿抵入重出新单（+应付）',
  refund_overdue: '退还逾期，转为追偿（−预付余额）',
}

export const EVENT_ACTION2: Record<string, string> = {
  deduction_created: '发起质量扣款',
  deduction_reviewed: '扣款财务复核',
  deduction_manual: '扣款转财务确认',
  deduction_rejected: '扣款被驳回',
  deduction_notified: '扣款已通知供应商（申辩期）',
  deduction_appealed: '供应商申辩',
  deduction_withdrawn: '扣款撤销',
  deduction_discarded: '扣款撤销（未通知供应商）',
  deduction_effective: '扣款生效',
  recovery_hold_offset: '以暂挂收入抵扣追偿',
  recovery_received: '追偿收款到账',
  deposit_required: '要求履约保证金',
  deposit_received: '履约保证金到账',
  deposit_used: '履约保证金抵扣追偿',
  deposit_refund_due: '生成保证金退还批次',
  deposit_refunded: '履约保证金已退还',
  statement_generated: '生成采购对账单',
  statement_confirmed: '对账单确认',
  statement_disputed: '供应商对账单异议',
  statement_maintained: '对账单维持原单',
  statement_reissued: '对账单作废重出',
  statement_merged: '期末对账单合并补录明细',
  statement_invoiced: '登记发票',
  statement_invoice_uploaded: '供应商上传发票',
  statement_invoice_rejected: '驳回供应商发票',
  statement_invoice_withdrawn: '供应商撤回发票',
  statement_payment_created: '对账单生成付款批次',
  statement_to_recovery: '对账单负净额转追偿',
  statement_recovery_withdrawn: '对账单重出，撤回已转的追偿',
  statement_rechained: '后续对账单重新生成',
  legacy_negative_fix: '系统数据修正',
  grade_reviewed: '等级复核',
  terminate_suggested: '建议发起终止',
  tranche_held: '下一批按等级系数暂缓',
  extend_skipped: '等级观察或暂停，不予顺延',
  related_note: '提交说明（关联）',
  override_note: '提交说明（售价下限豁免）',
  statement_invoice_reminded: '提醒供应商开票',
  statement_payment_manual: '付款批次未自动生成',
  tail_round_off: '尾差抹零（不足一分）',
  legacy_tail_fix: '系统数据修正',
  refund_deadline: '设定退款到账期限',
  refund_overdue: '退还逾期，转为追偿',
  recovery_overdue: '追偿逾期，开始自动抵扣',
}
export const eventLabel2 = (a: string) => EVENT_ACTION2[a] ?? EVENT_ACTION[a] ?? a

export const DED_RULE: Record<string, string> = {
  availability: '可用性不达标',
  response: '故障响应超时',
  substitution: '掉包 / 降级',
  other: '其他约定',
  statement: '对账单负净额转追偿',
  refund_overdue: '退款逾期转追偿',
}
/** 系统生成、不能手工发起的规则（对账单负净额、退款逾期） */
export const DED_RULE_SYSTEM = new Set(['statement', 'refund_overdue'])
/** 运营能手工发起的规则 */
export const DED_RULE_MANUAL: Record<string, string> = Object.fromEntries(Object.entries(DED_RULE).filter(([k]) => !DED_RULE_SYSTEM.has(k)))
export const DED_RULE_HINT: Record<string, string> = {
  availability: '认定时段实测可用率低于目标，每低一档扣时段采购成本的一定比例，有封顶',
  response: '响应、给方案、修复三档时限，每超一档扣故障前若干天采购成本的一定比例，可叠加',
  substitution: '验真、抽检认定掉包或降级：认定时段的采购成本全额扣回（另可加罚）',
  other: '合同里其他约定，金额手填（要附证据）',
  statement: '系统生成：对账单净额为负时转为追偿应收',
  refund_overdue: '系统生成：退还未用预付过了到账期限仍未到账，这笔未用预付转成追偿应收；不能手工发起、不能申辩',
}
export const DED_STATUS: LabelMap = {
  pending_review: { label: '待财务复核', color: 'orange' },
  pending_super: { label: '待超管审批', color: 'orange' },
  notified: { label: '申辩期内', color: 'blue' },
  appealed: { label: '已申辩待裁定', color: 'orange' },
  effective: { label: '已生效', color: 'green' },
  rejected: { label: '已驳回', color: 'gray' },
  withdrawn: { label: '已撤销', color: 'gray' },
}
export const DED_OPEN = ['pending_review', 'pending_super', 'notified', 'appealed']
export const RECOVERY_KIND: Record<string, string> = {
  receivable: '记追偿应收',
  cash: '供应商付款收回',
  deposit: '履约保证金抵扣',
  hold_offset: '开放市场暂挂收入抵扣',
  round_off: '尾差抹零（不足一分）',
  withdrawn: '对账单作废重出，撤回未收回部分',
}
export const BREACH: Record<string, string> = { respond: '响应超时', plan: '方案超时', fix: '修复超时' }

export const STMT_STATUS: LabelMap = {
  pending_confirm: { label: '待供应商确认', color: 'orange' },
  confirmed: { label: '已确认待开票', color: 'blue' },
  disputed: { label: '有异议', color: 'red' },
  invoiced: { label: '已登记发票', color: 'blue' },
  paid: { label: '已付款', color: 'green' },
  voided: { label: '已作废', color: 'gray' },
}

/** 等级系数默认值（系统设置 po_grade_cap_factor_*，以后端返回的 prepay_cap_factor_ppm 为准） */
export const GRADE_CAP_FACTOR: Record<string, number> = { preferred: 2_000_000, normal: 1_000_000, watch: 500_000, suspended: 0 }
export const GRADE_HINT: Record<string, string> = {
  preferred: '优选：预付上限 ×2',
  normal: '正常：预付上限 ×1',
  watch: '观察：预付上限 ×0.5；提交、追加预付、到期顺延前要运营写复核意见',
  suspended: '暂停：预付上限为 0，平台采购挂牌已暂停，请发起终止流程',
}

/** 保证金默认规则（系统设置 po_deposit_*，以后端算出的 deposit_required 为准） */
export const PO_DEPOSIT_FULL_THRESHOLD = 50_000_000_000 // 全额预付超 5 万元
export const PO_DEPOSIT_RATIO_PPM = 200_000 // 预付额 20%
export const PO_DEDUCTION_SUPER_THRESHOLD = 50_000_000_000 // 扣款超 5 万元须超管

/** ppm → 输入框百分数（最多 4 位小数）；百分数 → ppm */
export const ppmToPctInput = (v: number | null | undefined) => (v === null || v === undefined ? undefined : v / 10_000)
export const pctToPpm = (v: number | null | undefined) => (v === null || v === undefined || !Number.isFinite(v) ? null : Math.round(v * 10_000))
/** ppm → 「12.5%」 */
export const ppmPct = (v: number | null | undefined) => (v === null || v === undefined ? '—' : `${Number((v / 10_000).toFixed(4))}%`)
/** 折扣 ppm → 「85 折」式的文字（850000 → 85%） */
export const discountText = (v: number | null | undefined) => (v === null || v === undefined ? '—' : `参考价 × ${ppmPct(v)}`)
export const breachText = (list: string[] | null | undefined) => (list ?? []).map((b) => BREACH[b] ?? b).join('、')
