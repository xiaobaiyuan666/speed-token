/**
 * 自选（登录后合并本机自选并保存到账号）的纯函数。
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

/** 截到上限（与后端一致 200 条；超了 PUT 会 400，且被静默吞掉、永远同步不上） */
export function capWatchlist(list: readonly string[]): string[] {
  return list.slice(0, MAX_WATCHLIST)
}

/** 切换一个模型，但不超过上限：已满时加不进去，返回 null */
export function toggleWatchCapped(list: readonly string[], code: string): string[] | null {
  if (!list.includes(code) && list.length >= MAX_WATCHLIST) return null
  return toggleWatch(list, code)
}

/** 登录时本机列表能不能并进账号：只有游客时加的（没有归属），或本来就是这个账号的副本 */
export function localMergeable(owner: string | null, account: string): boolean {
  return !owner || owner === account
}

/**
 * 合并请求在途时用户又切换过的模型：以服务端合并结果为底，把这些模型按「现在本机的状态」补上或去掉。
 * server：合并接口返回的列表；current：本机现在的列表；toggled：在途期间切换过的模型。返回最终列表与是否要再写一次账号。
 */
export function replayToggles(server: readonly string[], current: readonly string[], toggled: readonly string[]): { list: string[]; changed: boolean } {
  let list = mergeWatchlists(server)
  let changed = false
  for (const code of new Set(toggled)) {
    const want = current.includes(code)
    const has = list.includes(code)
    if (want && !has && list.length < MAX_WATCHLIST) {
      list = [...list, code]
      changed = true
    } else if (!want && has) {
      list = list.filter((c) => c !== code)
      changed = true
    }
  }
  return { list, changed }
}
