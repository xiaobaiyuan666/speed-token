/**
 * 卖家中心「平台供应商」（照词元所「申报 → 平台审核 → 签约」）。
 * 字段以后端为准：server/internal/procurement/supplier.go、supplier_invoice.go。
 * 读接口登录即可；写接口要求卖出能力正常（否则 403，带后端中文原因）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, Ppm } from '../types'
import type { POPaymentTerms, POStatus, Prices4, SupplierType } from './sell-purchase-orders'

export type SupplierAppStatus = 'draft' | 'pending_initial' | 'pending_review' | 'returned' | 'approved' | 'rejected' | 'discarded'
export type SupplierAppKind = 'onboard' | 'change'
export type QualKind = 'business_license' | 'legal_id' | 'other'
export type PriceMode = 'fixed' | 'ref_discount'

export interface AppLine {
  listing_id: ID
  rpm: number
  tpm: number
  /** 日量承诺（百万 token / 天），0 = 不承诺 */
  daily_m_tokens: number
  price_mode: PriceMode
  cost_in_micros_per_m: MicroPerMTok
  cost_out_micros_per_m: MicroPerMTok
  cost_cache_read_micros_per_m: MicroPerMTok | null
  cost_cache_write_micros_per_m: MicroPerMTok | null
  /** 参考价折扣（85 折 = 850000） */
  discount_ppm: Ppm | null
  note: string
}
export interface AppLineView extends AppLine {
  model_code: string
  short_code: string
  asset_name: string
  listing_status: string
  verified: boolean
  rpm_limit: number
  tpm_limit: number
  /** 引用的挂牌已不可用时的说明 */
  problem?: string
  /** 参考价折扣按当前参考价试算的采购价 */
  cost_preview?: Prices4
}
export interface AppFile {
  key: string
  kind: QualKind
  name: string
}
export interface AppFileView extends AppFile {
  preview_url: string
  /** 管理端：当前角色不能查看（法人证件对财务） */
  restricted?: boolean
}
export interface AppContact {
  name: string
  role: string
  phone: string
  email: string
  primary: boolean
}
export interface AppForm {
  supplier_type: SupplierType | null
  intro: string
  lines: AppLine[]
  payment_terms: POPaymentTerms[]
  tax_rate_ppm: Ppm | null
  qual_files: AppFile[]
  contacts: AppContact[]
}
export interface AppEvent {
  action: string
  from_status: SupplierAppStatus | null
  to_status: SupplierAppStatus | null
  actor_type: string
  actor?: ID | null
  note: string | null
  created_at: ISOTime
}
export interface SupplierApp {
  /** 选了 9%、13% 时的人工复核提示 */
  tax_rate_review?: string
  id: ID
  app_no: string
  supplier: { id: ID; display_name: string }
  kind: SupplierAppKind
  status: SupplierAppStatus
  supplier_type: SupplierType | null
  intro: string
  lines: AppLineView[]
  payment_terms: POPaymentTerms[]
  tax_rate_ppm: Ppm | null
  qual_files: AppFileView[]
  contacts: AppContact[]
  company_name: string | null
  uscc_tail: string | null
  submitted_at: ISOTime | null
  initial_by?: ID | null
  initial_at: ISOTime | null
  initial_note: string | null
  review_by?: ID | null
  review_at: ISOTime | null
  review_note: string | null
  return_reason: string | null
  reject_reason: string | null
  return_count: number
  profile_version: number | null
  /** 待初审 / 待复核超过 3 个工作日 */
  overdue: boolean
  due_at: ISOTime | null
  /** 是当前档案对应的申请（管理端能据此生成采购单草稿） */
  current: boolean
  purchase_orders: { id: ID; po_no: string; status: POStatus }[]
  events: AppEvent[]
  agreement_note: string
  /** 只改联系人的资料变更由系统直接生效（管理端显示「系统自动」） */
  auto_rule?: string | null
  created_at: ISOTime
  updated_at: ISOTime
}
export interface SupplierAppBrief {
  id: ID
  app_no: string
  supplier: { id: ID; display_name: string }
  company_name: string | null
  kind: SupplierAppKind
  status: SupplierAppStatus
  models: string[]
  payment_terms: POPaymentTerms[]
  submitted_at: ISOTime | null
  return_count: number
  overdue: boolean
  due_at: ISOTime | null
  initial_by?: ID | null
  /** 退回补充的原因（状态为退回补充时） */
  return_reason: string | null
  /** 驳回理由（状态为已驳回时） */
  reject_reason: string | null
  updated_at: ISOTime
}
export interface SupplierProfile {
  user_id: ID
  supplier: { id: ID; display_name: string }
  app_id: ID
  version: number
  company_name: string
  supplier_type: SupplierType
  intro: string
  lines: AppLine[]
  payment_terms: POPaymentTerms[]
  tax_rate_ppm: Ppm
  contacts: AppContact[]
  approved_at: ISOTime
  models: string[]
  open_purchase_orders: number
}
export interface SupplierHome {
  eligible: boolean
  reason?: string
  company_name: string
  profile: SupplierProfile | null
  current: SupplierApp | null
  history: SupplierAppBrief[]
  agreement_note: string
}
export interface SupplierListing {
  listing_id: ID
  short_code: string
  model_code: string
  asset_name: string
  status: string
  verified: boolean
  rpm_limit: number
  tpm_limit: number
  price: Prices4 | null
  ref_price: Prices4 | null
  live_po: boolean
}

export const getSupplierHome = (opts?: RequestOptions) => http.get<SupplierHome>('/console/sell/supplier', opts)
export const listSupplierListings = (opts?: RequestOptions) => http.get<{ items: SupplierListing[] }>('/console/sell/supplier/listings', opts)
/** 新建草稿；已入驻时是资料变更申请，prefill = true 按当前档案预填 */
export const createSupplierApp = (body: Partial<AppForm> & { prefill?: boolean }, opts?: RequestOptions) =>
  http.post<SupplierApp>('/console/sell/supplier-applications', body, opts)
export const getSupplierApp = (id: ID, opts?: RequestOptions) => http.get<SupplierApp>(p`/console/sell/supplier-applications/${id}`, opts)
export const saveSupplierApp = (id: ID, body: AppForm, opts?: RequestOptions) =>
  http.put<SupplierApp>(p`/console/sell/supplier-applications/${id}`, body, opts)
export const submitSupplierApp = (id: ID, opts?: RequestOptions) =>
  http.post<SupplierApp>(p`/console/sell/supplier-applications/${id}/submit`, {}, opts)
export const withdrawSupplierApp = (id: ID, opts?: RequestOptions) =>
  http.post<SupplierApp>(p`/console/sell/supplier-applications/${id}/withdraw`, {}, opts)
export const discardSupplierApp = (id: ID, opts?: RequestOptions) =>
  http.post<SupplierApp>(p`/console/sell/supplier-applications/${id}/discard`, {}, opts)

/* ---------------- 供应商上传发票 ---------------- */
export type POInvoiceStatus = 'pending' | 'accepted' | 'rejected' | 'withdrawn'
/** 查验状态（加 invalid：作废 / 红冲 / 查无此票） */
export type POInvoiceVerify = 'pending' | 'matched' | 'mismatched' | 'failed' | 'invalid' | 'unchecked'
export interface SellerPOInvoice {
  id: ID
  statement_id: ID
  statement_no: string
  purchase_order_id: ID
  po_no: string
  invoice_code: string
  invoice_number: string
  amount_micros: Micro
  tax_micros: Micro
  total_micros: Micro
  tax_rate_ppm: Ppm
  invoice_date: string
  file_name: string
  file_url: string
  status: POInvoiceStatus
  verify_status: POInvoiceVerify
  verify_note: string | null
  manual_checked: boolean
  reviewed_at: ISOTime | null
  review_note: string | null
  statement_net_payable_micros: Micro
  created_at: ISOTime
  /** 系统自动确认 / 退回用的规则；为空 = 财务人工核对 */
  auto_rule?: string | null
  /** 申请了人工查验的时间 */
  recheck_requested_at?: ISOTime | null
  /** 被系统按查验结论自动退回、可以申请人工查验（30 天内） */
  can_recheck?: boolean
}
export interface SellerInvoiceBody {
  /** 10 或 12 位数字；数电票留空 */
  invoice_code: string
  /** 有代码时 8 位；数电票 20 位 */
  invoice_number: string
  amount_micros: Micro
  tax_micros: Micro
  invoice_date: string
  file_key: string
  /** 校验码后 6 位（普票要，专票可不填） */
  check_code?: string
}
export const listStatementInvoices = (id: ID, opts?: RequestOptions) =>
  http.get<{ items: SellerPOInvoice[] }>(p`/console/sell/po-statements/${id}/invoices`, opts)
/** 价税合计（金额 + 税额）必须等于对账单应付净额，否则 400 */
export const submitStatementInvoice = (id: ID, body: SellerInvoiceBody, opts?: RequestOptions) =>
  http.post<SellerPOInvoice>(p`/console/sell/po-statements/${id}/invoices`, body, opts)
/** 被系统按查验结论自动退回后，认为查验结果有误时申请人工查验（reason 5～500 字）；回到「待财务核对」 */
export const recheckStatementInvoice = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<SellerPOInvoice>(p`/console/sell/po-supplier-invoices/${id}/recheck`, body, opts)
export const withdrawStatementInvoice = (id: ID, opts?: RequestOptions) =>
  http.post<SellerPOInvoice>(p`/console/sell/po-supplier-invoices/${id}/withdraw`, {}, opts)
