import type { SellerListing } from '../api/console/sell-listings'

/**
 * 待办展示的纯函数（工作台、卖家挂牌「怎么办」）。不依赖 Vue 与接口，便于单测（tests/todo-view.test.ts）。
 */

/** 等了多久：3天2时 / 5时12分 / 8分 */
export function waitText(since: string | null | undefined, now = Date.now()): string {
  if (!since) return '—'
  const ms = Math.max(0, now - new Date(since).getTime())
  const m = Math.floor(ms / 60_000)
  const d = Math.floor(m / 1440)
  const h = Math.floor((m % 1440) / 60)
  if (d > 0) return `${d}天${h}时`
  if (h > 0) return `${h}时${m % 60}分`
  return `${m}分`
}

/** 待办分组（草图 6.1）：已超期 / 即将到期 / 其他 */
export function groupOf(t: { overdue?: boolean; due_soon?: boolean }): 'overdue' | 'soon' | 'other' {
  return t.overdue ? 'overdue' : t.due_soon ? 'soon' : 'other'
}

export interface TodoFilter {
  type?: string
  overdueOnly?: boolean
  /** 金额下限（元）；填了只看带金额且不小于它的 */
  minYuan?: number | null
}

/** 工作台「待我处理」的筛选（类型、只看超期、金额 ≥） */
export function filterTodos<T extends { type: string; overdue?: boolean; amount_micros?: number }>(list: T[], f: TodoFilter): T[] {
  return list.filter((t) => {
    if (f.type && t.type !== f.type) return false
    if (f.overdueOnly && !t.overdue) return false
    if (f.minYuan !== undefined && f.minYuan !== null && f.minYuan > 0) {
      if (t.amount_micros === undefined || t.amount_micros === null || t.amount_micros < f.minYuan * 1_000_000) return false
    }
    return true
  })
}

/** 排序：等待最久（oldest_at 早的在前）/ 金额最大 / 数量最多 */
export type TodoSort = 'oldest' | 'amount' | 'count'
export function sortTodos<T extends { oldest_at?: string; amount_micros?: number; count: number }>(list: T[], by: TodoSort): T[] {
  const out = [...list]
  const ts = (t: T) => (t.oldest_at ? new Date(t.oldest_at).getTime() : Number.MAX_SAFE_INTEGER)
  if (by === 'amount') out.sort((a, b) => (b.amount_micros ?? -1) - (a.amount_micros ?? -1) || ts(a) - ts(b))
  else if (by === 'count') out.sort((a, b) => b.count - a.count || ts(a) - ts(b))
  else out.sort((a, b) => ts(a) - ts(b))
  return out
}

/** 卖家挂牌被暂停后「怎么办」：一句话 + 主按钮 */
export type PauseAction = 'replace_key' | 'retest' | 'lower_price' | 'reprice' | 'explain' | 'none' | 'resume' | 'contact'
export interface PauseGuide {
  text: string
  action: PauseAction
  label: string
}

/** 亏损暂停（upstream_cost）的卖家侧说明 */
export const UPSTREAM_COST_PAUSE_GUIDE = '上游成本高于净收入，已暂停；把售价调到建议价以上即自动恢复'

export function pauseGuide(reason: string | null | undefined, retestAt?: string | null): PauseGuide {
  const at = retestAt ? new Date(retestAt) : null
  const hhmm = at ? `${String(at.getHours()).padStart(2, '0')}:${String(at.getMinutes()).padStart(2, '0')}` : ''
  switch (reason) {
    case 'upstream_auth':
      return { text: '上游 Key 失效或欠费，更换 Key 后系统自动重新验真', action: 'replace_key', label: '更换 Key' }
    case 'unavailable':
    case 'idle':
    case 'low_success':
    case 'address': {
      const what = reason === 'idle' ? '7 天没有成功请求' : reason === 'low_success' ? '成功率过低' : reason === 'address' ? '地址检查没通过' : '连接失败'
      return {
        text: at ? `${what}，系统将于 ${hhmm} 自动重测，通过后自动恢复` : `${what}，修好后点「立即重测」，通过后自动恢复`,
        action: 'retest',
        label: '立即重测',
      }
    }
    case 'price_cap':
      return { text: '挂牌价高于限价上限，降到上限以内即可恢复', action: 'lower_price', label: '降到上限' }
    case 'upstream_cost':
      // 亏损暂停：重新验真解不了，改价后自动恢复
      return { text: UPSTREAM_COST_PAUSE_GUIDE, action: 'reprice', label: '按建议价改价' }
    case 'fingerprint':
    case 'metering':
    case 'reconcile':
    case 'overhead':
      return { text: '平台在人工复核，请提交说明材料，复核通过后由运营解除', action: 'explain', label: '提交说明' }
    case 'po_exclusive':
      return { text: '独家采购结束后自动恢复', action: 'none', label: '' }
    case 'po_exhausted':
      return { text: '采购预付已用完，续付或允许超额后恢复', action: 'none', label: '' }
    case 'po_supplier':
      return { text: '账号和卖出能力恢复后由采购单自动恢复', action: 'none', label: '' }
    case 'seller_frozen':
    case 'account_disabled':
      return { text: '卖出能力或账号恢复后可在这里恢复', action: 'resume', label: '恢复' }
    case 'operator':
      return { text: '被运营暂停，需运营解除；有疑问可以直接联系平台', action: 'contact', label: '联系平台' }
    case 'seller':
      return { text: '卖家暂停，可随时恢复', action: 'resume', label: '恢复' }
  }
  return { text: '请联系平台确认暂停原因', action: 'contact', label: '联系平台' }
}

type RecoveryInput = Pick<SellerListing, 'status' | 'pause_reason'> &
  Partial<Pick<SellerListing, 'paused_by' | 'recovery_task' | 'auto_retest' | 'scheduled_price' | 'pending_change'>>

export interface RecoveryGuide extends PauseGuide {
  stage: 'seller' | 'scheduled' | 'testing' | 'review' | 'waiting'
  next?: string
}

const waiting = (text: string, stage: RecoveryGuide['stage'] = 'waiting'): RecoveryGuide => ({ stage, text, action: 'none', label: '' })

/** 同一轮暂停只能有一个主要去向。实际任务优先于下一次计划，人工复核优先于旧的重测时间。 */
export function recoveryGuide(l: RecoveryInput, frozen = false): RecoveryGuide {
  if (l.status !== 'paused') return waiting('')
  const r = l.auto_retest
  const reason = l.pause_reason
  const task = l.recovery_task
  if (task) {
    const kind = task.kind === 'resume' ? '连通检测' : '重新验真'
    return waiting(kind + (task.status === 'running' ? '进行中' : '排队中'), 'testing')
  }
  if (reason === 'operator' || l.paused_by === 'operator') return { ...pauseGuide('operator'), stage: 'review' }
  if (reason?.startsWith('po_')) return { ...pauseGuide(reason), stage: 'waiting' }
  if (r?.review_needed || reason === 'metering' || reason === 'reconcile') {
    return { stage: 'review', text: r?.note_at ? '说明已提交，等待平台复核' : '等待平台复核，可提交处理说明',
      action: 'explain', label: r?.note_at ? '修改说明' : '提交说明' }
  }
  if (frozen) return waiting('卖出能力恢复后再处理')
  if (reason === 'upstream_auth' || r?.needs_new_key) {
    if (l.pending_change) return waiting('新配置验真中，生效后再检查上游')
    return { ...pauseGuide('upstream_auth'), stage: 'seller', text: '核对上游余额及 Key，有变更时换 Key 后重验' }
  }
  if (reason === 'seller' || reason === 'seller_frozen' || reason === 'account_disabled') {
    return { stage: 'seller', text: '连通检测通过后恢复接单', action: 'resume', label: '检测并恢复' }
  }
  if (reason === 'price_cap' || reason === 'upstream_cost') {
    if (l.scheduled_price) return { ...waiting('改价待生效，届时复查价格'), next: l.scheduled_price.effective_from }
    return { ...pauseGuide(reason), stage: 'seller' }
  }
  if (!['unavailable', 'low_success', 'idle', 'address', 'fingerprint', 'overhead'].includes(reason ?? '') ||
      (l.paused_by && l.paused_by !== 'system')) {
    return { stage: 'review', action: 'contact', label: '联系平台', text: '请联系平台确认恢复条件' }
  }
  if (r?.last_result === 'pending' || r?.last_result === 'running') {
    return waiting(r.last_result === 'running' ? '系统重测进行中' : '系统重测排队中', 'testing')
  }
  const retest = { action: 'retest', label: '立即重测' } as const
  if (r?.delist_at && Date.parse(r.delist_at) <= Date.now()) {
    return waiting('已到下架期限，请刷新确认挂牌状态')
  }
  if (r?.repeated) return { ...retest, stage: 'seller', text: '近期反复暂停，自动重测已停止，请修复后手动重测' }
  if (r?.enabled && r.next_at) {
    if (r.delist_at && Date.parse(r.next_at) >= Date.parse(r.delist_at)) {
      return { ...retest, stage: 'seller', text: '下次重测晚于下架期限，请及时手动重测' }
    }
    return { ...retest, stage: 'scheduled', text: r.budget_stopped_today ? '今日探测预算已用完，预计重测' : '预计自动重测', next: r.next_at }
  }
  return { ...retest, stage: 'seller', text: '修复上游后申请重新验真' }
}

export const retestResult = {
  pass: '通过', fail: '未通过', gray: '结果存疑', canceled: '已取消', error: '未出结论', pending: '排队中', running: '进行中',
} as const

/** 暂停第 N 天（从 1 起），满 maxDays 天自动下架 */
export function pauseDays(pausedAt: string | null | undefined, now = Date.now()): number | null {
  if (!pausedAt) return null
  return Math.floor(Math.max(0, now - new Date(pausedAt).getTime()) / 86_400_000) + 1
}

/* ---------- 工作台「今日待处理」四类 ---------- */

export type TodoCategory = 'review' | 'funds' | 'service' | 'alert'
export const TODO_CATEGORIES: { key: TodoCategory; title: string; hint: string }[] = [
  { key: 'review', title: '审核', hint: '上架、实名、资质、费率与设置复核' },
  { key: 'funds', title: '资金', hint: '充值入账、结算付款、调账、采购付款、开票' },
  { key: 'service', title: '售后', hint: '争议、退款、对账单异议、用户留言' },
  { key: 'alert', title: '告警', hint: '风控事件、内容安全、核对不平、自动处理熔断' },
]

const CATEGORY_OF: Record<string, TodoCategory> = {
  // 审核
  listing_reviews: 'review', kyc_reviews: 'review', paused_reviews: 'review',
  supplier_apps_initial: 'review', trust_appeals: 'review',
  catalog_gaps: 'review',
  auto_reviews: 'review', cases_to_conclude: 'review',
  po_system_drafts: 'review', supplier_apps_review: 'review',
  po_review: 'review', po_approve: 'review', po_sale_prices: 'review',
  upstream_pending: 'review',
  selfop_paused: 'alert', // 自营挂牌暂停
  // 资金
  offline_recharge_entry: 'funds', offline_recharge_review: 'funds', recharge_abnormal: 'funds', recharge_handoffs: 'funds',
  settlement_reviews: 'funds', settlement_payouts: 'funds', income_transfer_reviews: 'funds', adjustment_reviews: 'funds',
  po_payments_review: 'funds', po_top_ups: 'funds', po_deductions_approve: 'funds',
  po_supplier_invoices: 'funds', po_payments_due: 'funds', po_deductions_review: 'funds',
  po_statements_to_invoice: 'funds', po_statements_to_pay: 'funds',
  po_overdue_recovery: 'funds', po_low_balance: 'funds', payout_accounts_pending: 'funds', recharge_duplicates: 'funds',
  recharge_double_returns: 'funds', statements_to_lock: 'funds', settlement_failed: 'funds',
  bank_rows_matched: 'funds', bank_rows_unmatched: 'funds', bank_late_arrivals: 'funds',
  buyer_invoices: 'funds', buyer_invoices_red: 'funds',
  // 售后
  disputes: 'service', disputes_escalated: 'service', refund_reviews: 'service', contact_requests: 'service',
  statements_disputed: 'service', statements_late_disputed: 'service', po_statements_disputed: 'service', po_deductions_appealed: 'service',
  // 告警
  risk_events: 'alert', invariant_mismatches: 'alert', po_invariant_mismatches: 'alert', reconcile_mismatches: 'alert',
  account_suspects: 'alert', related_party_leads: 'alert', po_terminate_suggested: 'alert',
}

/** 待办类型所属的大类；没登记的新类型归「审核」（人工判断类最多） */
export const categoryOf = (type: string): TodoCategory => CATEGORY_OF[type] ?? 'review'

export interface CategorySummary {
  key: TodoCategory
  title: string
  hint: string
  /** 件数合计 */
  count: number
  /** 已超期的类型数 */
  overdueTypes: number
  /** 最早一单进入队列的时间 */
  oldestAt?: string
  /** 点卡片去哪：只有一类时直达该类的列表，否则回工作台按大类筛选 */
  target: string
  /** 按类型列出的件数（件数多的在前），卡片底部显示「上架审核 1 · 待收录模型 3」 */
  parts: { type: string; label: string; count: number }[]
}

/** 卡片底部一行：各类型件数，用「 · 」隔开 */
export const partsText = (parts: CategorySummary['parts']): string => parts.map((p) => `${p.label} ${p.count}`).join(' · ')

export function summarizeTodos<T extends { type: string; count: number; overdue?: boolean; oldest_at?: string; target: string; label?: string }>(list: T[]): CategorySummary[] {
  return TODO_CATEGORIES.map((c) => {
    const rows = list.filter((t) => categoryOf(t.type) === c.key && t.count > 0)
    const oldest = rows.map((t) => t.oldest_at).filter((x): x is string => !!x).sort((a, b) => new Date(a).getTime() - new Date(b).getTime())[0]
    return {
      ...c,
      count: rows.reduce((n, t) => n + t.count, 0),
      overdueTypes: rows.filter((t) => t.overdue).length,
      oldestAt: oldest,
      target: rows.length === 1 ? rows[0].target : `/admin/workbench?tab=mine&cat=${c.key}`,
      parts: rows.map((t) => ({ type: t.type, label: t.label || t.type, count: t.count })).sort((a, b) => b.count - a.count),
    }
  })
}

/* ---------- 上架审核「待审核」与工作台同一口径 ---------- */

/**
 * 系统还在确认中的上架审核单：转人工原因只有「首个上架采集基线拟合中」，由系统稍后自动判定。
 * 后端待办（server/internal/report/admin.go listing_reviews）不计这类单；上架审核页仍列出，灰色显示并标「系统确认中」。
 */
export function isSystemConfirming(reasons: readonly string[] | null | undefined): boolean {
  return !!reasons && reasons.length === 1 && reasons[0] === 'first_listing_fit_pending'
}

/** 某类待办当前件数（没有这一类时为 0）：上架审核「待审核」角标与工作台「审核」卡片都读这一个数 */
export function todoCount(list: readonly { type: string; count: number }[], type: string): number {
  return list.find((t) => t.type === type)?.count ?? 0
}

/**
 * 单管理员模式下工作台「待审批」表格已逐单列出的类型（调账、入账等复核单），不再在上方分组里重复出现。
 * 只去掉表格里已经列全的类型：表格每类最多列若干条，没列全的照常保留在分组里，免得漏单。
 */
export function withoutListedApprovals<T extends { type: string; count: number }>(list: T[], approvals: readonly { type: string }[]): T[] {
  if (!approvals.length) return list
  const listed = new Map<string, number>()
  for (const a of approvals) listed.set(a.type, (listed.get(a.type) ?? 0) + 1)
  return list.filter((t) => (listed.get(t.type) ?? 0) < t.count)
}
