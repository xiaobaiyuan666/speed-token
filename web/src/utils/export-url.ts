/**
 * CSV 导出地址（用量明细、资金流水、充值订单导出与列表同一套筛选参数）。
 * 把列表查询对象转成导出 URL：去掉分页参数（page、page_size）与空值，其余原样带上；数组按同名参数重复。
 * 服务端单次上限 10 万行，超出返回 400（提示缩小范围），由 utils/download.ts 统一弹错。
 */

/** 导出单次行数上限（与服务端 csvx.MaxRows 一致）。 */
export const EXPORT_MAX_ROWS = 100_000

const DROP = new Set(['page', 'page_size'])

/** 由路径（含 /api 前缀）与查询对象（列表的 Query 接口即可）拼导出 URL。 */
export function exportUrl(path: string, query: object = {}): string {
  const sp = new URLSearchParams()
  for (const [k, v] of Object.entries(query as Record<string, unknown>)) {
    if (DROP.has(k) || v === undefined || v === null || v === '') continue
    if (Array.isArray(v)) {
      for (const x of v) sp.append(k, String(x))
    } else {
      sp.append(k, String(v))
    }
  }
  const s = sp.toString()
  return s ? `${path}?${s}` : path
}

/** 导出文件的兜底文件名（服务端 Content-Disposition 优先）：前缀_YYYYMMDD-HHmmss.csv（北京时间）。 */
export function exportFileName(prefix: string, now: Date = new Date()): string {
  const bj = new Date(now.getTime() + 8 * 3600_000)
  const p = (n: number) => String(n).padStart(2, '0')
  const stamp = `${bj.getUTCFullYear()}${p(bj.getUTCMonth() + 1)}${p(bj.getUTCDate())}-${p(bj.getUTCHours())}${p(bj.getUTCMinutes())}${p(bj.getUTCSeconds())}`
  return `${prefix}_${stamp}.csv`
}

/** 列表合计超过上限时给的提示；没超返回空串（按钮旁提前告知，免得点了才报错）。 */
export function exportCapHint(total: number | null | undefined): string {
  if (!total || total <= EXPORT_MAX_ROWS) return ''
  return `共 ${total.toLocaleString('zh-CN')} 条，超过单次导出上限 ${EXPORT_MAX_ROWS.toLocaleString('zh-CN')} 条，请缩小时间范围或增加筛选条件`
}
