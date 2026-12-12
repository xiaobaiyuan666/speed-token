/**
 * 用量明细列设置：只存「隐藏了哪些列」（浏览器本地）。
 * 加可选列「挂牌短码」并默认隐藏；「卖家」列保留默认显示（逐条显示挂牌，
 * 短码在详情抽屉里也逐条可见）。改用新存储键 COL_KEY；新键没有值时取旧键 OLD_COL_KEY 里用户隐藏过的列，再加上默认隐藏的列，
 * 所以老用户第一次进来也按新默认（短码收起），原来自己隐藏过的列照旧隐藏。
 */
export const COL_KEY = 'st-p06-hidden-cols-v2'
export const OLD_COL_KEY = 'st-p06-hidden-cols'
/** 默认不显示的可选列 */
export const DEFAULT_HIDDEN = ['listing'] as const

export const OPTIONAL_COLS = [
  { key: 'seller', label: '卖家' },
  { key: 'listing', label: '挂牌短码' },
  { key: 'key', label: 'API Key' },
  // 买家用量标签与追踪号（X-ST-Tag / X-Request-Id）；默认显示（没带的行显示「—」）
  { key: 'tag', label: '标签 / 自定义请求 ID' },
  { key: 'cache', label: '缓存' },
  // 较官方参考价省多少（按该模型当前官方参考价估算），默认显示
  { key: 'vsref', label: '较官方参考价' },
  { key: 'latency', label: '耗时 / 首 Token' },
  { key: 'billing', label: '计费状态' },
] as const

function parseList(raw: string | null): string[] | null {
  if (raw === null) return null
  try {
    const v = JSON.parse(raw)
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : null
  } catch {
    return null
  }
}

/** 读隐藏列：get 取本地存储（读不到或抛错时按默认） */
export function readHiddenCols(get: (key: string) => string | null): string[] {
  let cur: string[] | null = null
  let old: string[] | null = null
  try {
    cur = parseList(get(COL_KEY))
    if (cur === null) old = parseList(get(OLD_COL_KEY))
  } catch {
    return [...DEFAULT_HIDDEN]
  }
  if (cur !== null) return cur
  return [...new Set([...(old ?? []), ...DEFAULT_HIDDEN])]
}
