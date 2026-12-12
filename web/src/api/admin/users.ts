/**
 * 用户管理：用户、卖家档案、调账、调用查询、后台账号、审计日志、系统设置、公告与协议。
 * 字段以后端为准：admin/users.go、admin/staff.go、admin/auditlog.go、admin/settings.go、wallet/module.go（调账）、
 * billing/logs.go（调用查询）、notify/announcements.go、account/agreements.go。
 */
import { http, p, type RequestOptions } from '../http'
import type { AdminRole, ID, ISOTime, Micro, OverheadBearer, Page, PageQuery, Ppm, SourceTag } from '../types'
import type { AutoRuleSummary, BreakerState } from './automation'

export type UserStatusCode = 'active' | 'disabled' | 'closed'
export type KycTypeCode = 'none' | 'individual' | 'enterprise'
export type SellerStatusCode = 'none' | 'reviewing' | 'approved' | 'rejected' | 'frozen' | 'exiting' | 'exited'
export type ApprovalStatus = 'pending' | 'approved' | 'rejected'

/** 金额组：运营看量级（masked），财务、超管看原值 */
export interface MaskedAmounts {
  masked: boolean
  values: Record<string, Micro> | null
  /** negative / zero / lt_100 / lt_1k / lt_10k / lt_100k / gte_100k（单位：元） */
  magnitudes: Record<string, string> | null
}

export interface AdminUser {
  id: ID
  phone_masked: string
  status: UserStatusCode
  kyc_type: KycTypeCode
  sell_status: SellerStatusCode
  can_sell: boolean
  listed_count: number
  /** 已通过企业实名的企业名称；个人或未实名为 null */
  enterprise_name?: string | null
  /** cash_micros（充值余额 = 可退 + 转入）、gift_micros、income_pending_micros、income_payable_micros */
  amounts: MaskedAmounts
  created_at: ISOTime
}

export interface SellerProfileChange {
  id: ID
  user_id: ID
  before: { hold_days?: number; listing_limit?: number; auto_approve?: boolean | null } | null
  changes: { hold_days?: number; listing_limit?: number; auto_approve?: boolean | null } | null
  reason: string
  status: ApprovalStatus
  requested_by: ID | null
  requested_by_name?: string | null
  requested_at: ISOTime
  reviewed_by: ID | null
  reviewed_by_name?: string | null
  reviewed_at: ISOTime | null
  review_opinion: string | null
}

export interface AdminUserDetail extends AdminUser {
  email_masked: string | null
  sell_frozen_reason: string | null
  engine_synced_at: ISOTime | null
  updated_at: ISOTime
  kyc: {
    id: ID
    kind: KycTypeCode
    status: 'pending' | 'need_more' | 'approved' | 'rejected' | 'expired'
    real_name_masked: string
    submitted_at: ISOTime
    decided_at: ISOTime | null
  } | null
  seller_profile: {
    status: SellerStatusCode
    is_self_operated: boolean
    hold_days: number
    listing_limit: number
    /** null 跟随全局；false 禁止免审 */
    auto_approve: boolean | null
    updated_at: ISOTime
  } | null
  /** cash_refundable_micros、cash_transferred_micros、gift_micros、frozen_micros、total_credited_micros、total_consumed_micros、
   *  income_pending_micros、income_payable_micros、income_requested_micros、income_settled_micros、income_transferred_micros、
   *  debt_micros、deposit_micros、deposit_required_micros */
  amount_detail: MaskedAmounts
  /** 按挂牌状态英文码计数 */
  listing_counts: Record<string, number>
  api_key_counts: { active: number; total: number }
  pending_seller_profile_change: SellerProfileChange | null
}

export interface UserActionResult {
  user: AdminUserDetail
  effects: { sessions_revoked: boolean; listings_paused: number | null; listing_pause_pending: boolean }
}

export const listAdminUsers = (
  q?: PageQuery & { keyword?: string; status?: UserStatusCode; kyc_type?: KycTypeCode; sell_status?: SellerStatusCode },
  opts?: RequestOptions,
) => http.get<Page<AdminUser>>('/admin/users', { ...opts, query: { ...q } })
export const getAdminUser = (id: ID, opts?: RequestOptions) => http.get<AdminUserDetail>(p`/admin/users/${id}`, opts)
/** 禁用账号：同时拦截其全部 Key、暂停其全部挂牌、踢下线 */
/** 超管协助更换手机号（用户旧号停用又忘记密码时；原因必填，改后用户全部会话注销） */
export const changeUserPhone = (id: ID, body: { phone: string; reason: string }, opts?: RequestOptions) =>
  http.post<UserActionResult>(p`/admin/users/${id}/phone`, body, opts)
export const disableUser = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<UserActionResult>(p`/admin/users/${id}/disable`, body, opts)
export const enableUser = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<UserActionResult>(p`/admin/users/${id}/enable`, body, opts)
export const sellFreeze = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<UserActionResult>(p`/admin/users/${id}/sell-freeze`, body, opts)
export const sellUnfreeze = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<UserActionResult>(p`/admin/users/${id}/sell-unfreeze`, body, opts)

/** 卖家档案修改：运营发起（202，待超管复核）。auto_approve 只有 null（跟随全局）/ false（禁止）两档 */
export interface SellerProfilePatch {
  hold_days?: number
  listing_limit?: number
  auto_approve?: null | false
  reason: string
}
export const patchSellerProfile = (id: ID, body: SellerProfilePatch, opts?: RequestOptions) =>
  http.patch<SellerProfileChange>(p`/admin/users/${id}/seller-profile`, body, opts)
/** 超管复核卖家档案修改；驳回必填意见；复核人不能是发起人 */
export const reviewSellerProfile = (id: ID, body: { approve: boolean; opinion?: string }, opts?: RequestOptions) =>
  http.post<SellerProfileChange>(p`/admin/users/${id}/seller-profile/review`, body, opts)
export const listSellerProfileChanges = (q?: PageQuery & { status?: ApprovalStatus; user_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<SellerProfileChange>>('/admin/seller-profile-changes', { ...opts, query: { ...q } })

// ---- 调账（财务发起、超管复核；wallet 模块） ----
export type AdjustTargetType = 'wallet' | 'seller_ledger'
/** 钱包科目：cash_refundable、cash_transferred、gift；卖出收入科目：pending、payable、debt、deposit */
export type AdjustLedger = 'cash_refundable' | 'cash_transferred' | 'gift' | 'pending' | 'payable' | 'debt' | 'deposit'

export interface Adjustment {
  id: ID
  target_type: AdjustTargetType
  target_id: ID
  ledger: AdjustLedger | string
  /** 有符号：正数调增，负数调减 */
  amount_micros: Micro
  reason: string
  applicant_id: ID
  reviewer_id: ID | null
  /** 后台账号显示名（display_name，未设时 username） */
  applicant_name?: string | null
  reviewer_name?: string | null
  status: ApprovalStatus
  review_note: string | null
  created_at: ISOTime
  decided_at: ISOTime | null
  /** 调账凭证（后台上传的文件 key，0–3 个） */
  voucher_keys?: string[]
}

export const listAdjustments = (q?: PageQuery & { status?: ApprovalStatus; user_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<Adjustment>>('/admin/adjustments', { ...opts, query: { ...q } })
export const createAdjustment = (
  body: { target_type: AdjustTargetType; target_id: ID; ledger: AdjustLedger; amount_micros: Micro; reason: string; voucher_keys?: string[] },
  opts?: RequestOptions,
) => http.post<Adjustment>('/admin/adjustments', body, { idempotencyKey: true, ...opts })
/** 超管复核；驳回必填意见；复核人不能是发起人 */
export const reviewAdjustment = (id: ID, body: { decision: 'approve' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<Adjustment>(p`/admin/adjustments/${id}/review`, body, opts)

// ---- 调用查询（billing） ----
export interface AdminCallLog {
  id: ID
  request_id: string
  request_time: ISOTime
  ended_at: ISOTime | null
  model_code: string
  listing_id: ID | null
  listing_short_code: string | null
  seller_name: string | null
  self_operated: boolean
  source_tag: SourceTag | null
  route_mode: 'smart' | 'pinned' | string
  api_key_id: ID | null
  api_key_name: string | null
  input_tokens: number
  output_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  cost_micros: Micro
  duration_ms: number | null
  ttft_ms: number | null
  status_code: number | null
  success: boolean
  error_code: string | null
  /** billed / billed_estimated / billed_platform / failed / blocked / probe … */
  billing_state: string
  usage_source: string
  call_type: 'chat' | 'messages' | 'responses' | 'embeddings' | 'rerank'
  stream: boolean
  user_id: ID
  seller_id: ID | null
  platform_fee_micros: Micro
  seller_income_micros: Micro
  fee_rate_ppm: Ppm
  engine_cost_micros: Micro | null
  paid_by_gift_micros: Micro
  meter: {
    usage_source: string
    upstream_input_tokens: number | null
    upstream_output_tokens: number | null
    platform_input_tokens: number | null
    platform_output_tokens: number | null
    meter_state: string | null
    count_skipped: boolean
    /** 该侧平台计数没有校准：交叉校验对该侧只记录、不改判 */
    in_uncalibrated?: boolean
    out_uncalibrated?: boolean
    overhead_deducted?: number | null
    overhead_included?: number | null
  } | null
  /** 附加提示词：seller 已从输入里扣除、不计费；buyer 含在输入里。旧记录 bearer 为 null */
  overhead_tokens?: number
  overhead_bearer?: OverheadBearer | null
  client_ip: string | null
  client_disconnected: boolean
  record_source: string
  attempts: unknown[]
  /** 智能路由整组失败的归因：null = 直接归因（或不是这类失败） */
  failure_attribution?: {
    /** engine_callback 引擎失败回调；preferred_fallback 等不到回调，归到首选挂牌（只计质量统计） */
    source: 'engine_callback' | 'preferred_fallback'
    /** 计入质量统计的挂牌短码 */
    listings: string[]
  } | null
}

export interface AdminLogQuery extends PageQuery {
  request_id?: string
  user_id?: ID
  seller_id?: ID
  model?: string
  status?: 'success' | 'failed'
  /** RFC3339 或日期；时间范围一次最长 31 天 */
  from?: string
  to?: string
}
export const listAdminLogs = (q?: AdminLogQuery, opts?: RequestOptions) =>
  http.get<Page<AdminCallLog>>('/admin/logs', { ...opts, query: { ...q } })

// ---- 后台账号（仅超管） ----
export interface StaffAccount {
  id: ID
  username: string
  display_name: string
  role: AdminRole
  status: 'active' | 'disabled'
  totp_bound: boolean
  totp_bound_at: ISOTime | null
  must_change_password: boolean
  /** （上线前安全检查）：待另一位超管签发初始密码；credential_requested_by 是发起建号 / 重置密码的超管 */
  credential_pending?: boolean
  credential_requested_by?: ID
  last_login_at: ISOTime | null
  created_at: ISOTime
  updated_at: ISOTime
}

export const listStaff = (q?: PageQuery & { role?: AdminRole; status?: 'active' | 'disabled'; keyword?: string }, opts?: RequestOptions) =>
  http.get<Page<StaffAccount>>('/admin/staff', { ...opts, query: { ...q } })
/**
 * 首次登录须改密并绑定两步验证。（上线前安全检查）：生产不返回初始密码，账号进入「待签发」，
 * 由另一位超管调 issueStaffPassword 签发；只有开发跳过两步验证时才直接返回 initial_password。
 */
export const createStaff = (body: { username: string; display_name: string; role: AdminRole }, opts?: RequestOptions) =>
  http.post<StaffAccount & { initial_password?: string }>('/admin/staff', body, opts)
/** POST /admin/staff/{id}/issue-password：签发待签发账号的初始密码（发起人自己不能签发；只展示一次） */
export const issueStaffPassword = (id: ID, opts?: RequestOptions) =>
  http.post<StaffAccount & { initial_password: string }>(p`/admin/staff/${id}/issue-password`, {}, opts)
/** 改角色、停用、重置密码 / 两步验证时 reason 必填；不能改自己 */
export const patchStaff = (
  id: ID,
  body: { display_name?: string; role?: AdminRole; status?: 'active' | 'disabled'; reset_password?: boolean; reset_totp?: boolean; reason?: string },
  opts?: RequestOptions,
) => http.patch<StaffAccount & { initial_password?: string }>(p`/admin/staff/${id}`, body, opts)

// ---- 审计日志（仅超管） ----
export interface AuditLog {
  id: ID
  created_at: ISOTime
  actor_type: 'user' | 'staff' | 'system'
  actor_id: ID | null
  actor_name: string | null
  action: string
  object_type: string
  object_id: string
  reason: string | null
  before: unknown
  after: unknown
  ip: string | null
  user_agent: string | null
  request_id: string | null
  /** 系统自动动作的规则名、中文名、版本与命中依据（为空 = 人工或非规则动作） */
  auto_rule?: string | null
  auto_rule_label?: string | null
  auto_rule_version?: number | null
  auto_basis?: Record<string, unknown> | null
}

export interface AuditQuery extends PageQuery {
  /** true 只看系统自动动作，false 只看非自动 */
  auto?: 'true' | 'false'

  /** stf_… / usr_… / system */
  actor?: string
  actor_type?: 'user' | 'staff' | 'system'
  /** 以 * 结尾按前缀匹配，如 staff.* */
  action?: string
  object_type?: string
  object_id?: string
  from?: string
  to?: string
}
export const listAudit = (q?: AuditQuery, opts?: RequestOptions) => http.get<Page<AuditLog>>('/admin/audit', { ...opts, query: { ...q } })

// ---- 系统设置（仅超管） ----
export interface SettingChange {
  id: ID
  key: string
  old_value: unknown
  new_value: unknown
  reason: string
  status: ApprovalStatus
  requested_by: ID | null
  requested_by_name?: string | null
  requested_at: ISOTime
  reviewed_by: ID | null
  reviewed_at: ISOTime | null
  review_opinion: string | null
}

export interface SystemSetting {
  key: string
  value: unknown
  default_value: unknown
  description: string
  /** 修改需第二名超管复核（以 requires_review 标记为准） */
  requires_review: boolean
  read_only: boolean
  updated_by: ID | null
  updated_at: ISOTime
  pending_change: SettingChange | null
  /** 业务分组（见 groups）、中文名称；是否「自动化开关」项与所属方案编号（空值表示通用） */
  group: string
  label: string
  automation: boolean
  auto_code: string
}

export interface SettingGroup {
  code: string
  title: string
}

export const getSettings = (opts?: RequestOptions) => http.get<{ items: SystemSetting[]; groups: SettingGroup[] }>('/admin/settings', opts)

/** 「系统设置 › 自动化」只读清单「系统内置规则」（规则一律内置、没有开关） */
export interface BuiltinRules {
  rules: AutoRuleSummary[]
  breakers: BreakerState[]
  repeat_window_days: number
  repeat_max: number
  done_today: number
  done_7d: number
  manual_7d: number
}
export const getAutomationPanel = (opts?: RequestOptions) => http.get<BuiltinRules>('/admin/settings/automation', opts)
/** 修改必填原因并写审计；需复核的项生成待复核单 */
export const putSettings = (body: { changes: { key: string; value: unknown }[]; reason: string }, opts?: RequestOptions) =>
  http.put<{ items: SystemSetting[]; applied: string[]; pending_changes: SettingChange[] }>('/admin/settings', body, opts)
export const listSettingChanges = (q?: PageQuery & { status?: ApprovalStatus; key?: string }, opts?: RequestOptions) =>
  http.get<Page<SettingChange>>('/admin/settings/changes', { ...opts, query: { ...q } })
export const reviewSettingChange = (id: ID, body: { approve: boolean; opinion?: string }, opts?: RequestOptions) =>
  http.post<SettingChange>(p`/admin/settings/changes/${id}/review`, body, opts)

// ---- 公告与协议（运营、超管） ----
export interface Announcement {
  id: ID
  title: string
  content: string
  status: 'draft' | 'published' | 'withdrawn'
  publish_at: ISOTime | null
  published_at: ISOTime | null
  withdrawn_at: ISOTime | null
  created_by: ID | null
  created_at: ISOTime
  updated_at: ISOTime
}

export interface AgreementVersionAdmin {
  id: ID
  kind: 'user_service' | 'seller' | 'privacy'
  version: string
  content_key: string
  content_url: string
  effective_from: ISOTime
  created_at: ISOTime
  is_current: boolean
  signed_count: number
}

export const listAnnouncements = (q?: PageQuery & { status?: Announcement['status'] }, opts?: RequestOptions) =>
  http.get<Page<Announcement>>('/admin/announcements', { ...opts, query: { ...q } })
export const createAnnouncement = (body: { title: string; content: string; publish: boolean; publish_at?: ISOTime }, opts?: RequestOptions) =>
  http.post<Announcement>('/admin/announcements', body, opts)
export const publishAnnouncement = (id: ID, opts?: RequestOptions) => http.post<Announcement>(p`/admin/announcements/${id}/publish`, {}, opts)
/** 撤回必填原因 */
export const withdrawAnnouncement = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<Announcement>(p`/admin/announcements/${id}/withdraw`, body, opts)
export const listAgreementVersions = (q?: PageQuery & { kind?: AgreementVersionAdmin['kind'] }, opts?: RequestOptions) =>
  http.get<Page<AgreementVersionAdmin>>('/admin/agreements', { ...opts, query: { ...q } })
/** 登记新版本：content 与 content_key 二选一；生效时间不早于当前（缺省立即生效） */
export const createAgreementVersion = (
  body: { kind: AgreementVersionAdmin['kind']; version: string; content?: string; content_key?: string; effective_from?: ISOTime },
  opts?: RequestOptions,
) => http.post<AgreementVersionAdmin>('/admin/agreements', body, opts)
