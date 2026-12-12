/**
 * 关联账户：关联账户组、疑似关联、员工个人信息绑定、被忽略的公共信号。
 * 字段以后端 server/internal/risk/accounts.go 为准。信号一律脱敏：只给类别、指纹（ref）与提示，不给哈希与原值。
 */
import { http, p, type RequestOptions } from '../http'
import type { BatchResult } from './batch'
import type { ID, ISOTime, Page, PageQuery } from '../types'

/** 强信号类别 identity / uscc / account / device / phone / user / manual；弱信号 ip / ip_prefix / user_agent / invite / ip_window / reg_close */
export type LinkCategory = string

export interface AccountRules {
  strong: LinkCategory[]
  weak: Record<string, number>
  suspect_threshold: number
  public_signal_max: number
  labels: Record<string, string>
}

export interface GroupSummary {
  groups: number
  users: number
  staff: number
  groups_with_staff: number
  pending_suspects: number
  /** 待确认里需要人确认的（有成交）与只观察的（没有成交） */
  suspects_to_confirm?: number
  suspects_watching?: number
  self_trades_30d: number
  exclusions: number
  watermark: ISOTime | null
  last_full_at: ISOTime | null
  rules: AccountRules
}

export interface GroupRow {
  id: ID
  status: 'active' | 'dissolved'
  user_count: number
  staff_count: number
  seller_count: number
  member_names: string[] // 没有名称的成员用账号 ID
  categories: LinkCategory[] // 组内现有成员之间当前仍有效的强信号类别（移出、忽略、失效的不算；历史看详情变化记录）
  self_trades: number
  created_at: ISOTime
  updated_at: ISOTime
  dissolved_at: ISOTime | null
}

export interface GroupMember {
  node: 'user' | 'staff'
  id: ID
  name: string | null
  is_seller: boolean
  kyc_type: string | null
  staff_role: string | null
  joined_at: ISOTime
  via: LinkCategory[]
}

export interface GroupSignal {
  ref: string
  category: LinkCategory
  label: string
  hint: string
  members: ID[]
}

export interface Evidence {
  signal: LinkCategory
  weight: number
  /** 补充说明（如「注册时间相隔 37 分钟」） */
  detail?: string
}

export interface Suspect {
  id: ID
  user_a: ID
  user_a_name: string | null
  user_b: ID
  user_b_name: string | null
  score: number
  threshold: number
  evidence: Evidence[]
  /** expired = 系统自动失效（两人已同组，或得分降到阈值以下） */
  status: 'pending' | 'confirmed' | 'dismissed' | 'expired'
  same_group: boolean
  has_trades: boolean
  /** 两者之间成交的买家实付合计（微元） */
  trade_amount_micros?: number
  /** 系统分流到「观察」（待确认、无成交、开关打开），不进待办 */
  watch?: boolean
  decided_by_name: string | null
  decided_at: ISOTime | null
  decision_note: string | null
  detected_at: ISOTime
}

export interface SelfTrade {
  seller_id: ID
  seller_name: string | null
  buyer_id: ID
  buyer_name: string | null
  trades: number
  tokens: number
  held_entries: number
}

export interface GroupEvent {
  action: string
  node_id: ID | null
  node_name: string | null
  detail: Record<string, unknown> | null
  actor_type: string
  actor_name: string | null
  created_at: ISOTime
}

export interface GroupDetail {
  group: GroupRow
  members: GroupMember[]
  signals: GroupSignal[]
  suspects: Suspect[]
  self_trades: SelfTrade[]
  events: GroupEvent[]
}

export interface RefreshResult {
  nodes: number
  groups: number
  formed: number
  joined: number
  left: number
  dissolved: number
  suspects: number
  expired: number
  marked_add: number
  marked_drop: number
}

export interface Exclusion {
  ref: string
  category: LinkCategory
  label: string
  reason: string
  created_by_name: string | null
  created_at: ISOTime
}

export interface StaffIdentity {
  staff_id: ID
  username: string
  display_name: string
  role: string
  status: string
  phone_tail: string | null
  id_no_tail: string | null
  linked_user_id: ID | null
  linked_user_name: string | null
  group_id: ID | null
  updated_by_name: string | null
  updated_at: ISOTime | null
}

export interface GroupQuery extends PageQuery {
  status?: 'active' | 'dissolved' | 'all'
  user_id?: string
  phone?: string
  has_staff?: 'true'
  has_seller?: 'true'
}

export const getGroupSummary = (opts?: RequestOptions) => http.get<GroupSummary>('/admin/account-groups/summary', opts)
export const listGroups = (q?: GroupQuery, opts?: RequestOptions) => http.get<Page<GroupRow>>('/admin/account-groups', { ...opts, query: { ...q } })
export const getGroup = (id: ID, opts?: RequestOptions) => http.get<GroupDetail>(p`/admin/account-groups/${id}`, opts)
/** 超管：立即全量重建 */
export const rebuildGroups = (opts?: RequestOptions) => http.post<RefreshResult>('/admin/account-groups/rebuild', {}, opts)
/** 超管：把组内某个强信号判为公共信号（之后并组时忽略），立即重算 */
export const excludeSignal = (id: ID, body: { ref: string; reason: string }, opts?: RequestOptions) =>
  http.post<{ result: RefreshResult }>(p`/admin/account-groups/${id}/exclude-signal`, body, opts)
export const listExclusions = (opts?: RequestOptions) => http.get<{ items: Exclusion[] }>('/admin/account-signal-exclusions', opts)
export const restoreSignal = (ref: string, body: { reason: string }, opts?: RequestOptions) =>
  http.post<{ result: RefreshResult }>(p`/admin/account-signal-exclusions/${ref}/restore`, body, opts)

/** queue（status=pending 时）：confirm 有成交、需确认（进待办）；watch 无成交、观察 */
export const listSuspects = (q?: PageQuery & { status?: string; user_id?: string; queue?: 'confirm' | 'watch' }, opts?: RequestOptions) =>
  http.get<Page<Suspect>>('/admin/account-suspects', { ...opts, query: { ...q } })
export const confirmSuspect = (id: ID, note: string, opts?: RequestOptions) => http.post<Suspect>(p`/admin/account-suspects/${id}/confirm`, { note }, opts)
export const dismissSuspect = (id: ID, note: string, opts?: RequestOptions) => http.post<Suspect>(p`/admin/account-suspects/${id}/dismiss`, { note }, opts)
/** 批量驳回没有成交的疑似关联（有成交的那一条失败，要逐条确认） */
export const batchDismissSuspects = (body: { ids: ID[]; note: string }, opts?: RequestOptions) =>
  http.post<BatchResult>('/admin/account-suspects/batch-dismiss', body, opts)
/** 超管：撤销已确认的疑似关联（误确认的纠正；确认人本人不能撤销） */
export const revokeSuspect = (id: ID, note: string, opts?: RequestOptions) => http.post<Suspect>(p`/admin/account-suspects/${id}/revoke`, { note }, opts)

export const listStaffIdentities = (opts?: RequestOptions) => http.get<{ items: StaffIdentity[] }>('/admin/staff-identities', opts)
/** 超管：字段不传 = 不改，传空串 = 清除 */
export const putStaffIdentity = (
  staffId: ID,
  body: { phone?: string; id_no?: string; linked_user_id?: string; reason: string },
  opts?: RequestOptions,
) => http.put<StaffIdentity>(p`/admin/staff-identities/${staffId}`, body, opts)
