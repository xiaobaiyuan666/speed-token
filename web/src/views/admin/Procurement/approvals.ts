import type { AdminRole } from '@/api/types'
import type { PODeduction, PODetail2, POPayment, SalePriceRequest } from '@/api/admin/procurement'

interface Reviewer {
  role: AdminRole | null
  singleAdmin: boolean
  staff: { id: string } | null
}

export const procurementQueues = [
  { key: 'review', type: 'po_review', title: '采购单复核', super: false },
  { key: 'approve', type: 'po_approve', title: '采购单审批', super: true },
  { key: 'sale', type: 'po_sale_prices', title: '售价复核', super: false },
  { key: 'payment', type: 'po_payments_review', title: '付款登记复核', super: false },
  { key: 'topup', type: 'po_top_ups', title: '追加预付审批', super: false },
  { key: 'ded_approve', type: 'po_deductions_approve', title: '扣款审批', super: true },
] as const

export function visibleQueues(user: Reviewer) {
  if (user.singleAdmin || !user.staff) return []
  return procurementQueues.filter(q => user.role === 'super' || (user.role === 'finance' && !q.super))
}

// 仅用于显示操作入口。提交时服务端仍核实当前状态、经办人、审批线和关联关系。
const finance = (user: Reviewer) => !!user.staff && (user.role === 'finance' || user.role === 'super')
const mine = (user: Reviewer, id?: string | null) => !user.singleAdmin && !!id && user.staff?.id === id

export function orderDecision(user: Reviewer, po: Pick<PODetail2, 'status' | 'created_by' | 'reviewed_by' | 'needs_super' | 'events'>) {
  if (!finance(user) || po.status !== 'approving' || mine(user, po.created_by)) return null
  if (po.events?.some(e => e.actor_type === 'staff' && mine(user, e.actor_id) && ['created', 'updated', 'submitted'].includes(e.action))) return null
  if (!po.reviewed_by) return 'review'
  return po.needs_super && user.role === 'super' && !mine(user, po.reviewed_by) ? 'approve' : null
}

export function paymentDecision(user: Reviewer, payment: Pick<POPayment, 'status' | 'registered_by' | 'requested_by' | 'top_up_pending' | 'top_up_super'>) {
  if (!finance(user)) return null
  if (payment.status === 'pending_review') return mine(user, payment.registered_by) ? null : 'payment'
  if (payment.status !== 'planned' || !payment.top_up_pending || mine(user, payment.requested_by)) return null
  return !payment.top_up_super || user.role === 'super' ? 'topup' : null
}

export function canReviewPrice(user: Reviewer, sale: Pick<SalePriceRequest, 'status' | 'requested_by' | 'floor_override'>) {
  return finance(user) && sale.status === 'pending' && !mine(user, sale.requested_by) && (!sale.floor_override || user.role === 'super')
}

export function deductionDecision(user: Reviewer, deduction: Pick<PODeduction, 'status' | 'created_by' | 'reviewed_by'>) {
  if (!finance(user) || mine(user, deduction.created_by)) return null
  if (deduction.status === 'pending_review') return 'review'
  return deduction.status === 'pending_super' && user.role === 'super' && !mine(user, deduction.reviewed_by) ? 'approve' : null
}
