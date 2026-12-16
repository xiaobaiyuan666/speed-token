import type { QualityIssue, QualityItem, RecentQuality } from '@/api/console/sell-reports'

export const scopes = { all: '全部', changes: '近期波动', limited: '降权或备用', paused: '已暂停', thin: '24h 样本不足', idle: '24h 无请求' } as const
export type QualityScope = keyof typeof scopes

export function readScope(value: unknown): QualityScope {
  return typeof value === 'string' && Object.hasOwn(scopes, value) ? value as QualityScope : 'all'
}

export function limited(item: QualityItem) {
  return item.status === 'listed' && (item.quality_tier === 'degraded' || item.quality_tier === 'fallback')
}

const issueNames: Record<QualityIssue, string> = { failure: '成功率偏低', throttle: '重复限流', latency: '首字变慢', interrupted: '已计费断流' }

export const issueText = (issues: QualityIssue[]) => issues.map(issue => issueNames[issue]).join(' · ')

// 按同一种指标连续两小时触发排序。限流看占比，断流看符合条件的流式调用占比。
const trendNames = {
  failure: { worse: '成功率下降', easing: '成功率回升', steady: '成功率持平' },
  throttle: { worse: '限流加重', easing: '限流缓解', steady: '限流持平' },
  latency: { worse: '首字更慢', easing: '首字提速', steady: '首字持平' },
  interrupted: { worse: '断流加重', easing: '断流缓解', steady: '断流持平' },
} as const

export function ongoingLabel(recent?: RecentQuality) {
  if (recent?.status !== 'attention') return ''
  return recent.ongoing?.map(signal => trendNames[signal.issue][signal.trend]).join(' · ') ?? ''
}

export function recentPriority(recent?: RecentQuality) {
  if (recent?.status === 'attention') {
    if (recent.ongoing?.some(signal => signal.trend === 'worse')) return 0
    return recent.ongoing?.length ? 1 : 2
  }
  return recent?.status === 'watch' ? 3 : recent?.status === 'improved' ? 4 : 5
}

export function recentLabel(recent?: RecentQuality) {
  const ongoing = ongoingLabel(recent)
  if (ongoing) return '持续异常 · ' + ongoing
  if (recent?.status === 'attention') return issueText(recent.issues)
  if (recent?.status === 'improved') return '近期好转'
  if (recent?.status === 'watch') return '待确认恢复'
  return ''
}

// 有效请求为零、低于门槛及指标尚未生成是不同状态。
export function daySampleHint(item: QualityItem, min: number) {
  const day = item.metrics.find(m => m.window === '24h')
  if (!day) return '指标待更新'
  if (day.sample_n === 0) return '无请求'
  if (day.sample_n < min) return '样本不足'
  if (day.rate_429_ppm === 1_000_000) return '全部限流'
  return ''
}

export function inScope(item: QualityItem, scope: QualityScope, min: number) {
  switch (scope) {
    case 'limited': return limited(item)
    case 'changes': return !!recentLabel(item.recent)
    case 'idle': return item.status === 'listed' && item.metrics.some(m => m.window === '24h' && m.sample_n === 0)
    case 'thin': {
      const day = item.metrics.find(m => m.window === '24h')
      return item.status === 'listed' && (!day || (day.sample_n > 0 && day.sample_n < min))
    }
    case 'paused': return item.status === 'paused'
    default: return true
  }
}

export function qualityLink(id?: string, scope: QualityScope = 'all', dispute?: string) {
  return { path: '/sell/quality', query: { listing_id: id, scope: scope === 'all' ? undefined : scope, dispute } }
}

export function assetLink(item: QualityItem) {
  if (!item.asset_id) return null
  return { path: '/sell/assets/' + encodeURIComponent(item.asset_id), query: { listing_id: item.listing_id, action: 'quality' } }
}

export function reportLink(item: QualityItem) {
  if (!item.short_code || (item.status !== 'listed' && item.status !== 'paused')) return null
  return '/trust/' + encodeURIComponent(item.short_code)
}

export function appealLink(item: QualityItem, selfOperated: boolean) {
  if (selfOperated || !reportLink(item)) return null
  return { path: '/sell/grade', query: { tab: 'appeals', listing: item.listing_id, short: item.short_code } }
}

// 以服务端报告的截止时间回推，两个相邻的半开区间不重复。
function reportWindow(until: string | undefined, hours: number) {
  const stamp = until?.match(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/)
  if (!until || !stamp) return null
  const end = Date.parse(until)
  if (!Number.isFinite(end)) return null
  // Date 仅精确到毫秒，保留报告返回的完整小数秒，避免遗漏临界记录。
  const from = new Date(end - hours * 3600000).toISOString().slice(0, 19) + (stamp[1] ?? '') + 'Z'
  return { from, to: until }
}

export const failureWindow = (until?: string) => reportWindow(until, 24)
export const hourWindow = (until?: string) => reportWindow(until, 1)

export function recentWindows(until: string) {
  const current = hourWindow(until)
  const previous = hourWindow(current?.from)
  const baseline = reportWindow(previous?.from, 24)
  return current && previous && baseline ? { current, previous, baseline } : null
}

// 经营分析和成交明细都按北京时间的自然日（含首尾两天）统计。
export function analyticsWindow(days?: string, from?: string, to?: string) {
  if ((days !== '7' && days !== '30') || !from || !to) return null
  if (![from, to].every(d => /^\d{4}-\d{2}-\d{2}$/.test(d))) return null
  return Date.parse(to) - Date.parse(from) === (Number(days) - 1) * 86400000 ? { from, to } : null
}
