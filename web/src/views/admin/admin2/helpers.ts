/**
 * 管理端 –（admin2 页面组）共用的小工具：错误提示、状态文案、金额输入、时间范围、文件预览地址。
 * 只给 views/admin/{RechargeOrders,Settlements,Disputes,Users,Risk}.vue 用，不是共享组件。
 */
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import { isApiError } from '@/api/errors'
import { yuanToMicro } from '@/utils/format'
import type { TagColor } from '@/utils/status'
import { pickFourEyes } from '@/utils/four-eyes'
import { useAdminSessionStore } from '@/stores/admin-session'

/**
 * 写操作失败时的提示：后端 409 / 400 / 403 的 message 是具体的中文原因（如「复核人不能是经办人」），
 * 比 errors.ts 按 code 映射的通用文案更有用，含中文时优先展示。
 */
export function errMsg(e: unknown): string {
  if (isApiError(e)) {
    const sm = e.serverMessage
    if (sm && /[一-龥]/.test(sm) && e.status < 500) return e.requestId ? `${sm}（请求 ID：${e.requestId}）` : sm
    return e.display
  }
  return e instanceof Error ? e.message : '操作失败，请稍后再试'
}

export function toastErr(e: unknown) {
  if (isApiError(e) && (e.code === 'aborted' || e.status === 401)) return
  Message.error(errMsg(e))
}

/** 后端状态码是小写，StatusTag 的对照表键是大写 */
export const up = (s: string | null | undefined) => (s ? s.toUpperCase() : s)

export interface LabelDef {
  label: string
  color: TagColor
}
export type LabelMap = Record<string, LabelDef>

export const KYC_TYPE: Record<string, string> = { none: '未实名', individual: '个人', enterprise: '企业' }
export const PAY_CHANNEL: Record<string, string> = { wechat: '微信支付', alipay: '支付宝', offline: '对公转账' }

export const USER_STATUS: LabelMap = {
  active: { label: '正常', color: 'green' },
  disabled: { label: '已禁用', color: 'red' },
  closed: { label: '已注销', color: 'gray' },
}

export const APPROVAL_STATUS: LabelMap = {
  pending: { label: '待复核', color: 'orange' },
  approved: { label: '已通过', color: 'green' },
  rejected: { label: '已驳回', color: 'gray' },
}

/** 退款单 */
export const REFUND_STATUS: LabelMap = {
  settling: { label: '等待在途结算', color: 'gray' },
  reviewing: { label: '待审核', color: 'orange' },
  processing: { label: '渠道退款中', color: 'blue' },
  done: { label: '已完成', color: 'green' },
  rejected: { label: '已驳回', color: 'red' },
  canceled: { label: '已取消', color: 'gray' },
}

/** 对账单（含 voided；StatusTag 的对照表没有作废态） */
export const STATEMENT_STATUS: LabelMap = {
  pending_confirm: { label: '待确认', color: 'orange' },
  confirmed: { label: '已确认', color: 'blue' },
  disputed: { label: '有异议', color: 'red' },
  locked: { label: '已锁定', color: 'blue' },
  paid: { label: '已结清', color: 'green' },
  voided: { label: '已作废', color: 'gray' },
}

export const TRANSFER_STATUS: LabelMap = {
  done: { label: '已到账', color: 'green' },
  pending_review: { label: '待复核', color: 'orange' },
  rejected: { label: '已驳回', color: 'red' },
}

export const ENTRY_TYPE: Record<string, string> = {
  deal: '成交',
  probe: '验真调用',
  reversal: '冲正',
  rebate: '服务费返还',
  compensation: '赔付',
  adjustment: '调整',
}
export const ENTRY_STATUS: LabelMap = {
  booked: { label: '已入账', color: 'gray' },
  reconciled: { label: '已对平', color: 'blue' },
  released: { label: '已过观察期', color: 'green' },
  reversed: { label: '已冲正', color: 'gray' },
}
/** 暂挂标记 */
export const HOLD_FLAG: Record<string, string> = {
  dispute: '争议',
  related_party: '关联交易',
  concentration: '买家集中度',
  overdraft: '欠费',
  investigation: '违约认定',
  mismatch: '对账差异',
  orphan: '未关联明细',
  chargeback: '支付争议',
  po_recovery: '平台采购追偿',
}
export const REVERSAL_REASON: Record<string, string> = {
  related_party: '关联交易确认',
  self_purchase: '卖家自购',
  finance_void: '财务判定不结算',
  dispute: '争议退款',
  chargeback: '支付争议',
  overdraft_unpaid: '欠费未补',
  investigation: '违约认定成立',
  other: '其他',
}
export const ENTRY_ACTION: Record<string, string> = { hold: '暂挂', release_hold: '解除暂挂', void: '判定不结算' }

export const INVOICE_STATE: LabelMap = {
  none: { label: '未上传', color: 'gray' },
  pending: { label: '待核验', color: 'orange' },
  verified: { label: '已核验', color: 'green' },
  returned: { label: '已退回', color: 'red' },
}

/** 计量交叉校验结论（server/internal/billing/meter.go CrossCheck） */
export const METER_STATE: Record<string, string> = {
  consistent: '一致',
  rebilled: '超出容差·按平台计量',
  deviation_raw: '超出容差·按上游计量',
  under_report: '上游低于平台计数',
  unverifiable: '无法核对',
}
export const meterStateLabel = (v: string | null | undefined) => (v ? METER_STATE[v] ?? v : '—')

export const DISPUTE_REASON: Record<string, string> = {
  overcharge: '计费异常',
  abnormal: '调用异常',
  quality: '质量问题',
  adulterated: '疑似掺假',
}
export const EVIDENCE_REF: Record<string, string> = {
  metering_diff: '计量差异记录',
  status_latency: '状态码与耗时异常',
  verification_report: '验真与抽检报告',
  seller_material: '卖家材料',
  buyer_material: '买家材料',
}

export const RISK_STATUS: LabelMap = {
  pending: { label: '待处理', color: 'orange' },
  confirmed: { label: '已确认', color: 'red' },
  dismissed: { label: '已排除', color: 'gray' },
}
export const RISK_ACTION: Record<string, string> = {
  record_only: '仅记录',
  alert: '已告警',
  pause_listing: '已暂停挂牌',
  pause_settlement: '已暂停结算',
  block_key: '已拦截 Key',
}
/**
 * 「系统处置」一栏的文案：按系统实际做了什么。内容安全重复命中的事件动作恒为 block_key（L3、须人工结论），
 * 但自动停 Key 开关关着时并没有停用 Key（证据 key_disabled=false），不能写「已拦截 Key」。
 */
export function riskActionText(e: { action: string; rule_code?: string; evidence?: Record<string, unknown> | null }): string {
  if (e.rule_code === 'content_safety' && e.action === 'block_key' && e.evidence?.key_disabled !== true) return '待人工处置（Key 未停用）'
  return RISK_ACTION[e.action] ?? e.action
}
export const RISK_SUBJECT: Record<string, string> = { user: '用户', asset: '资产', listing: '挂牌', key: 'API Key' }

/** 风控事件类型（rule_code → 中文），与 server/internal/risk/risk.go ruleSummary 键与文字一致（后端 names_test 校验） */
export const RISK_RULE: Record<string, string> = {
  probe_traffic_gap: '平台探测与买家调用表现差异过大',
  probe_budget_exceeded: '检测额度已用尽',
  dns_change: '上游地址解析变化',
  po_low_balance: '采购单预付余额低',
  po_overshoot: '采购单预付超额使用',
  stream_delivery_risk: '连续两小时断流偏多',
  low_success: '成功率过低自动暂停',
  liveness_failed: '可用性检测失败自动暂停',
  reconcile_gap: '对账差异自动暂停',
  auto_breaker_tripped: '自动处置达到单日上限',
  fingerprint_mismatch: '模型一致性异常',
  metering_mismatch: '计量偏差超限',
  overhead_increased: '附加提示词用量异常增长',
  related_party: '关联交易',
  buyer_concentration: '单一买家占比超限',
  egress_denied: '上游地址安全拦截',
  price_churn: '短时高频改价',
  self_purchase: '自买拦截',
  key_usage_spike: 'API Key 用量突增',
  key_ip_spread: 'API Key 来源地址增多',
  key_4xx_ratio: 'API Key 客户端错误率过高',
  wash_trade: '疑似对倒交易',
  suspect_related: '疑似关联交易',
  duplicate_response_id: '上游响应 ID 重复',
  acct_invariant: '会计每日核对不平',
  po_invariant: '采购单台账核对不平',
  recharge_double_return: '疑似重复退回',
  recharge_return_repeated: '原路退回反复出现', // 只告警，钱照样原路退回
  bank_account_mismatch: '回单收款账号与记录不符',
  content_safety: '内容安全重复命中',
  dispute_auto_refund_listing: '争议自动退款',
  // 检测结论直接写的风控事件（-11-25 补上，原先显示「其他风控事件」）
  probe_usage_inflated: '检测发现上游用量偏高',
  probe_duplicate_response_id: '检测发现上游响应 ID 重复',
  address_unsafe: '上游地址不安全',
  engine_cost_mismatch: '计费金额与挂牌价不一致',
  verification_failed_listed: '在售挂牌检测未通过',
  buyer_overspend: '买家欠款超过提醒线',
  po_deposit_short: '采购保证金余额不足退还',
  fingerprint_gray: '模型一致性存疑自动暂停',
}
export const riskRuleLabel = (code: string | null | undefined, fallback?: string) => (code ? RISK_RULE[code] ?? fallback ?? '其他风控事件' : fallback ?? '—')

/** 卖家档案「上架审核方式」（seller_profiles.auto_approve：NULL 按平台规则、false 逐条人工审核） */
export const autoApproveText = (v: boolean | null | undefined) => (v === false ? '逐条人工审核' : '按平台规则')

/** 调用接口类型（usage_records.call_type 英文码 → 中文） */
export const CALL_TYPE: Record<string, string> = { chat: 'Chat Completions 接口', messages: 'Messages 接口', responses: 'Responses 接口', embeddings: '向量接口', rerank: '重排序接口' }
export const callTypeLabel = (v: string | null | undefined) => (v ? CALL_TYPE[v] ?? '其他接口' : '—')
/** 用量来源（usage_source） */
export const USAGE_SOURCE: Record<string, string> = { upstream: '上游返回', estimated: '估算', platform: '平台计量', platform_estimated: '平台估算' }
/** 记录来源（usage_records.source） */
export const RECORD_SOURCE: Record<string, string> = { gateway: '平台计量', callback: '回调补录', reconcile: '对账补录' }
/** 内容安全处置建议（suggestion） */
export const SAFETY_SUGGESTION: Record<string, string> = { block: '拦截', mask: '脱敏', watch: '关注', pass: '通过' }

/** 风控证据里的关联单据字段（evidence 的 *_id 键 → 中文）；不在表里的键不显示 */
export const EVIDENCE_KEY: Record<string, string> = {
  order_id: '关联订单',
  payment_id: '付款记录',
  listing_id: '挂牌',
  request_id: '请求 ID',
  key_id: 'API Key',
  user_id: '用户',
  seller_id: '卖家',
  buyer_id: '买家',
  asset_id: '资产',
  po_id: '采购单',
  statement_id: '对账单',
  entry_id: '成交明细',
  hit_id: '内容安全命中',
  recharge_id: '充值订单',
  transfer_id: '对公转账',
  case_id: '违约认定',
  group_id: '关联账户组',
  bank_file_id: '银行文件',
}

/**
 * 系统自动写入的复核意见 / 说明（如批量导入时的「数据导入 imp_…」），不是人填写的，界面上不显示。
 */
export function isSystemNote(note: string | null | undefined): boolean {
  if (!note) return true
  const s = note.trim()
  return s === '' || s.startsWith('数据导入 ') || /\bimp_[0-9a-z]+/i.test(s)
}
/** 只返回人填写的说明；系统自动写入的返回空串 */
export const humanNote = (note: string | null | undefined) => (isSystemNote(note) ? '' : (note as string).trim())
export const RELATED_SIGNAL: Record<string, string> = {
  identity: '实名主体相同',
  legal_person: '法定代表人相同',
  payout_account: '收款账户相同',
  payer_account: '付款账户相同',
  device: '设备相同',
  ip: 'IP 相同',
  upstream_host: '上游主机名相同',
  account_group: '同一关联账户组（视同自买）',
}

/** 运营看到的金额量级（金额类字段对运营脱敏） */
export const MAGNITUDE: Record<string, string> = {
  negative: '负数',
  zero: '¥0',
  lt_100: '< ¥100',
  lt_1k: '¥100 – 1千',
  lt_10k: '¥1千 – 1万',
  lt_100k: '¥1万 – 10万',
  gte_100k: '≥ ¥10万',
}

/** 用户输入的元 → 微元 number；非法或超出安全整数时返回 null */
export function yuanInputToMicros(input: string | number | null | undefined, opts: { allowNegative?: boolean; fen?: boolean } = {}): number | null {
  if (input === null || input === undefined || input === '') return null
  const b = yuanToMicro(String(input))
  if (b === null) return null
  if (!opts.allowNegative && b < 0n) return null
  if (opts.fen && b % 10_000n !== 0n) return null
  const n = Number(b)
  return Number.isSafeInteger(n) ? n : null
}

/** 日期范围 [YYYY-MM-DD, YYYY-MM-DD] → { from, to }（RFC3339，含结束日当天） */
export function dateRangeQuery(range: (string | undefined)[] | undefined | null): { from?: string; to?: string } {
  if (!range || range.length < 2 || !range[0] || !range[1]) return {}
  return { from: dayjs(range[0]).startOf('day').toISOString(), to: dayjs(range[1]).add(1, 'day').startOf('day').toISOString() }
}

/** 对象键里的文件 ID（transfer_voucher/2026/11/fil_xxx.png → fil_xxx） */
export function fileIdOf(key: string | null | undefined): string | null {
  if (!key) return null
  const m = /(fil_[0-9a-z]+)/i.exec(key)
  return m ? m[1] : null
}
/** 管理端预览地址；对象键里找不到文件 ID 时返回 null（如手填的回单编号） */
export function adminFileUrl(key: string | null | undefined): string | null {
  const id = fileIdOf(key)
  return id ? `/api/admin/files/${id}` : null
}

/** 已等待时长：「3 小时」「2 天」 */
export function waited(from: string | null | undefined): string {
  if (!from) return '—'
  const mins = dayjs().diff(dayjs(from), 'minute')
  if (mins < 60) return `${Math.max(mins, 0)} 分钟`
  const hours = Math.floor(mins / 60)
  if (hours < 48) return `${hours} 小时`
  return `${Math.floor(hours / 24)} 天`
}

/** 超过 n 个工作日（按自然日粗算：跳过周六周日） */
export function overWorkdays(from: string | null | undefined, n: number): boolean {
  if (!from) return false
  let d = dayjs(from)
  let count = 0
  const now = dayjs()
  while (d.isBefore(now)) {
    d = d.add(1, 'day')
    if (d.isAfter(now)) break
    const w = d.day()
    if (w !== 0 && w !== 6) count++
    if (count >= n) return true
  }
  return false
}

export const ppmPercent = (ppm: number | null | undefined, digits = 1) =>
  ppm === null || ppm === undefined ? '—' : `${(ppm / 10_000).toFixed(digits)}%`

export function prettyJson(v: unknown): string {
  if (v === null || v === undefined) return '—'
  try {
    return JSON.stringify(v, null, 2)
  } catch {
    return String(v)
  }
}

/**
 * 四眼规则相关文案：multi 为多人模式（发起人与复核人须是不同的人）原文，single 为单管理员模式下的写法。
 * 在模板或 computed 里调用，开关切换后随会话刷新。
 */
export function fourEyesText(multi: string, single: string): string {
  return pickFourEyes(useAdminSessionStore().singleAdmin, multi, single)
}
