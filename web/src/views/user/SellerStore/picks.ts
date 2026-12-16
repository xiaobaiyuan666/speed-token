import type { SellerStore } from '../../../api/console/sell-store'

export const pickLimit = 3

// 失效的推荐保留原位，等卖家移除后再保存，避免静默覆盖。
export function pickDraft(store: SellerStore, codes: string[], search = '') {
  const byCode = new Map(store.items.map(row => [row.short_code, row]))
  const picks = codes.map(code => ({ code, row: byCode.get(code) }))
  const changed = store.short_codes.length !== codes.length || codes.some((c, i) => c !== store.short_codes[i])
  const invalid = picks.some(p => !p.row?.eligible)
  const canSave = !store.frozen && changed && !invalid && codes.length <= pickLimit && new Set(codes).size === codes.length
  const choices = store.items.filter(row => row.eligible && !codes.includes(row.short_code))
  const keyword = search.trim().toLowerCase()
  const matches = choices.filter(row => row.model_code.toLowerCase().includes(keyword) || ('@' + row.short_code).includes(keyword))
  return { picks, changed, invalid, canSave, matches, choiceCount: choices.length }
}

export function movePick(codes: string[], from: number, delta: -1 | 1) {
  const to = from + delta
  if (from < 0 || from >= codes.length || to < 0 || to >= codes.length) return codes
  const next = [...codes]
  next[to] = codes[from]
  next[from] = codes[to]
  return next
}
