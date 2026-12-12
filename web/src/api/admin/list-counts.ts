/**
 * 管理端列表页签上的数字一次取齐。
 * GET /admin/list-counts?u=<列表地址>&u=…：服务端逐个按原列表接口（同一套筛选与角色权限）取 total，
 * 返回 {counts: [n | null]}，与 u 顺序一致；某一项无权限或出错为 null（server/internal/admin/listcounts.go）。
 */
import { buildUrl, http, type Query, type RequestOptions } from '../http'

/** 一个页签数字对应的列表：[接口路径（/admin/ 开头）, 查询参数]；null 表示当前角色不取这个数 */
export type CountSpec = readonly [path: string, query?: Query] | null

/** 最多 12 个，与后端 listCountsMax 一致 */
export const LIST_COUNTS_MAX = 12

/** 按键一次取齐各页签数字；请求失败时全部为 null（页面不显示数字，不弹错） */
export async function listCounts<K extends string>(spec: Record<K, CountSpec>, opts?: RequestOptions): Promise<Record<K, number | null>> {
  const keys = Object.keys(spec) as K[]
  const out = Object.fromEntries(keys.map((k) => [k, null])) as Record<K, number | null>
  const asked = keys.filter((k) => spec[k])
  if (!asked.length) return out
  const u = asked.map((k) => {
    const [path, query] = spec[k]!
    return buildUrl(path, query)
  })
  try {
    const r = await http.get<{ counts: (number | null)[] }>('/admin/list-counts', { silent: true, ...opts, query: { u } })
    asked.forEach((k, i) => (out[k] = r?.counts?.[i] ?? null))
  } catch {
    /* 全部保持 null */
  }
  return out
}
