import type { TickerRow } from '@/api/market'

/** 自选按保存顺序展示。暂时没有行情的模型留在原位，不能用别的模型或参考价代替。 */
export function watchEntries(rows: TickerRow[], codes: string[]) {
  const byCode = new Map(rows.map(row => [row.model_code, row]))
  return codes.map(code => ({ code, quote: byCode.get(code) }))
}

/** 常用模型保留用户顺序。首次接入只展示行情中有完整报价的在售模型。 */
export function pickOverviewQuotes(rows: TickerRow[], codes: string[], firstCall: boolean): TickerRow[] {
  if (codes.length) {
    return watchEntries(rows, codes).map(entry => entry.quote).filter((r): r is TickerRow => !!r)
  }
  if (!firstCall) return []
  return rows.filter(r => r.listing_count > 0 && r.min_price_listing && r.min_price_in_micros_per_m != null
    && (r.kind === 'embedding' || r.kind === 'rerank' || r.min_price_out_micros_per_m != null)).slice(0, 4)
}
