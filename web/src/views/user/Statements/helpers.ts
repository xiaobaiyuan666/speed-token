/**
 * 对账单与结算的页面内工具。
 */
import { isApiError } from '@/api/errors'

/**
 * 后端状态码是英文小写（如 pending_confirm），utils/status.ts 的对照表键是大写（如 PENDING_CONFIRM），
 * 传给 StatusTag 前转一下。
 */
export const upper = (v: string | null | undefined) => (v ? v.toUpperCase() : v)

const CJK = /[一-龥]/

/**
 * 写操作的错误提示：通用码（conflict、invalid_request、forbidden）在 errors.ts 里只有泛化文案，
 * 后端在这几类错误里给了具体的中文原因（如「合计金额低于最低结算金额 100 元」），优先显示后端原因。
 */
export function errMsg(e: unknown, fallback = '操作失败，请稍后再试'): string {
  if (!isApiError(e)) return fallback
  const generic = ['conflict', 'invalid_request', 'forbidden', 'not_found', 'bad_response']
  if (generic.includes(e.code) && e.serverMessage && CJK.test(e.serverMessage)) {
    return e.requestId ? `${e.serverMessage}（请求 ID：${e.requestId}）` : e.serverMessage
  }
  return e.display
}

/** 卖出收入科目 */
export const ACCOUNT_LABEL: Record<string, string> = {
  pending: '待结算',
  payable: '可用',
  requested: '结算处理中',
  settled: '已结算',
  transferred: '已转入余额',
  debt: '欠款',
  deposit: '保证金',
}

/** 科目流水类型 */
export const LEDGER_TYPE_LABEL: Record<string, string> = {
  deal_posting: '成交入账',
  release: '观察期届满转可用',
  transfer: '转入余额',
  request_hold: '发起结算申请',
  request_release: '结算申请退回',
  payout: '结算付款',
  reversal: '冲正扣减',
  compensation: '补偿',
  deposit_in: '保证金缴纳',
  deposit_out: '保证金退还',
  adjustment: '调整',
}

/** 对账单结清方式 */
export const PAID_VIA_LABEL: Record<string, string> = { settlement: '结算付款', transfer: '转入余额' }

/** 发票状态 */
export const INVOICE_STATE: Record<string, { label: string; color: 'gray' | 'orange' | 'green' | 'red' }> = {
  none: { label: '未上传', color: 'gray' },
  pending: { label: '已上传', color: 'orange' },
  verified: { label: '已核验', color: 'green' },
  returned: { label: '被退回', color: 'red' },
}

/** 暂挂原因类别（hold_flags；不显示买家身份） */
export const HOLD_FLAG_LABEL: Record<string, string> = {
  dispute: '争议处理中',
  related_party: '关联交易核查',
  concentration: '单一买家收入占比超过阈值',
  overdraft: '买家欠费待补足',
  investigation: '认定程序进行中',
  mismatch: '计量差异核对',
  orphan: '对账差异核对',
  chargeback: '支付退单核查',
  po_recovery: '平台采购追偿暂挂',
}

/** 结算明细类型 */
export const ENTRY_TYPE_LABEL: Record<string, string> = {
  deal: '成交',
  probe: '验真补偿',
  reversal: '冲正',
  rebate: '服务费返还',
  compensation: '补偿',
  adjustment: '调整',
}

/** 由结算明细推导流水标签（卖出收入流水派生标签） */
export function entryLabel(e: { status: string; hold_flags: string[]; statement_id: string | null }, statementPaid = false): string {
  if (e.status === 'reversed') return 'reversed'
  if (e.hold_flags && e.hold_flags.length) return 'on_hold'
  if (e.statement_id) return statementPaid ? 'settled' : 'in_statement'
  if (e.status === 'released') return 'available'
  return 'holding'
}

/** 本地日期 YYYY-MM-DD（北京时间口径由后端按日期解析） */
export function ymd(d: Date): string {
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
}

export function daysAgo(n: number): string {
  const d = new Date()
  d.setDate(d.getDate() - n)
  return ymd(d)
}

/** 下载文本文件（明细 CSV） */
export function downloadText(filename: string, text: string, mime = 'text/csv;charset=utf-8') {
  const blob = new Blob(['﻿' + text], { type: mime })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = filename
  document.body.appendChild(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

export function csvCell(v: unknown): string {
  const s = v === null || v === undefined ? '' : String(v)
  return /[",\n]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s
}

// 发票字段与当场校验抽到 invoice-check.ts（不依赖别的模块，便于 node --test 直接测）
export { checkInvoice, createTotalFollower, emptyInvoice, type InvoiceValue } from './invoice-check'
