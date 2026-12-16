import type { PublicListingDetail } from '@/api/market'

type Version = PublicListingDetail['prices'][number]

/** 只采用服务端认定的现价。调价到点后由父级刷新，不能直接把可能已撤回的预告当现价。 */
export function priceRecord(prices: Version[]) {
  const current = prices.filter(p => p.current && !p.scheduled)
  const active = current.length === 1 ? current[0] : null
  const scheduled = prices.filter(p => p.scheduled && !p.current)
    .sort((a, b) => Date.parse(a.effective_from) - Date.parse(b.effective_from))
  const past = prices.filter(p => !p.current && !p.scheduled && p.effective_to)
    .sort((a, b) => Date.parse(b.effective_from) - Date.parse(a.effective_from))
  const boundaries = [active?.effective_to, scheduled[0]?.effective_from]
    .map(time => Date.parse(time ?? '')).filter(Number.isFinite)
  return { active, scheduled, past, expires: boundaries.length ? Math.min(...boundaries) : null }
}
