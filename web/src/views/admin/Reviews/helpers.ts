/**
 * 管理端 admin1 页面组共用的小工具。只给这几个页面用，不是共享工具。
 */
import { formatPercent, EMPTY } from '@/utils/format'
import type { KycType } from '@/utils/status'

/** ppm → 百分比文字；null 显示「—」 */
export function ppmPct(ppm: number | null | undefined, digits = 1): string {
  if (ppm === null || ppm === undefined) return EMPTY
  return formatPercent(ppm / 1_000_000, digits)
}

/** 后端状态码是小写英文（listed），StatusTag 的对照表键是大写（LISTED） */
export function up(code: string | null | undefined): string | undefined {
  return code ? code.toUpperCase() : undefined
}

/** kyc_type 英文码 → StatusTag 用的数字 */
export function kycTypeNum(code: string | null | undefined): KycType {
  return code === 'enterprise' ? 2 : code === 'individual' ? 1 : 0
}

export function kycTypeLabel(code: string | null | undefined): string {
  return code === 'enterprise' ? '企业' : code === 'individual' ? '个人' : '未实名'
}

/** 等待时长：分钟 →「2 小时」「35 分钟」「1 天 3 小时」 */
export function waitText(minutes: number | null | undefined): string {
  if (minutes === null || minutes === undefined || minutes < 0) return EMPTY
  if (minutes < 60) return `${Math.max(1, Math.floor(minutes))} 分钟`
  const h = Math.floor(minutes / 60)
  if (h < 48) return `${h} 小时`
  return `${Math.floor(h / 24)} 天 ${h % 24} 小时`
}

/** 审核风险标签（review/verdict.go Tag*） */
export const RISK_TAG_LABEL: Record<string, string> = {
  gray: '一致性存疑',
  low_price: '低价',
  below_market_half: '低于同模型最低价 50%',
  first_listing: '首次上架',
  individual_seller: '个人卖家',
  resubmitted: '补充后重提',
  same_host_multi_account: '同域名多账号',
  official_impersonation: '仿冒官方域名',
  violation_history: '与违规下架资产同域名或同 Key',
  official_no_fingerprint: '官方直连',
  overhead_increased: '附加提示词增加',
  baseline_collect: '首个上架采集基线',
}

/** 风险标签颜色：高风险红、提示橙、说明灰 */
export function riskTagColor(tag: string): 'red' | 'orange' | 'gray' | 'blue' {
  if (['official_impersonation', 'violation_history', 'below_market_half', 'low_price', 'overhead_increased'].includes(tag)) return 'red'
  if (['gray', 'same_host_multi_account', 'individual_seller', 'resubmitted'].includes(tag)) return 'orange'
  if (tag === 'first_listing' || tag === 'baseline_collect') return 'blue'
  return 'gray'
}

export const REVIEW_STATUS_LABEL: Record<string, { label: string; color: string }> = {
  await_verify: { label: '待验真完成', color: 'gray' },
  pending: { label: '待人工审核', color: 'orange' },
  need_more: { label: '待补充', color: 'orange' },
  approved: { label: '已通过', color: 'green' },
  rejected: { label: '已驳回', color: 'red' },
  withdrawn: { label: '已撤回', color: 'gray' },
}

export const REVIEW_TYPE_LABEL: Record<string, string> = {
  new: '新上架',
  config_change: '配置变更',
  key_change: '更换 Key',
  address_change: '更换接口地址',
  proxy_change: '更换出站代理',
}

/** 检测组 / 检测项结果 */
export const CHECK_STATUS: Record<string, { label: string; icon: string; color: string }> = {
  pass: { label: '通过', icon: '✓', color: 'green' },
  gray: { label: '存疑', icon: '◐', color: 'orange' },
  fail: { label: '失败', icon: '✕', color: 'red' },
  skipped: { label: '未执行', icon: '–', color: 'gray' },
  pending: { label: '等待中', icon: '…', color: 'gray' },
  running: { label: '检测中', icon: '…', color: 'blue' },
  info: { label: '只记录', icon: 'i', color: 'gray' },
}

/** 检测项编号 → 名称 */
export const CHECK_NAME: Record<string, string> = {
  'V0-2': '地址安全',
  'V0-3': '连通性预检',
  V1: '非流式对话',
  V2: '流式',
  V3: '响应延迟',
  V4: '计量准确性',
  V5: '分词特征',
  V6: '能力题集',
  V7: '上下文长度',
  V8: '功能声明',
  V9: '限速',
  V10: '响应完整性',
  V11: '计费链路一致性',
  V12: '响应 ID 唯一性',
  V14: '协议与响应特征',
  V15: '速度画像',
  V17: '附加提示词实测',
  V18: '能力抽测',
  liveness: '连通性检查',
  address_recheck: '地址复查',
}

export const VERDICT_LABEL: Record<string, { label: string; color: string }> = {
  pass: { label: '通过', color: 'green' },
  gray: { label: '存疑', color: 'orange' },
  fail: { label: '未通过', color: 'red' },
}

export const TRIGGER_LABEL: Record<string, string> = {
  listing: '上架验真',
  sample: '持续抽检',
  manual: '运营重新验真',
  dispute: '争议取证',
  change: '变更验真',
}

/** 质量档位 */
export const QUALITY_TIER: Record<string, { label: string; color: string }> = {
  normal: { label: '正常', color: 'green' },
  degraded: { label: '降权', color: 'orange' },
  fallback: { label: '备用', color: 'red' },
}

/** 「已暂停」页签里需要运营「去复核」的系统暂停原因（模型一致性、计量偏差、对账异常、附加提示词变大） */
export const REVIEWABLE_PAUSE = ['fingerprint', 'metering', 'reconcile', 'overhead']
/** 运营不能解除的暂停：卖家自己暂停的由卖家恢复 */
export const SELLER_PAUSE = ['seller']

/** 上架审核转人工原因（review/auto_approve.go Route*；只剩例外，后五项是旧原因码，只在历史单里出现） */
export const AUTO_ROUTE_REASON: Record<string, string> = {
  verdict_not_pass: '验真未通过',
  identity_gray: '模型一致性存疑（平台自营）',
  first_listing_baseline: '首个上架采集基线需人工确认',
  first_listing_fit_pending: '首个上架采集基线拟合中',
  official_impersonation: '疑似仿冒官方域名',
  violation_history: '卖家或主机名有违规记录',
  below_market_half: '低于同模型最低价一半',
  host_paused_recent: '同主机名近 30 天被暂停',
  overhead_increased: '附加提示词明显变大（买家承担或不固定）',
  risk_tag: '带风险标签',
  seller_opt_out: '卖家禁止免审',
  seller_too_new: '开通不满 14 天',
  name_check: '名称或简介不合规',
  new_relay_host: '新的中转主机名',
  audit_overdue: '卖家有超期未处理的抽查',
}
