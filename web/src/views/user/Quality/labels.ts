/** 质量报告的页面内文案对照 */

export const TIER_LABEL: Record<string, { label: string; color: string }> = {
  normal: { label: '正常', color: 'var(--st-success)' },
  degraded: { label: '降权', color: 'var(--st-warning)' },
  fallback: { label: '备用', color: 'var(--st-danger)' },
}

export const TRIGGER_LABEL: Record<string, string> = {
  listing: '上架验真',
  sample: '持续抽检',
  manual: '人工复验',
  dispute: '争议复验',
  change: '变更验真',
}

export const SCOPE_LABEL: Record<string, string> = {
  full: '全量 7 组',
  quick: '快速验真',
  quick_identity: '快速验真 + 模型身份',
  identity: '模型身份抽检',
  meter: '计量抽检',
  official_tokenizer: '官方直连计量抽检',
}

export const REQUESTED_BY_LABEL: Record<string, string> = { seller: '卖家申请', operator: '运营发起', system: '系统' }

export const VERDICT_TAG: Record<string, { label: string; color: 'green' | 'red' | 'orange' | 'gray' | 'blue' }> = {
  pass: { label: '通过', color: 'green' },
  fail: { label: '未通过', color: 'red' },
  gray: { label: '存疑', color: 'orange' },
}

export const STATE_TAG: Record<string, { label: string; color: 'green' | 'red' | 'orange' | 'gray' | 'blue' }> = {
  queued: { label: '排队中', color: 'gray' },
  running: { label: '检测中', color: 'orange' },
  cancelled: { label: '已取消', color: 'gray' },
  error: { label: '未出结论', color: 'gray' },
}

export const GROUP_STATUS_TAG: Record<string, { label: string; color: 'green' | 'red' | 'orange' | 'gray' | 'blue' }> = {
  pass: { label: '通过', color: 'green' },
  fail: { label: '未通过', color: 'red' },
  gray: { label: '存疑', color: 'orange' },
  skipped: { label: '未执行', color: 'gray' },
  running: { label: '检测中', color: 'orange' },
  pending: { label: '待检测', color: 'gray' },
  info: { label: '仅记录', color: 'blue' },
  error: { label: '未出结论', color: 'gray' },
}

/** 卖出明细计费状态 → StatusTag kind="billing" 的值；probe 单独显示 */
export const BILLING_TO_TAG: Record<string, string> = {
  charged: 'billed',
  charged_estimated: 'billed_estimated',
  charged_platform: 'billed_platform',
  failed: 'failed',
  blocked: 'blocked',
}

export const BILLING_OPTIONS = [
  { value: 'charged', label: '已计费' },
  { value: 'charged_estimated', label: '已计费·估算' },
  { value: 'charged_platform', label: '已计费·按平台计数' },
  { value: 'failed', label: '未计费·失败' },
  { value: 'blocked', label: '未计费·拦截' },
  { value: 'probe', label: '验真补偿（11-24 前）' },
]

export const WINDOW_LABEL: Record<string, string> = { '5m': '近 5 分钟', '1h': '近 1 小时', '24h': '近 24 小时', '7d': '近 7 天', '30d': '近 30 天' }

/**
 * 计量偏差均值：近 7 天按平台计数 token 加权的 (上游 − 平台) ÷ 平台，ppm 带符号。
 * null = 样本不足不出数，显示「样本不足」；正数前加「+」（上游报多），绝对值不到 0.05% 显示「≈ 0」。
 */
export function formatMeterBias(ppm: number | null | undefined): string {
  if (ppm === null || ppm === undefined || !Number.isFinite(ppm)) return '样本不足'
  if (Math.abs(ppm) < 500) return '≈ 0'
  const pct = ppm / 10000
  return `${pct > 0 ? '+' : '−'}${Math.abs(pct).toFixed(Math.abs(pct) >= 10 ? 1 : 2)}%`
}

/** 偏差均值超过 ±容差参考值（默认 5%）时标黄提示；null 不标 */
export function meterBiasWarn(ppm: number | null | undefined, limitPPM = 50_000): boolean {
  return ppm !== null && ppm !== undefined && Math.abs(ppm) > limitPPM
}
