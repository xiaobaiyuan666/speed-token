/**
 * 运营总览：大盘、挂牌健康度、引擎与对账、出站代理拒绝记录。
 * 强制暂停接口在 reviews.ts（forcePauseListing）。
 * egress/denied 属于风控事件，由运营总览页展示。
 *
 * 字段以后端为准：server/internal/report/admin.go（overview）、market/admin.go（market、health）、
 * admin/engine.go（engine）、billing/module.go（reconcile）、risk/module.go（egress）。
 * 权限：overview 全部后台角色（金额类字段对运营为 null）；market 仅运营；engine 状态与同步任务运营、财务（只读）、超管，重试运营、超管；reconcile 运营、财务（处理仅财务）；egress 运营、超管。
 */
import { http, p, type RequestOptions } from '../http'
import type { ID, ISOTime, Micro, MicroPerMTok, Origin, Page, PageQuery, Ppm, SourceTag } from '../types'

export type OverviewRange = 'today' | 'yesterday' | '7d' | '30d' | 'custom'

export interface AdminOverviewCards {
  active_buyers: number
  /** 注册数 */
  new_users: number
  /** 新增买方：统计区间内首次产生计费调用的用户 */
  new_buyers?: number
  active_sellers: number
  buy_and_sell_users: number
  req_n: number
  success_n: number
  /** 样本为 0 时 null */
  error_rate_ppm: Ppm | null
  /** 以下金额类只给财务、超管，运营为 null */
  gross_micros: Micro | null
  third_party_gross_micros: Micro | null
  platform_fee_micros: Micro | null
  recharge_micros: Micro | null
  recharge_count: number | null
  /**
   * 自营毛利（只给财务、超管）：自营成交额 − 按挂牌当前成本单价估算的上游成本。
   * 成本未知的挂牌（不属于上游平台、平台采购挂牌、模型没有成本基准价）不计入毛利，其成交额在 self_cost_unknown_gross_micros。
   * 旧后端没有这些字段时为 undefined（不显示卡片）。
   */
  self_gross_micros?: Micro | null
  self_costed_gross_micros?: Micro | null
  self_cost_micros?: Micro | null
  self_profit_micros?: Micro | null
  self_margin_ppm?: Ppm | null
  self_cost_unknown_gross_micros?: Micro | null
  /** 成本未知的成交额按原因分列：not_upstream 不属于上游平台、po_item 平台采购挂牌、no_basis 模型没有成本基准价 */
  self_cost_unknown_by_reason?: Partial<Record<'not_upstream' | 'po_item' | 'no_basis', Micro>> | null
  /** 有自营挂牌遇到没有生效的平台默认服务费率（已按 0 费率计算成本） */
  self_no_fee_rule?: boolean | null
}

export interface OverviewTrendPoint {
  /** YYYY-MM-DD（北京时间） */
  day: string
  req_n: number
  success_n: number
  gross_micros: Micro | null
  platform_fee_micros: Micro | null
  recharge_micros: Micro | null
  income_transfer_micros: Micro | null
}

export interface OverviewTopModel {
  model_code: string
  gross_micros: Micro
  req_n: number
  share_ppm: Ppm | null
}

export interface OverviewSellerRank {
  rank: number
  seller_id: ID
  /** 企业名称 / 脱敏个人姓名 / 展示名 / 脱敏手机号 */
  seller_name?: string | null
  kyc_type: 'none' | 'individual' | 'enterprise'
  self_operated: boolean
  gross_micros: Micro
  platform_fee_micros: Micro
  req_n: number
  success_rate_7d_ppm: Ppm | null
  /** 最大单一买方占比 */
  top_buyer_share_ppm: Ppm | null
}

export interface AbnormalListing {
  listing_id: ID
  short_code: string
  model_code: string
  asset_name: string
  asset_id?: ID
  seller_id: ID
  /** 同 OverviewSellerRank.seller_name */
  seller_name?: string | null
  seller_kyc_type: 'none' | 'individual' | 'enterprise'
  source_tag: SourceTag
  status: string
  /** normal / degraded / fallback */
  quality_tier: string
  paused_by: string | null
  pause_reason: string | null
  success_rate_1h_ppm: Ppm | null
  success_rate_7d_ppm: Ppm | null
  ttft_p50_1h_ms: number | null
  last_verdict: 'pass' | 'fail' | 'gray' | null
  last_verified_at: ISOTime | null
}

export interface ListingHealth {
  total: number
  normal: number
  /** 含兜底层 */
  degraded: number
  paused: number
  official: number
  relay: number
  abnormal: AbnormalListing[]
}

export interface OverviewVerification {
  verify_runs: number
  verify_failed: number
  listed_listings: number
  sampled_listings_24h: number
  fingerprint_hits: number
  meter_alerts: number
  platform_billed_n: number
  estimated_n: number
}

export interface AdminTodo {
  type: string
  count: number
  amount_micros?: Micro
  oldest_at?: ISOTime
  breakdown?: Record<string, number>
  /** 跳转目标（带页签与筛选：tab / sub / status，与各页页签名逐项对齐） */
  target: string
  /** 有处理时限的类型（上架 24 小时、退款 1 个工作日、结算 3 个工作日、争议 1 个工作日）：最长等待那单的到期时间 */
  due_at?: ISOTime
  /** 已超期 */
  overdue?: boolean
  /** 剩余不到时限的四分之一 */
  due_soon?: boolean
  /** 前端按 type 补的中文事项名（后端不返回） */
  label: string
}

/** GET /admin/todos 的响应（顶栏轮询；按角色过滤同运营总览） */
export interface AdminTodosResp {
  items: AdminTodo[]
  /** 各项数量之和 */
  total: number
  /** 已超期的类型数 */
  overdue_types: number
  due_soon_types: number
  /** 我发起、在等别人处理的（灰色只读） */
  waiting: WaitingTodo[]
}

/** 「我发起、等别人」的一类 */
export interface WaitingTodo {
  type: string
  title: string
  count: number
  amount_micros?: Micro
  oldest_at?: ISOTime
  target: string
}

export interface AdminOverview {
  range: OverviewRange
  from: string
  to: string
  role: 'ops' | 'finance' | 'super'
  cards: AdminOverviewCards
  /** 「最大单一买方占比」标红阈值，即配置 buyer_concentration_max_ppm */
  buyer_concentration_max_ppm?: Ppm
  trend: OverviewTrendPoint[]
  /** 财务、超管 */
  top_models: OverviewTopModel[] | null
  top_sellers: OverviewSellerRank[] | null
  /** 运营、超管 */
  health: ListingHealth | null
  verification: OverviewVerification | null
  /** 近 7 天新用户体验额度（财务、超管）。固定近 7 天，不跟随时间范围 */
  trial_credit?: OverviewTrialCredit | null
  todos: AdminTodo[]
  /** 带 ?with_today=1 时附带「今天」的卡片（工作台只取一次近 7 天数据，「今天」从中取） */
  today_cards?: AdminOverviewCards
}

/** 运营总览「近 7 天体验额度」（server/internal/report/admin.go TrialCreditStats） */
export interface OverviewTrialCredit {
  granted_users: number
  granted_micros: number
  /** 每人最多算到发放额 */
  used_micros: number
  /** 领了额度且之后有充值到账的人数 */
  converted_users: number
  /** 没发的次数：disabled / no_device / device / ip_daily / daily_total / related（关联账号） */
  skipped: Record<string, number>
}

/** 待办 type → 事项名（待办事项示例） */
export const TODO_LABEL: Record<string, string> = {
  listing_reviews: '上架审核',
  kyc_reviews: '实名审核',
  disputes: '争议待裁决',
  risk_events: '风控事件待处理',
  trust_appeals: '申诉待处理',
  supplier_apps_initial: '供应商申请待初审',
  po_supplier_invoices: '供应商发票待核对',
  offline_recharge_entry: '对公转账待入账',
  offline_recharge_review: '对公转账待复核',
  recharge_abnormal: '充值异常待处理',
  refund_reviews: '退款需人工处理',
  recharge_handoffs: '充值单转人工',
  settlement_reviews: '结算申请待审核',
  settlement_payouts: '结算申请待付款',
  income_transfer_reviews: '转入余额待审核',
  adjustment_reviews: '调账待复核',
  statements_disputed: '对账单有异议',
  reconcile_mismatches: '对账差异',
  account_suspects: '疑似关联待确认（有成交）',
  auto_reviews: '自动处理复核申请', // 与争议的「争议复核申请」区分
  // 财务待办
  po_system_drafts: '系统起草的采购单待核对提交',
  po_payments_due: '采购付款待登记',
  po_review: '采购单待财务复核',
  po_approve: '采购单待超管审批',
  po_payments_review: '采购付款登记待复核',
  po_top_ups: '追加预付待审批',
  po_sale_prices: '自营售价待复核',
  po_deductions_approve: '采购扣款待超管审批',
  supplier_apps_review: '供应商申请待复核',
  po_deductions_review: '采购扣款待确认',
  po_statements_to_invoice: '采购对账单逾期未开票',
  po_statements_to_pay: '付款批次生成失败',
  po_overdue_recovery: '采购追偿已逾期',
  payout_accounts_pending: '收款账户待验证',
  recharge_duplicates: '重复支付待退回',
  statements_to_lock: '对账单已确认待锁定',
  invariant_mismatches: '每日核对不平',
  po_invariant_mismatches: '采购单台账核对不平',
  recharge_double_returns: '疑似重复退回',
  // 人工处理队列
  po_deductions_appealed: '扣款申辩待裁定',
  po_statements_disputed: '采购对账单有异议',
  po_low_balance: '采购单预付余额低',
  po_terminate_suggested: '采购单建议终止',
  related_party_leads: '关联交易线索待处理',
  // 免审抽查由系统按抽检结果出结论，不再是待办
  paused_reviews: '暂停待复核',
  disputes_escalated: '争议裁决超期（已升级超管）',
  // 认定程序
  cases_to_conclude: '认定程序待出结论',
  settlement_failed: '结算付款失败须人工处理',
  // 财务事项
  statements_late_disputed: '视为确认的对账单有异议',
  bank_rows_matched: '银行文件已配上，待核对提交',
  bank_rows_unmatched: '银行文件有配不上的行',
  bank_late_arrivals: '对公订单关单后到账',
  buyer_invoices: '买家开票待处理',
  buyer_invoices_red: '买家发票需冲红或改开',
  catalog_gaps: '待收录模型',
  contact_requests: '用户留言待回复',
  // 平台自己货源的降幅异常与改价待确认（仅超管，落到「上游平台」页）
  upstream_pending: '上游待确认',
  selfop_paused: '自营挂牌暂停',
}

/** 金额类待办（工作台按金额筛选只看这些） */
export const isMoneyTodo = (t: { amount_micros?: number }) => t.amount_micros !== undefined && t.amount_micros !== null

/** 待办 breakdown 的中文名 */
export const TODO_BREAKDOWN_LABEL: Record<string, string> = {
  // 实名审核按主体类型拆分（原来直接显示英文码 individual / enterprise）
  individual: '个人',
  enterprise: '企业',
  retest: '待登记复测',
  blocked: '系统检查被拦',
  open: '待受理',
  arbitrating: '待裁决',
  appeal: '争议复核申请', // 争议的买家 / 卖家复核申请
  first: '待首审',
  second: '待复核',
  recheck: '供应商申请人工查验',
  accounting: '会计',
  procurement: '采购',
  gray: '存疑待复核',
  repeated: '反复出现',
  l3: 'L3 处置（4 小时内）',
  overdue: '已超期',
  requested: '待导出',
  exported: '待回填发票号',
  seller_requested: '卖家申请',
  // 上架审核转人工原因（review/auto_approve.go Route*；旧原因码只在历史单里）
  verdict_not_pass: '验真未通过',
  identity_gray: '模型一致性存疑（平台自营）',
  first_listing_baseline: '首个上架采集基线',
  official_impersonation: '疑似仿冒官方域名',
  violation_history: '有违规记录',
  below_market_half: '低于同模型最低价一半',
  host_paused_recent: '主机名近期被暂停',
  overhead_increased: '附加提示词明显变大',
  risk_tag: '带风险标签',
  seller_too_new: '开通不满 14 天',
  seller_opt_out: '卖家禁止免审',
  name_check: '名称或简介不合规',
  new_relay_host: '新的中转主机名',
  audit_overdue: '有超期未处理的抽查',
  // 「上游待确认」
  anomaly: '降幅异常待确认',
  need_seller: '改价待确认',
}

/**
 * GET /admin/overview?range=today|yesterday|7d|30d|custom&from=&to=
 * 总览页的待办条用它；顶栏改读 getAdminTodos。返回前补上 todos[].label。
 */
export async function getAdminOverview(opts?: RequestOptions): Promise<AdminOverview> {
  const r = await http.get<Omit<AdminOverview, 'todos'> & { todos: Omit<AdminTodo, 'label'>[] | null }>('/admin/overview', opts)
  return { ...r, todos: (r?.todos ?? []).map((t) => ({ ...t, label: TODO_LABEL[t.type] ?? t.type })) }
}

export type TradeView = 'gross' | 'active'
export type TradeOwnership = 'self' | 'third'
export interface TradeSeller {
  seller_id: ID
  seller_name: string | null
  ownership: TradeOwnership | 'unknown'
  listings: number
  buyers: number
  gross_micros: Micro | null
  platform_fee_micros: Micro | null
}
export interface TradeCall {
  request_id: string
  request_time: ISOTime
  model_code: string
  gross_micros: Micro
  gift_micros: Micro
  purchase?: { order_id: ID; po_no: string; usage_id: ID; cost_micros: Micro | null }
}
export type TradePage<T> = Page<T> & { gross_micros: Micro | null }
type TradeQuery = PageQuery & Pick<AdminOverview, 'from' | 'to'>
export const getTradeSellers = (q: TradeQuery & { view: TradeView; ownership?: TradeOwnership }) =>
  http.get<TradePage<TradeSeller>>('/admin/overview/sellers', { query: { ...q }, silent: true })
export const getTradeCalls = (q: TradeQuery & { seller_id: ID }) =>
  http.get<TradePage<TradeCall>>('/admin/overview/trades', { query: { ...q }, silent: true })

/**
 * GET /admin/todos：只返回待办（顶栏每 60 秒与切换路由时刷新，不再拉整个大盘）；返回前补上 label。
 */
export async function getAdminTodos(opts?: RequestOptions & { role?: 'ops' | 'finance' }): Promise<AdminTodosResp> {
  const r = await http.get<Omit<AdminTodosResp, 'items'> & { items: Omit<AdminTodo, 'label'>[] | null }>('/admin/todos', {
    ...opts,
    query: opts?.role ? { role: opts.role } : undefined,
  })
  return { ...r, items: (r?.items ?? []).map((t) => ({ ...t, label: TODO_LABEL[t.type] ?? t.type })), waiting: r?.waiting ?? [] }
}

/** 行情管理视图的一行（market/admin.go AdminModel） */
export interface AdminMarketRow {
  model_code: string
  display_name: string
  vendor: string
  origin: Origin
  status: 'enabled' | 'disabled'
  baseline_version: string | null
  min_price_in_micros_per_m: MicroPerMTok | null
  min_price_out_micros_per_m: MicroPerMTok | null
  ref_price_in_micros_per_m: MicroPerMTok
  ref_price_out_micros_per_m: MicroPerMTok
  listing_count: number
  official_count: number
  relay_count: number
  success_rate_24h_ppm: Ppm | null
  ttft_p50_24h_ms: number | null
  volume_24h_tokens: number
  listed: number
  paused: number
  pending_review: number
  verifying: number
  degraded: number
  meter_dev_24h: number
  estimated_24h: number
  sample_anomalies_24h: number
}

export interface AdminMarket {
  computed_at: ISOTime
  min_samples: number
  items: AdminMarketRow[]
  health: ListingHealth
  top_models_by_volume: { model_code: string; volume_24h_tokens: number; share_ppm: Ppm }[]
}

/** 仅运营、超管 */
export const getAdminMarket = (opts?: RequestOptions) => http.get<AdminMarket>('/admin/market', opts)

export interface EngineStatus {
  checked_at: ISOTime
  healthy: boolean
  instances: { name: string; healthy: boolean; latency_ms: number | null; error: string | null; checked_at: ISOTime }[]
  sync: {
    pending: number
    running: number
    succeeded: number
    failed: number
    abandoned: number
    /** 待执行 + 执行中 + 失败 */
    backlog: number
    oldest_pending_at: ISOTime | null
    last_succeeded_at: ISOTime | null
    failed_by_kind: { kind: string; count: number }[]
  }
  sync_backlog: number
  /** LISTED + PAUSED 的挂牌应有 deployment / 已同步 */
  deployments: { expected: number; synced: number }
  buyers: { total: number; engine_ready: number }
  usage_callback: { last_5m: number; last_received_at: ISOTime | null }
  reconcile: { watermark: ISOTime | null; daily_watermark: ISOTime | null; last_run_at: ISOTime | null; last_mismatched: number | null }
  reconcile_watermark: ISOTime | null
  /** instances / instances_healthy：上游出站代理健康检查得出的实例数与健康数 */
  egress: { proxy_configured: boolean; denied_1h: number; last_denied_at: ISOTime | null; instances?: number; instances_healthy?: number }
  egress_proxy_healthy: boolean
  last_rebuild: Record<string, unknown> | null
}

export type SyncTaskStatus = 'pending' | 'running' | 'succeeded' | 'failed' | 'abandoned'

export interface SyncTask {
  id: ID
  kind: string
  object_id: string
  object_version: number
  depends_on: ID | null
  status: SyncTaskStatus
  attempts: number
  next_run_at: ISOTime | null
  last_error: string | null
  locked_by: string | null
  created_at: ISOTime
  updated_at: ISOTime
}

export interface ReconcileDiff {
  id: ID
  /** token_mismatch token 数不一致；amount_mismatch 金额不一致；unpriced 未定价；listing_sum 挂牌汇总不一致 */
  kind: 'token_mismatch' | 'amount_mismatch' | 'unpriced' | 'listing_sum'
  request_id: string
  usage_record_id: ID | null
  listing_id: ID | null
  detail: Record<string, unknown> | null
  status: 'open' | 'resolved'
  resolution: string | null
  resolve_action: ReconcileAction | null
  resolved_by: ID | null
  resolved_at: ISOTime | null
  /** 系统自动关闭（补录一致 / 容差关闭） */
  auto_rule?: string | null
  created_at: ISOTime
}

export type ReconcileAction = 'release_hold' | 'keep_hold' | 'note'

export interface ReconcileRun {
  id: ID
  kind: 'incremental' | 'daily'
  window_start: ISOTime
  window_end: ISOTime
  scanned: number
  backfilled: number
  mismatched: number
  callback_only: number
  amount_diff_micros: Micro
  started_at: ISOTime
  finished_at: ISOTime | null
}

export interface ReconcilePage extends Page<ReconcileDiff> {
  watermark: ISOTime | null
  callbacks_last_5m: number
  pending_backfill: number
  open_diffs: number
  runs: ReconcileRun[]
}

export interface EgressDenied {
  id: ID
  host: string
  port: number | null
  ip: string | null
  reason: string
  asset_id: ID | null
  listing_id: ID | null
  created_at: ISOTime
}

export interface RebuildResult {
  rebuild_id: string
  started_at: ISOTime
  finished_at: ISOTime
  sources: { [k: string]: unknown }[]
  total: number
  superseded_failed: number
}

/** fresh=true（页面上的「刷新」）时带 ?fresh=1，后端重新探活、不复用 15 秒内的结果 */
export const getEngineStatus = (opts?: RequestOptions, fresh = false) =>
  http.get<EngineStatus>('/admin/engine/status', fresh ? { ...opts, query: { ...opts?.query, fresh: '1' } } : opts)
export const listSyncTasks = (q?: PageQuery & { status?: SyncTaskStatus; kind?: string; object_id?: string }, opts?: RequestOptions) =>
  http.get<Page<SyncTask>>('/admin/engine/sync-tasks', { ...opts, query: { ...q } })
/** 只允许失败、放弃的任务 */
export const retrySyncTask = (id: ID) => http.post<SyncTask>(p`/admin/engine/sync-tasks/${id}/retry`)
/** 仅超管，二次确认（confirm: true），原因必填 */
export const rebuildEngine = (body: { reason: string }) =>
  http.post<RebuildResult>('/admin/engine/rebuild', { ...body, confirm: true }, { idempotencyKey: true })
export const listReconcile = (q?: PageQuery & { status?: ReconcileDiff['status']; kind?: ReconcileDiff['kind'] }, opts?: RequestOptions) =>
  http.get<ReconcilePage>('/admin/reconcile', { ...opts, query: { ...q } })
/** 仅财务（含超管）；处理结论必填 */
export const resolveReconcile = (id: ID, body: { action: ReconcileAction; resolution: string }) =>
  http.post<ReconcileDiff>(p`/admin/reconcile/${id}/resolve`, body)
export const listEgressDenied = (q?: PageQuery & { host?: string; listing_id?: ID; asset_id?: ID }, opts?: RequestOptions) =>
  http.get<Page<EgressDenied>>('/admin/egress/denied', { ...opts, query: { ...q } })

/** 转化漏斗按注册用户统计，首次充值可早于首次成功调用 */
export interface FunnelStep {
  key: 'registered' | 'first_call' | 'first_recharge' | 'retained_7d'
  label: string
  count: number
  /** 首次到账晚于首次成功请求发起的人数，旧接口不返回。 */
  after_first_call_count?: number
  base: number
}
export interface Funnel {
  days: 7 | 30 | 90
  from: string
  steps: FunnelStep[]
  median_first_call_minutes: number | null
}
export const getAdminFunnel = (days: 7 | 30 | 90, opts?: RequestOptions) => http.get<Funnel>('/admin/funnel', { ...opts, query: { days } })

export interface GiftFlowMetrics {
  buyers: number
  calls: number
  spent_micros: Micro
  returned_micros: Micro
  net_micros: Micro
  review_calls: number
}
export type GiftFlowRow = GiftFlowMetrics & { label: string }
export interface GiftFlow {
  from: string
  to: string
  total: GiftFlowMetrics
  days: GiftFlowRow[]
  models: GiftFlowRow[]
}
export const getGiftFlow = (days: 7 | 30) => http.get<GiftFlow>('/admin/gift-flow', { query: { days }, silent: true })

export interface GiftReviewRow {
  request_id: string
  request_time: string
  model_code: string
  spent_micros: Micro
  returned_micros: Micro
  reasons: ('seller' | 'missing' | 'parties' | 'refund')[]
}
export const getGiftReview = (days: 7 | 30, cursor?: string) =>
  http.get<{ items: GiftReviewRow[]; next_cursor?: string }>('/admin/gift-flow/review', {
    query: { days, cursor }, silent: true,
  })
