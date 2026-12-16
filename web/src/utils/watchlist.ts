/**
 * 只有游客自选在登录时整份合并。账号已有副本只用于显示，后续只提交明确改动。
 * 本机：localStorage `st-hall-watchlist`（字符串数组）；账号：GET/PUT /api/console/hall/watchlist。
 * 合并口径与后端 market.MergeWatch 一致：前一个列表在前保持顺序，后一个列表里没有的按顺序追加；去空白、去重。
 */

export const WATCH_KEY = 'st-hall-watchlist'
export const MAX_WATCHLIST = 200

/** 合并两个自选列表（a 在前） */
export function mergeWatchlists(a: readonly string[], b: readonly string[] = []): string[] {
  const out: string[] = []
  for (const list of [a, b]) {
    for (const raw of list) {
      const c = typeof raw === 'string' ? raw.trim() : ''
      if (c && c.length <= 128 && !out.includes(c)) out.push(c)
    }
  }
  return out
}

/** 解析本机存的 JSON；坏数据当空 */
export function parseStoredWatch(raw: string | null | undefined): string[] {
  if (!raw) return []
  try {
    const v = JSON.parse(raw)
    return Array.isArray(v) ? mergeWatchlists(v.filter((x) => typeof x === 'string')) : []
  } catch {
    return []
  }
}

/** 两个列表元素与顺序都相同 */
export function sameWatchlist(a: readonly string[], b: readonly string[]): boolean {
  return a.length === b.length && a.every((x, i) => x === b[i])
}

/** 切换一个模型：已有则去掉，没有则追加到末尾 */
export function toggleWatch(list: readonly string[], code: string): string[] {
  return list.includes(code) ? list.filter((c) => c !== code) : [...list, code]
}

/** 本机存的自选归哪个账号：没有 = 游客时加的；有 = 登录后与该账号同步过的副本 */
export const WATCH_OWNER_KEY = 'st-hall-watchlist-owner'
export const WATCH_PENDING_KEY = 'st-hall-watchlist-pending'

/** 截到上限（与后端一致 200 条；超了 PUT 会 400，且被静默吞掉、永远同步不上） */
export function capWatchlist(list: readonly string[]): string[] {
  return list.slice(0, MAX_WATCHLIST)
}

/** 切换一个模型，但不超过上限：已满时加不进去，返回 null */
export function toggleWatchCapped(list: readonly string[], code: string): string[] | null {
  if (!list.includes(code) && list.length >= MAX_WATCHLIST) return null
  return toggleWatch(list, code)
}

/** 只有游客或同一账号可沿用本机显示副本。 */
export function localMergeable(owner: string | null, account: string): boolean {
  return !owner || owner === account
}

/** 以模型为单位记录最后一次明确选择。重复提交同一增删操作不会反转星标。 */
export type WatchChanges = Map<string, boolean>

export function initialWatchChanges(
  account: string, owner: string | null, local: readonly string[], raw: string | null,
): WatchChanges {
  const pending: WatchChanges = new Map()
  if (!owner) {
    for (const code of local) pending.set(code, true)
  } else if (owner === account && raw) {
    try {
      const stored = JSON.parse(raw)
      if (stored?.owner !== account || !Array.isArray(stored.changes)) return pending
      for (const item of stored.changes) {
        if (!Array.isArray(item) || item.length !== 2) continue
        const [code, added] = item
        if (typeof code === 'string' && code.length <= 128 && code.trim() && typeof added === 'boolean') {
          pending.set(code.trim(), added)
        }
      }
    } catch { /* 损坏的缓存不能变成一次写入 */ }
  }
  return pending
}

export function splitWatchChanges(changes: WatchChanges) {
  const add: string[] = []
  const remove: string[] = []
  for (const [code, wanted] of changes) (wanted ? add : remove).push(code)
  return { add, remove }
}

/** 同步返回时只确认发出过且仍符合当前意图的变更，保留请求在途期间的新操作。 */
export function reconcileWatchlist(server: readonly string[], pending: WatchChanges, sent: WatchChanges) {
  const remaining = new Map(pending)
  for (const [code, wanted] of sent) {
    if (remaining.get(code) === wanted) remaining.delete(code)
  }
  const next = new Set(server)
  for (const [code, wanted] of remaining) {
    if (wanted) next.add(code)
    else next.delete(code)
  }
  return { list: [...next], remaining }
}
