/**
 * 用量明细的买家追踪号与用量标签：纯函数，页面与 node 测试共用。
 * - 标签筛选值：普通字符串 = 按该标签精确匹配；UNTAGGED = 只看没打标签的（后端 untagged=true）。
 * - 请求 ID 搜索分两种：平台请求 ID（X-ST-Request-Id，前缀匹配）与我的追踪号（请求头 X-Request-Id，精确匹配）。
 */

/** 「未打标签」筛选项的值（不会与真实标签冲突：后端标签去控制字符，不会以 \u0000 开头） */
export const UNTAGGED = '\u0000untagged'

export type IdKind = 'platform' | 'client'

/** 标签筛选值 → 接口参数（logs 与 usage 同名参数） */
export function tagQuery(v: string | undefined | null): { tag?: string; untagged?: boolean } {
  if (!v) return {}
  if (v === UNTAGGED) return { untagged: true }
  const t = v.trim()
  return t ? { tag: t } : {}
}

/** 请求 ID 搜索 → 接口参数：平台请求 ID 走 request_id（前缀），追踪号走 client_request_id（精确） */
export function idQuery(kind: IdKind, v: string | undefined | null): { request_id?: string; client_request_id?: string } {
  const t = (v ?? '').trim()
  if (!t) return {}
  return kind === 'client' ? { client_request_id: t } : { request_id: t }
}

/** 按标签聚合行的显示名 */
export function tagLabel(it: { tag?: string | null; other?: boolean }, otherCount = 0): string {
  if (it.other) return otherCount > 0 ? `其他 ${otherCount} 个标签` : '其他标签'
  if (!it.tag) return '未打标签'
  return it.tag
}

/** 按标签聚合是否值得展示：至少有一行带标签（全是「未打标签」时只给接入说明） */
export function hasTagged(items: { tag?: string | null; other?: boolean; req_n: number }[]): boolean {
  return items.some((x) => (x.other || !!x.tag) && x.req_n > 0)
}

/** 标签筛选下拉选项：近 31 天用过的标签（按消费从高到低，后端已排好）+ 「未打标签」 */
export function tagOptions(items: { tag?: string | null; other?: boolean }[]): { value: string; label: string }[] {
  const seen = new Set<string>()
  const out: { value: string; label: string }[] = []
  for (const x of items) {
    if (x.other || !x.tag || seen.has(x.tag)) continue
    seen.add(x.tag)
    out.push({ value: x.tag, label: x.tag })
  }
  out.push({ value: UNTAGGED, label: '未打标签' })
  return out
}
