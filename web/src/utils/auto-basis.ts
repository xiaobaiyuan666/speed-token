/**
 * 系统自动处理的「依据」（auto_actions.basis、审计日志 auto_basis）给人看的写法：
 * 认识的键换成中文名，金额（*_micros）按元、比例（*_ppm）按 %、开关按是 / 否、时间按北京时间；
 * 不认识的键、嵌套结构不在列表里显示，留在「原始数据」折叠区。
 */

/** 依据里常见键的中文名 */
export const BASIS_LABEL: Record<string, string> = {
  amount_micros: '金额',
  payable_micros: '应结金额',
  net_payable_micros: '净应结金额',
  offer_amount_micros: '部分退款金额',
  amount_diff_micros: '金额差',
  tolerance_micros: '金额容差',
  po_payable_balance_micros: '采购应付余额',
  daily_used_micros: '当日已用',
  daily_cap_micros: '当日限额',
  threshold: '阈值',
  token_diff: 'token 差',
  tolerance_tokens: 'token 容差',
  order_no: '订单号',
  channel_trade_no: '渠道流水号',
  order_channel_trade_no: '订单渠道流水号',
  request_id: '请求 ID',
  usage_record_id: '用量记录',
  import_no: '导入批次',
  created_at: '创建时间',
  valid_to: '有效期至',
  buyer_deadline: '买家表态截止',
  appeal_deadline: '申请复核截止',
  expire_days: '自动关闭天数',
  lead_days: '提前天数',
  days_full: '整月天数',
  days_from: '起始日期',
  check_day: '核对日期',
  check_ok: '核对平衡',
  voucher_uploaded: '已上传凭证',
  confirm_submitted: '已提交经办',
  chosen_by_seller: '卖家已选择',
  after_lock: '锁定后操作',
  pause_reason: '暂停原因',
  verify_status: '核验结果',
  verify_note: '核验说明',
  retry_no: '第几次重试',
  retry_max: '最多重试次数',
  channel_error: '渠道错误',
  hit_count: '命中次数',
  window_hours: '统计窗口（小时）',
  related_hit_entries: '关联命中明细数',
  held_entries: '暂挂明细数',
  accepted: '已受理',
  appealed: '已申辩',
  changed: '有变更',
  skipped: '已跳过',
  pending: '待处理',
  app_kind: '申请类型',
}

export interface BasisRow {
  label: string
  value: string
}

const ISO_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}/

function yuan(micros: number): string {
  const v = micros / 1_000_000
  return `¥${v.toLocaleString('en-US', { minimumFractionDigits: v % 1 === 0 ? 0 : 2, maximumFractionDigits: 2 })}`
}

function beijing(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  const b = new Date(d.getTime() + 8 * 3_600_000)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${b.getUTCFullYear()}-${p(b.getUTCMonth() + 1)}-${p(b.getUTCDate())} ${p(b.getUTCHours())}:${p(b.getUTCMinutes())}`
}

function showValue(key: string, v: unknown): string | null {
  if (v === null || v === undefined) return '—'
  if (typeof v === 'boolean') return v ? '是' : '否'
  if (typeof v === 'number') {
    if (key.endsWith('_micros')) return yuan(v)
    if (key.endsWith('_ppm')) return `${+(v / 10_000).toFixed(4)}%`
    return v.toLocaleString('zh-CN')
  }
  if (typeof v === 'string') return ISO_RE.test(v) ? beijing(v) : v
  return null
}

/** 依据拆成「中文名 → 值」的行与是否还有未翻译的内容（有则界面给「原始数据」折叠区）。 */
export function basisRows(basis: unknown): { rows: BasisRow[]; hasRaw: boolean } {
  if (!basis || typeof basis !== 'object' || Array.isArray(basis)) return { rows: [], hasRaw: basis !== null && basis !== undefined }
  const rows: BasisRow[] = []
  let hasRaw = false
  for (const [k, v] of Object.entries(basis as Record<string, unknown>)) {
    const label = BASIS_LABEL[k]
    const value = label ? showValue(k, v) : null
    if (label && value !== null) rows.push({ label, value })
    else hasRaw = true
  }
  return { rows, hasRaw }
}

/** 自动处理对象类型的中文名 */
export const OBJECT_TYPE_LABEL: Record<string, string> = {
  acct_month: '月度凭证',
  api_key: 'API Key',
  buyer_bill: '买家账单',
  dispute: '争议',
  identity_verification: '实名认证',
  listing: '挂牌',
  listing_review: '上架审核',
  payout_account: '收款账户',
  po_deduction: '采购扣款',
  po_sale_price: '自营售价',
  po_statement: '采购对账单',
  po_supplier_invoice: '采购专票',
  purchase_order: '采购单',
  recharge_order: '充值订单',
  recharge_refund: '充值退款',
  recharge_return: '原路退回',
  reconcile_diff: '对账差异',
  risk_event: '风控事件',
  settlement_request: '结算申请',
  statement: '对账单',
  supplier_application: '供应商入驻',
  trust_appeal: '卖家申诉',
  wallet: '钱包',
  user: '用户',
  setting: '系统设置',
  staff: '后台账号',
  model: '模型',
  official_endpoint: '官方端点',
  service_fee_rule: '服务费率',
  fee_rebate: '服务费返还',
  adjustment: '调账',
  init_import: '数据导入',
  catalog_gap: '待收录模型',
  agreement_version: '协议版本',
  announcement: '公告',
  status_incident: '服务状态公告',
  invoice: '发票',
  baseline: '验真基线',
}

export const objectTypeLabel = (t: string | null | undefined) => (t ? (OBJECT_TYPE_LABEL[t] ?? t) : '—')

/** 系统内置规则按关键词筛选（规则名称与说明，忽略大小写）；运行监控 › 自动处理的「搜索规则」 */
export function filterAutoRules<T extends { label: string; desc?: string | null }>(rules: T[], keyword: string): T[] {
  const kw = keyword.trim().toLowerCase()
  if (!kw) return rules
  return rules.filter((r) => (r.label + (r.desc ?? '')).toLowerCase().includes(kw))
}
