export interface StreamWindow {
  from: string
  until: string
  previous_streams: number
  previous_interruptions: number
  recent_streams: number
  recent_interruptions: number
}

export interface StreamWarning extends StreamWindow {
  listing_id: string
  min_samples?: number
  threshold_ppm: number
  recheck?: StreamWindow & {
    phase: 'insufficient' | 'mixed' | 'persistent' | 'recovered'
    escalated_at?: string
  }
}

function hours(w: StreamWindow) {
  const start = Date.parse(w.from)
  if (Date.parse(w.until) - start !== 7200000 || start % 300000 !== 0) return null
  const split = new Date(start + 3600000).toISOString()
  const pair = [
    { from: w.from, until: split, count: w.previous_streams, errors: w.previous_interruptions },
    { from: split, until: w.until, count: w.recent_streams, errors: w.recent_interruptions },
  ]
  return pair.every(x => Number.isSafeInteger(x.count) && Number.isSafeInteger(x.errors) && x.errors >= 0 && x.count >= x.errors) ? pair : null
}

// 管理端的旧风控证据可能只有初次样本。无效区间不生成明细链接。
export function streamReview(raw: unknown, id: string) {
  const e = raw as StreamWarning | null
  if (!id || !e || e.listing_id !== id || !Number.isInteger(e.threshold_ppm) || e.threshold_ppm <= 0 || e.threshold_ppm > 1000000) return null
  const first = hours(e)
  if (!first) return null
  const rows = [{ name: '首次告警', hours: first }]
  const check = e.recheck
  if (check) {
    const next = hours(check)
    if (!next || Date.parse(check.from) < Date.parse(e.until) || !['persistent', 'mixed', 'recovered', 'insufficient'].includes(check.phase)) return null
    rows.push({ name: '最近复查', hours: next })
  }
  const manual = !!check?.escalated_at
  const phase = check?.phase
  const label = phase === 'recovered' ? '断流率已回落' : phase === 'persistent' ? '持续断流'
    : phase === 'insufficient' ? '复查样本不足' : phase === 'mixed' ? '仍有一个小时断流偏多' : '断流待复查'
  return { rows, manual, label, minimum: e.min_samples, limit: 1000000 - e.threshold_ppm, phase }
}
