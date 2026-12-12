/**
 * 系统设置 › 基本信息的纯函数：把系统设置里的 JSON 值拆成表单字段，再按后端口径拼回去。
 * 不依赖 import.meta 与其他模块，便于 node --test。字段与后端一致：
 * - operator_entity {name, uscc, address, phone, email}（server/internal/platform/settings OperatorEntity；校验 server/internal/admin/settings_legal.go）
 * - offline_payee {name, bank, account}（户名留空时读取处回落到运营主体；填了必须与运营主体全称一致）
 * - platform_invoice_info {name, tax_no, address_phone, bank_account}，同一次保存同时写 invoice_buyer_name、invoice_buyer_tax_id
 *   （卖家开给平台的发票与采购发票查验的购买方是同一个运营主体，后端 checkOperatorConsistency 要求三处一致）
 * - site_info（渠道 site，PUT /api/admin/channels/site）：icp_no、psb_no、vats_no、license_url、complaint_contact、rules_url
 * 修改原因选填：没填时用默认原因（后端系统设置接口要求原因，审计照记）。
 */

export interface OperatorForm {
  name: string
  uscc: string
  address: string
  phone: string
  email: string
}
export interface PayeeForm {
  name: string
  bank: string
  account: string
}
export interface InvoiceForm {
  name: string
  tax_no: string
  address_phone: string
  bank_account: string
}
export interface FilingForm {
  icp_no: string
  psb_no: string
  vats_no: string
  license_url: string
  complaint_contact: string
  rules_url: string
}

export const FILING_FIELDS: (keyof FilingForm)[] = ['icp_no', 'psb_no', 'vats_no', 'license_url', 'complaint_contact', 'rules_url']

/** 默认修改原因（修改原因选填） */
export const DEFAULT_REASON = '更新基本信息'

const str = (v: unknown) => (typeof v === 'string' ? v : '')
const obj = (v: unknown): Record<string, unknown> => (v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : {})

/** 去掉全部空白并转大写（与后端 kyc.NormalizeIDNo 一致） */
export const normalizeCode = (s: string) => s.replace(/\s+/g, '').toUpperCase()

export function operatorFrom(v: unknown): OperatorForm {
  const o = obj(v)
  return { name: str(o.name), uscc: str(o.uscc), address: str(o.address), phone: str(o.phone), email: str(o.email) }
}
export function payeeFrom(v: unknown, operatorName = ''): PayeeForm {
  const o = obj(v)
  return { name: str(o.name) || operatorName, bank: str(o.bank), account: str(o.account) }
}
/** 开票信息：名称、税号空着时带出运营主体全称与统一社会信用代码，再看 invoice_buyer_* 有没有单独填过 */
export function invoiceFrom(info: unknown, buyerName: unknown, buyerTax: unknown, op?: Pick<OperatorForm, 'name' | 'uscc'>): InvoiceForm {
  const o = obj(info)
  return {
    name: str(o.name) || str(buyerName) || op?.name || '',
    tax_no: str(o.tax_no) || str(buyerTax) || op?.uscc || '',
    address_phone: str(o.address_phone),
    bank_account: str(o.bank_account),
  }
}
export function filingFrom(values: Record<string, string> | undefined): FilingForm {
  const v = values ?? {}
  return Object.fromEntries(FILING_FIELDS.map((k) => [k, v[k] ?? ''])) as unknown as FilingForm
}

export function operatorValue(f: OperatorForm) {
  return { name: f.name.trim(), uscc: normalizeCode(f.uscc), address: f.address.trim(), phone: f.phone.trim(), email: f.email.trim().toLowerCase() }
}
export function payeeValue(f: PayeeForm) {
  return { name: f.name.trim(), bank: f.bank.trim(), account: f.account.replace(/\s+/g, '') }
}
/** 平台开票信息一次写齐三个键 */
export function invoiceChanges(f: InvoiceForm): { key: string; value: unknown }[] {
  const name = f.name.trim()
  const tax = normalizeCode(f.tax_no)
  return [
    { key: 'platform_invoice_info', value: { name, tax_no: tax, address_phone: f.address_phone.trim(), bank_account: f.bank_account.trim() } },
    { key: 'invoice_buyer_name', value: name },
    { key: 'invoice_buyer_tax_id', value: tax },
  ]
}
/**
 * 保存运营主体时一并同步：已填的开票信息名称与税号、采购发票购买方、对公收款户名都必须与运营主体一致（后端逐项核对），
 * 只改运营主体会因为与旧值不一致被拒。这里把已填且不一致的几项改成新的全称与代码，和运营主体放在同一次保存里。
 * 留空的项不动（读取处回落到运营主体）。
 */
export function operatorSyncChanges(
  op: Pick<OperatorForm, 'name' | 'uscc'>,
  current: { invoice?: unknown; buyerName?: unknown; buyerTax?: unknown; payee?: unknown },
): { key: string; value: unknown }[] {
  const name = op.name.trim()
  const uscc = normalizeCode(op.uscc)
  const out: { key: string; value: unknown }[] = []
  const inv = (current.invoice && typeof current.invoice === 'object' ? current.invoice : {}) as Record<string, string>
  const invName = (inv.name ?? '').trim()
  const invTax = normalizeCode(inv.tax_no ?? '')
  if ((invName && invName !== name) || (invTax && uscc && invTax !== uscc)) {
    out.push({ key: 'platform_invoice_info', value: { ...inv, name: invName ? name : '', tax_no: invTax ? uscc : '' } })
  }
  const bName = typeof current.buyerName === 'string' ? current.buyerName.trim() : ''
  if (bName && bName !== name) out.push({ key: 'invoice_buyer_name', value: name })
  const bTax = typeof current.buyerTax === 'string' ? normalizeCode(current.buyerTax) : ''
  if (bTax && uscc && bTax !== uscc) out.push({ key: 'invoice_buyer_tax_id', value: uscc })
  const payee = (current.payee && typeof current.payee === 'object' ? current.payee : {}) as Record<string, string>
  const pName = (payee.name ?? '').trim()
  if (pName && pName !== name) out.push({ key: 'offline_payee', value: { ...payee, name } })
  return out
}
export function filingValues(f: FilingForm): Record<string, string> {
  return Object.fromEntries(FILING_FIELDS.map((k) => [k, (f[k] ?? '').trim()]))
}

/** 统一社会信用代码登记机关在港澳台（第 3、4 位为 71、81、82）时，运营主体不是境内主体（与后端 kyc.DomesticEntity 同文） */
export function overseasCode(code: string): string | null {
  const c = normalizeCode(code)
  return c.length === 18 && ['71', '81', '82'].includes(c.slice(2, 4)) ? '统一社会信用代码的登记机关在港澳台，不接受境外主体实名（运营主体须为境内主体）' : null
}

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/
export const emailProblem = (s: string) => (!s.trim() || EMAIL_RE.test(s.trim()) ? null : '邮箱格式不对')

/** 链接：营业执照亮照链接须为 http(s) 地址；规则中心可以是站内路径 */
export function urlProblem(s: string, allowPath = false): string | null {
  const v = s.trim()
  if (!v) return null
  if (/^https?:\/\/[^\s]+$/i.test(v)) return null
  if (allowPath && /^\/[^\s]*$/.test(v)) return null
  return allowPath ? '请填写 http(s) 地址或以 / 开头的站内路径' : '请填写 http(s) 地址'
}

/** 收款户名、开票名称与运营主体全称不一致时的提示（后端同样拒绝） */
export function sameEntityProblem(what: string, name: string, operatorName: string): string | null {
  const n = name.trim()
  const op = operatorName.trim()
  if (!n || !op || n === op) return null
  return `${what}须与运营主体全称「${op}」一致`
}

/** 修改原因选填：空时用默认原因 */
export const reasonOrDefault = (r: string) => r.trim() || DEFAULT_REASON
