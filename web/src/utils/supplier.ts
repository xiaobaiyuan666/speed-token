/**
 * 平台供应商入驻与供应商上传发票的文案与颜色，卖家中心「平台供应商」、采购对账单与管理端「供应商入驻」共用。
 * 颜色用 theme.css 的 st-tag 变体。
 */
import type { TagColor } from './status'
import type { POInvoiceStatus, POInvoiceVerify, QualKind, SupplierAppKind, SupplierAppStatus } from '@/api/console/sell-supplier'
import type { POPaymentTerms, SupplierType } from '@/api/console/sell-purchase-orders'

type LabelMap = Record<string, { label: string; color: TagColor }>

/** 卖家视角的状态文案 */
export const APP_STATUS: Record<SupplierAppStatus, { label: string; color: 'gray' | 'orange' | 'green' | 'red' | 'blue' }> = {
  draft: { label: '草稿', color: 'gray' },
  pending_initial: { label: '待运营初审', color: 'orange' },
  pending_review: { label: '待财务复核', color: 'orange' },
  returned: { label: '退回补充', color: 'red' },
  approved: { label: '已通过', color: 'green' },
  rejected: { label: '已驳回', color: 'red' },
  discarded: { label: '已放弃', color: 'gray' },
}
export const APP_STATUS_MAP: LabelMap = APP_STATUS

export const APP_KIND: Record<SupplierAppKind, string> = { onboard: '入驻申请', change: '资料变更' }

export const SUPPLIER_TYPE_TEXT: Record<SupplierType, string> = { vendor: '原厂', cloud: '云厂商', service_provider: '服务商' }

/** 付款方式（顺序 = 生成采购单草稿时的优先顺序，默认后付月结） */
export const TERMS_OPTIONS: { value: POPaymentTerms; label: string; hint: string }[] = [
  { value: 'postpay_monthly', label: '后付月结', hint: '按月对账，开具增值税专用发票后付款' },
  { value: 'prepay_tranche', label: '分批预付', hint: '平台分批预付，消耗达 80% 时支付下一批' },
  { value: 'prepay_full', label: '全额预付', hint: '平台一次付清，按用量抵扣' },
]
export const TERMS_TEXT: Record<POPaymentTerms, string> = { postpay_monthly: '后付月结', prepay_tranche: '分批预付', prepay_full: '全额预付' }

/**
 * 开票税率（增值税法第 10 条）：模型调用属于「信息技术服务」6%；小规模纳税人征收率 3%（减按 1%）；免税 0。
 * 9%、13% 只适用于运输、基础电信、货物等，模型调用一般不适用：仍可选，但转人工复核（与后端 procurement.TaxRatesReview 一致）。
 */
export const TAX_OPTIONS = [
  { value: 60_000, label: '6%（信息技术服务）' },
  { value: 30_000, label: '3%（小规模纳税人）' },
  { value: 10_000, label: '1%（小规模纳税人减按）' },
  { value: 0, label: '免税' },
  { value: 90_000, label: '9%' },
  { value: 130_000, label: '13%' },
]
/** 采购发票常规税率（ppm） */
export const TAX_RATE_STANDARD = new Set([0, 10_000, 30_000, 60_000])
/** 要转人工复核的税率（ppm） */
export const TAX_RATE_REVIEW = new Set([90_000, 130_000])
/** 能登记的税率（常规 + 转人工复核） */
export const TAX_RATE_ALLOWED = new Set([...TAX_RATE_STANDARD, ...TAX_RATE_REVIEW])

export const QUAL_KIND: Record<QualKind, string> = { business_license: '营业执照', legal_id: '法人证件', other: '其他证明' }

/** 申请时间线动作 */
export const APP_ACTION: Record<string, string> = {
  created: '新建草稿',
  submitted: '提交申请',
  withdrawn: '撤回到草稿',
  discarded: '放弃申请',
  initial_passed: '运营初审通过，转财务复核',
  returned: '退回补充材料',
  rejected: '驳回',
  approved: '财务复核通过',
  po_drafted: '平台生成采购单草稿',
}

/** 当前进度（步骤条用）：填写 → 运营初审 → 财务复核 → 已入驻 → 签采购单 */
export function appStep(s: SupplierAppStatus | null | undefined): number {
  switch (s) {
    case 'pending_initial':
      return 2
    case 'pending_review':
      return 3
    case 'approved':
      return 4
    default:
      return 1
  }
}

export const INVOICE_STATUS: Record<POInvoiceStatus, { label: string; color: 'gray' | 'orange' | 'green' | 'red' }> = {
  pending: { label: '待财务核对', color: 'orange' },
  accepted: { label: '已确认', color: 'green' },
  rejected: { label: '已驳回', color: 'red' },
  withdrawn: { label: '已撤回', color: 'gray' },
}
export const INVOICE_STATUS_MAP: LabelMap = INVOICE_STATUS
export const INVOICE_VERIFY: Record<POInvoiceVerify, { label: string; color: 'gray' | 'orange' | 'green' | 'red' }> = {
  pending: { label: '待查验', color: 'gray' },
  matched: { label: '查验一致', color: 'green' },
  mismatched: { label: '查验不符', color: 'red' },
  failed: { label: '查验失败', color: 'orange' },
  invalid: { label: '发票无效', color: 'red' },
  /** 真票、金额一致，但没有供应商档案或没设平台开票信息，开票方或购买方没比 */
  unchecked: { label: '需人工核对', color: 'orange' },
}
export const INVOICE_VERIFY_MAP: LabelMap = INVOICE_VERIFY

/** 元（字符串，最多 4 位小数）→ 微元 / 百万 token；非法返回 null */
export function unitYuanToMicros(s: string): number | null {
  const m = /^(\d+)(?:\.(\d{0,4}))?$/.exec(s.trim())
  if (!m) return null
  return Number(m[1]) * 1_000_000 + Number((m[2] ?? '').padEnd(6, '0') || '0')
}
/** 元（字符串，最多 2 位小数）→ 微元；非法返回 null */
export function fenYuanToMicros(s: string): number | null {
  const m = /^(\d+)(?:\.(\d{0,2}))?$/.exec(s.trim().replace(/,/g, ''))
  if (!m) return null
  return Number(m[1]) * 1_000_000 + Number((m[2] ?? '').padEnd(6, '0') || '0')
}
/** 微元 → 元输入串（去掉多余的 0） */
export function microsToInput(v: number | null | undefined, digits = 4): string {
  if (v === null || v === undefined) return ''
  return (v / 1_000_000).toFixed(digits).replace(/\.?0+$/, '')
}
