import type { PriceEffect, PricePeriod } from '@/api/console/sell-analytics'

/** 只列实际变化的计价项。缓存不支持时没有独立单价，不能拿缓存列里的旧值比较。 */
export function changedRates({ before, after }: PriceEffect) {
  const rates = (p: PricePeriod) => [
    p.in_micros, p.out_micros,
    p.cache_supported ? p.cache_read_micros : null,
    p.cache_supported ? p.cache_write_micros : null,
  ]
  const prev = rates(before)
  const next = rates(after)
  return ['输入', '输出', '缓存读', '缓存写']
    .map((label, i) => ({ label, before: prev[i], after: next[i] }))
    .filter(r => r.before !== r.after)
}

// 没有可归属的样本和确实没有成交分开显示。任一端样本不完整时不比较增减。
export function comparisonRows({ before, after }: PriceEffect) {
  const comparable = before.calls && after.calls && !before.excluded && !after.excluded
  const metric = (label: string, read: (period: PricePeriod) => number | null, money = false) => {
    const value = (p: PricePeriod) => p.excluded && !p.calls ? null : read(p)
    const a = value(before)
    const b = value(after)
    return { label, money, before: a, after: b, delta: comparable && a != null && b != null ? b - a : null }
  }
  return [
    metric('计费笔数', p => p.calls),
    metric('成交额', p => p.gross_micros, true),
    metric('卖家收入', p => p.income_micros, true),
    metric('扣费买家', p => p.buyers.paid),
    metric('跨日复购人数', p => p.crosses_day ? p.buyers.repeat : null),
  ]
}

// 比率的差值用百分点。没有扣费买家、版本不全或不足两个自然日时不作比较。
export function repeatChange({ before, after }: PriceEffect) {
  if ([before, after].some(p => !p.crosses_day || !p.buyers.paid || p.excluded)) return '—'
  const share = (p: PricePeriod) => p.buyers.repeat / p.buyers.paid
  const points = Math.round((share(after) - share(before)) * 1000) / 10
  return (points > 0 ? '+' : '') + points.toFixed(1) + ' 个百分点'
}

export function durationText({ start, effective_at }: PriceEffect) {
  const seconds = Math.floor((Date.parse(effective_at) - Date.parse(start)) / 1000)
  if (seconds < 60) return '不足 1 分钟'
  const parts = []
  if (seconds % 60) parts.push('约')
  if (seconds >= 86400) parts.push(Math.floor(seconds / 86400) + ' 天')
  if (seconds % 86400 >= 3600) parts.push(Math.floor(seconds % 86400 / 3600) + ' 小时')
  if (seconds % 3600 >= 60) parts.push(Math.floor(seconds % 3600 / 60) + ' 分钟')
  return parts.join(' ')
}
