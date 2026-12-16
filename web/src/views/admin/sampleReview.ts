import type { SamplePreview } from '@/api/admin/risk'

function rate(success: number, requests: number): string {
  return requests > 0 ? ((success * 100) / requests).toFixed(2) + '%' : '—'
}

export function sampleEffect(row: SamplePreview) {
  const removed = row.short_count + row.reciprocal - row.both
  return {
    removed,
    before: rate(row.success, row.requests),
    after: rate(row.success - removed, row.requests - removed),
    volume: row.volume - row.reciprocal_tokens,
  }
}
