/**
 * 内容安全（「风控 › 内容安全」）：命中记录、两人审批查看正文、复核、法律保全，
 * 以及阿里云 AI 安全护栏模式（关闭 / 抽检 / 全量）与费用看板、平台敏感词库。
 * 字段以后端为准：server/internal/contentsafety/api.go。只给运营与超管，财务看不到。
 *
 * 正文只有 revealContentHit 返回：页面只放在组件局部变量里，关闭即丢弃，不进 store、不写本地存储。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Page, PageQuery } from '../types'

export type HitStatus = 'pending' | 'confirmed' | 'false_positive'
export type HitDirection = 'input' | 'output'
export type HitStage = 'input' | 'output_body' | 'stream_segment' | 'stream_final'
export type HitAction = 'rejected' | 'interrupted' | 'withheld'
export type ViewStatus = 'pending' | 'approved' | 'rejected'
export type HitQuickOp = 'disable_key' | 'disable_user'

/** 列表一行（contentsafety.HitItem） */
export interface HitItem {
  id: ID
  request_id: string
  created_at: ISOTime
  user_id: ID
  user_label: string
  direction: HitDirection
  stage: HitStage
  model_code: string
  /** 标签代码（词库命中是词条分类；护栏命中是服务商标签）；按 hitLabelText 映射中文，未知代码原样显示 */
  labels: string[]
  /** none / low / medium / high；可空串 */
  risk_level: string
  action: HitAction
  status: HitStatus
  legal_hold: boolean
  body_available: boolean
}

/** 详情（contentsafety.HitDetail，不含正文） */
export interface HitDetail extends HitItem {
  call_id?: string
  api_key_id?: ID
  api_key_name?: string
  api_key_status?: string
  /** 这把 Key 被平台停用（内容安全），买家不能自行重新启用；运营复核后用 unlockHitKey 解除 */
  api_key_platform_locked?: boolean
  project_id?: ID
  project_name?: string
  listing_id?: ID
  listing_short_code?: string
  seller_id?: ID
  seller_label?: string
  call_type: string
  is_stream: boolean
  /** keyword 平台词库 / aliyun 阿里云 AI 安全护栏 / fake 开发环境假实现 */
  provider: string
  provider_request_id?: string
  suggestion: string
  client_ip?: string
  body_chars: number
  body_truncated: boolean
  body_purge_at: ISOTime
  body_purged_at?: ISOTime
  legal_hold_until?: ISOTime
  hold_reason?: string
  hold_by?: string
  reviewed_by?: string
  reviewed_at?: ISOTime
  note?: string
  risk_event_id?: ID
  /** 该用户截至现在、近 user_hits_window_hours 小时的命中次数（按请求 ID 去重，与重复命中升级同口径） */
  user_hits_24h: number
  /** 统计窗口（content_safety_repeat_window_hours，默认 24） */
  user_hits_window_hours?: number
  /** 升级阈值（content_safety_repeat_max） */
  repeat_max?: number
  /** 本条的查看申请，新的在前 */
  view_requests: ViewRequest[] | null
}

/** 查看正文申请（contentsafety.ViewRequest） */
export interface ViewRequest {
  id: ID
  hit_id: ID
  applicant_id: ID
  applicant: string
  reason: string
  status: ViewStatus
  reviewer_id?: ID
  reviewer?: string
  review_note?: string
  reviewed_at?: ISOTime
  expires_at?: ISOTime
  viewed_at?: ISOTime
  created_at: ISOTime
  /** 当前员工可以审批（待审批且不是申请人） */
  can_review: boolean
  /** 当前员工可以查看（申请人本人、已批准、未过期、未看过、正文未清除） */
  can_reveal: boolean
}

/** 解密后的正文（只此一次） */
export interface RevealResponse {
  input: string
  output: string
  body_truncated: boolean
  viewed_at: ISOTime
}

export interface HitQuery extends PageQuery {
  status?: HitStatus
  direction?: HitDirection
  /** RFC3339 或 YYYY-MM-DD */
  from?: string
  to?: string
  /** usr_… / key_… / 请求 ID / 手机号 */
  q?: string
  /** 只看法律保全中 */
  hold?: 1
}

export const listContentHits = (q?: HitQuery, opts?: RequestOptions) =>
  http.get<Page<HitItem>>('/admin/content-hits', { ...opts, query: { ...q } })
export const getContentHit = (id: ID, opts?: RequestOptions) => http.get<HitDetail>(p`/admin/content-hits/${id}`, opts)
/** 申请查看正文：reason 1～500 字；同一人同一记录只能有一张待审批 */
export const requestHitView = (id: ID, body: { reason: string }, opts?: RequestOptions) =>
  http.post<ViewRequest>(p`/admin/content-hits/${id}/view-requests`, body, opts)
/** 查看申请；reviewable=1 只列别人发起的（审批人用：「查看申请」页签与计数） */
export const listHitViewRequests = (q?: PageQuery & { status?: ViewStatus; reviewable?: 1 }, opts?: RequestOptions) =>
  http.get<Page<ViewRequest>>('/admin/content-hits/view-requests', { ...opts, query: { ...q } })
/** 审批查看申请：审批人不能是申请人（403）；驳回时 note 必填 */
export const reviewHitViewRequest = (id: ID, body: { decision: 'approve' | 'reject'; note?: string }, opts?: RequestOptions) =>
  http.post<ViewRequest>(p`/admin/content-hits/view-requests/${id}/review`, body, opts)
/** 查看正文（申请人本人、已批准、未过期、未看过）；后端写 kms.decrypt 审计，响应 no-store */
export const revealContentHit = (id: ID, body: { view_request_id: ID }, opts?: RequestOptions) =>
  http.post<RevealResponse>(p`/admin/content-hits/${id}/reveal`, body, opts)
/** 复核结论：待复核才能提交（否则 409）；ops 只在 confirmed 时允许 */
export const reviewContentHit = (id: ID, body: { status: 'confirmed' | 'false_positive'; note: string; ops?: HitQuickOp[] }, opts?: RequestOptions) =>
  http.post<HitDetail>(p`/admin/content-hits/${id}/review`, body, opts)
/** 设置 / 解除法律保全：until 晚于现在（release 时忽略），reason 必填 */
export const holdContentHit = (id: ID, body: { until?: ISOTime; reason: string; release?: boolean }, opts?: RequestOptions) =>
  http.post<HitDetail>(p`/admin/content-hits/${id}/hold`, body, opts)
/** 解除关联 Key 的平台停用（note 必填）：Key 仍停用，由买家自己决定是否重新启用 */
export const unlockHitKey = (id: ID, body: { note: string }, opts?: RequestOptions) =>
  http.post<HitDetail>(p`/admin/content-hits/${id}/unlock-key`, body, opts)

// ---------------- 阿里云 AI 安全护栏模式与费用看板

export type GuardMode = 'off' | 'sample' | 'always'

export interface GuardState {
  mode: GuardMode
  /** 抽检比例 0～100 */
  percent: number
  /** 重点用户全量送检的回看天数（0 = 不设重点用户） */
  watch_days: number
  /** 单价：元 / 万次 */
  price_per_10k: number
  /** 是否已配置阿里云 AI 安全护栏（没配时只能保持关闭） */
  configured: boolean
  today_calls: number
  month_calls: number
  /** 估算费用（元，两位小数） */
  est_cost_today: number
  est_cost_month: number
}

export const getGuard = (opts?: RequestOptions) => http.get<GuardState>('/admin/content-safety/guard', opts)
/** 切换护栏模式：写审计、不需要两人复核；没配置护栏且 mode ≠ off 时 400 */
export const putGuard = (body: { mode: GuardMode; percent?: number; watch_days?: number }, opts?: RequestOptions) =>
  http.put<GuardState>('/admin/content-safety/guard', body, opts)

// ---------------- 平台敏感词库

export type WordCategory = 'politics' | 'porn' | 'violence' | 'contraband' | 'fraud' | 'other'

export interface WordItem {
  id: ID
  /** 规范化后的词（大小写、全角半角、空白与分隔符已统一） */
  word: string
  category: WordCategory
  category_label: string
  enabled: boolean
  note: string
  created_by: string
  created_at: ISOTime
  updated_at: ISOTime
}

export interface WordQuery extends PageQuery {
  q?: string
  category?: WordCategory
  enabled?: 'true' | 'false'
}

export interface WordImportResult {
  added: number
  skipped_duplicate: number
  /** 出错的行号（从 1 起） */
  bad_lines: number[]
}

export const listWords = (q?: WordQuery, opts?: RequestOptions) => http.get<Page<WordItem>>('/admin/content-safety/words', { ...opts, query: { ...q } })
/** 新增：重复时 409「词库已有该词」 */
export const addWord = (body: { word: string; category: WordCategory; note?: string }, opts?: RequestOptions) =>
  http.post<WordItem>('/admin/content-safety/words', body, opts)
/** 改分类、停用 / 启用、备注；不改词本身（改词 = 停用后新增） */
export const updateWord = (id: ID, body: { category?: WordCategory; enabled?: boolean; note?: string }, opts?: RequestOptions) =>
  http.patch<WordItem>(p`/admin/content-safety/words/${id}`, body, opts)
/** 批量导入：每行一个词，可在行尾用制表符或英文逗号带分类；单次最多 5000 行 */
export const importWords = (body: { text: string; default_category: WordCategory }, opts?: RequestOptions) =>
  http.post<WordImportResult>('/admin/content-safety/words/import', body, opts)
