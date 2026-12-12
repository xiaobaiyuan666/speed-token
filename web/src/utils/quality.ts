/**
 * 服务质量数字的取数口径（纯逻辑，便于 node --test）：
 * 优先用买家请求口径（success_rate_24h_ppm / ttft_p50_24h_ms，不含验真与抽检）；买家样本不足（null）时，
 * 用平台近 24 小时验真探测的结果补位（probe_*），并标明来源是「验真探测」——两个口径不合并、不混算。
 */
export interface QualityRow {
  success_rate_24h_ppm: number | null
  ttft_p50_24h_ms: number | null
  probe_success_rate_24h_ppm?: number | null
  probe_ttft_p50_24h_ms?: number | null
  probe_n_24h?: number
}

type Q = QualityRow | null | undefined

/** 要显示的 24h 成功率（ppm）；两个口径都没有为 null */
export const successShown = (r: Q): number | null => r?.success_rate_24h_ppm ?? r?.probe_success_rate_24h_ppm ?? null
/** 要显示的首字延迟（毫秒） */
export const ttftShown = (r: Q): number | null => r?.ttft_p50_24h_ms ?? r?.probe_ttft_p50_24h_ms ?? null
/** 显示的成功率是不是验真探测的结果 */
export const successFromProbe = (r: Q): boolean => !!r && r.success_rate_24h_ppm == null && r.probe_success_rate_24h_ppm != null
export const ttftFromProbe = (r: Q): boolean => !!r && r.ttft_p50_24h_ms == null && r.probe_ttft_p50_24h_ms != null

/** 悬停说明 */
export function probeHint(r: Q): string {
  const n = r?.probe_n_24h ?? 0
  return `买家请求样本不足，这里是平台近 24 小时验真探测的结果${n > 0 ? `（共 ${n} 次探测）` : ''}；买家请求样本充足后改用买家请求的数据`
}

/* ---- 报价行（按挂牌）近 24 小时与近 7 天，同一规则 ---- */

export interface QuoteQualityRow extends QualityRow {
  success_rate_7d_ppm?: number | null
  ttft_p50_7d_ms?: number | null
  probe_success_rate_7d_ppm?: number | null
  probe_ttft_p50_7d_ms?: number | null
  probe_n_7d?: number
}

export interface Shown {
  value: number | null
  /** 这个数来自平台探测 */
  probe: boolean
}

function pick(buyer: number | null | undefined, probe: number | null | undefined): Shown {
  if (buyer != null) return { value: buyer, probe: false }
  if (probe != null) return { value: probe, probe: true }
  return { value: null, probe: false }
}

/** 要显示的成功率 / 首字延迟：买家口径有就用买家口径，否则用平台探测 */
export function shownQuality(r: QuoteQualityRow | null | undefined, metric: 'success' | 'ttft', win: '24h' | '7d'): Shown {
  if (!r) return { value: null, probe: false }
  if (metric === 'success') return win === '24h' ? pick(r.success_rate_24h_ppm, r.probe_success_rate_24h_ppm) : pick(r.success_rate_7d_ppm, r.probe_success_rate_7d_ppm)
  return win === '24h' ? pick(r.ttft_p50_24h_ms, r.probe_ttft_p50_24h_ms) : pick(r.ttft_p50_7d_ms, r.probe_ttft_p50_7d_ms)
}

/** 曲线、色条里有没有可画的点：买家请求或平台探测任一有样本 */
export const hasAnySample = (pts: { sample_n: number; probe_n?: number }[] | null | undefined): boolean => !!pts?.some((p) => p.sample_n > 0 || (p.probe_n ?? 0) > 0)
/** 曲线里有没有来自平台探测的点（有就在图下注明） */
export const hasProbePoint = (pts: { source?: string }[] | null | undefined): boolean => !!pts?.some((p) => p.source === 'probe')
