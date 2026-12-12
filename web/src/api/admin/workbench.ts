/**
 * 统一待办工作台。
 * - GET /admin/todos（见 overview.ts getAdminTodos）：「待我处理」items + 「我发起、等别人」waiting；超管可带 role 按某个角色看。
 * - GET /admin/todos/approvals：「我的审批」——需要第二人处理、按四眼规则当前员工能处理的单子（每类最多 50 条）。
 * - GET /admin/workbench/summary：今天系统自动处理多少件、本周各类自动处理与转人工。
 * - GET /admin/notifications、POST /admin/notifications/read：员工通知中心（铃铛）。
 */
import { http, type RequestOptions } from '../http'
import type { ISOTime, Micro, Page } from '../types'

/** 「我的审批」快捷处理的种类（空 = 只能打开原页面处理） */
export type QuickKind = 'adjustment' | 'offline_recharge' | 'settlement' | 'setting'

export interface ApprovalRow {
  type: string
  title: string
  id: string
  ref: string
  subject?: string | null
  amount_micros?: Micro
  initiator?: string | null
  since: ISOTime
  target: string
  quick?: QuickKind
  /** 补充说明：调账方向、设置旧值→新值、对公经办登记的到账金额与说明 */
  detail?: string
  /** 需要留意的提示（标红）；有些类型此时不给一键通过，只能「打开」 */
  warn?: string
  due_at?: ISOTime
  overdue: boolean
}

export const getApprovals = (q?: { role?: 'ops' | 'finance' }, opts?: RequestOptions) =>
  http.get<{ items: ApprovalRow[] }>('/admin/todos/approvals', { ...opts, query: { ...q } })

export interface WorkbenchSummary {
  auto_today: number
  auto_week: { rule: string; label: string; auto: number; to_human: number }[]
  week_from: string
}

export const getWorkbenchSummary = (opts?: RequestOptions) => http.get<WorkbenchSummary>('/admin/workbench/summary', opts)

export type StaffNoticeKind = 'new_todo' | 'overdue' | 'mismatch' | 'reviewed' | 'alert' | 'ops_alert' | 'upstream'

export interface StaffNotice {
  id: string
  kind: StaffNoticeKind
  title: string
  body: string
  target: string | null
  read_at: ISOTime | null
  created_at: ISOTime
}

export const listStaffNotices = (q?: { unread?: boolean; page?: number; page_size?: number }, opts?: RequestOptions) =>
  http.get<Page<StaffNotice> & { unread: number }>('/admin/notifications', { ...opts, query: { ...q } })

export const readStaffNotices = (body: { ids?: string[]; all?: boolean }, opts?: RequestOptions) =>
  http.post<{ unread: number }>('/admin/notifications/read', body, opts)

export const NOTICE_KIND_LABEL: Record<StaffNoticeKind, string> = {
  new_todo: '新待办',
  overdue: '已超期',
  mismatch: '核对不平',
  reviewed: '复核结果',
  alert: '风控告警', // 告警类风控事件只通知、不进待办
  ops_alert: '运行告警', // 服务器运行告警（服务中断、磁盘将满等，来自 Alertmanager）
  upstream: '上游平台', // 平台自营与托管账号的上游余额、成本、亏损通知
}
