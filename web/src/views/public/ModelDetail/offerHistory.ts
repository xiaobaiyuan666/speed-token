import type { OfferHistory } from '../../../api/market'

type Day = OfferHistory['days'][number]

export function dayLevel(d?: Day) {
  if (!d) return 'none'
  if (d.limited === d.requests) return 'limited'
  if (d.success_rate_ppm == null) return 'low'
  return d.success_rate_ppm >= 950_000 ? 'ok' : d.success_rate_ppm >= 800_000 ? 'degraded' : 'down'
}

// 服务端返回北京日，直接沿日期顺序填格，避免按浏览器时区移动一天。
export function offerCalendar(history: OfferHistory) {
  const byDate = new Map(history.days.map(d => [d.day, d]))
  const start = Date.parse(history.from + 'T00:00:00Z')
  return Array.from({ length: 30 }, (_, i) => {
    const date = new Date(start + 86_400_000 * i).toISOString().slice(0, 10)
    const sample = byDate.get(date)
    return { date, sample, level: dayLevel(sample) }
  })
}

export function priceChanges(p: Pick<OfferHistory['prices'], 'up' | 'down' | 'mixed' | 'cache_changes'>) {
  return [
    p.up && `上调 ${p.up} 次`,
    p.down && `下调 ${p.down} 次`,
    p.mixed && `有涨有降 ${p.mixed} 次`,
    p.cache_changes && `缓存支持变更 ${p.cache_changes} 次`,
  ].filter(Boolean).join(' · ')
}

export function priceSummary(p: OfferHistory['prices']) {
  if (p.covered_seconds <= 0) return '近 30 天 · 暂无可核对的价格记录'
  const days = Math.floor(p.covered_seconds / 86400)
  const hours = Math.floor(p.covered_seconds % 86400 / 3600)
  const span = [days && days + ' 天', hours && hours + ' 小时'].filter(Boolean).join(' ')
  const coverage = p.complete ? '近 30 天' : span ? '近 30 天仅覆盖 ' + span : '近 30 天覆盖不足 1 小时'
  return coverage + ' · ' + (priceChanges(p) || (p.complete ? '未调价' : '已知时段未见调价'))
}
