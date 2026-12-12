/**
 * 抽屉链接直达：列表页的详情抽屉与地址栏 ?id=<对外编号> 同步。
 * - 打开抽屉时把 id 写进地址栏（router.replace，保留其它参数），关闭时去掉；刷新、复制链接都能回到同一条记录；
 * - 带 ?id= 进页面时直接打开那条记录（不在当前页时由 open 自己按编号去取）；旧链接的 ?open= 同样认；
 * - 停在本页时地址栏的 id 被改（待办、通知点到同一页的另一条），跟着打开那一条；
 * - 一页有几个页签各带抽屉时，用 active 指明当前归谁管，其余抽屉不读不写；切页签时用 useQueryTab 的 clear 带上 'id'。
 * 只认 route.query，不认路由路径，所以页面被嵌进别的页面当页签也能用。
 */
import { onMounted, watch } from 'vue'
import { useRoute, useRouter, type LocationQuery } from 'vue-router'

export const DRAWER_ID_KEY = 'id'

// 与 route-query.ts 的 queryStr 相同；这里单独写一份，让单测（node --test）不用解析无扩展名的相对导入
function queryStr(v: unknown): string {
  if (Array.isArray(v)) return typeof v[0] === 'string' ? v[0] : ''
  return typeof v === 'string' ? v : ''
}
/** 旧链接用的别名（通知、待办以前带 ?open=） */
const LEGACY_KEY = 'open'

/** 地址栏里要直达的记录编号：先看 id，再看旧的 open；给了 prefixes 时只认这些前缀（如 ['dsp_']） */
export function deepId(query: Record<string, unknown>, prefixes?: readonly string[]): string {
  const v = queryStr(query[DRAWER_ID_KEY]) || queryStr(query[LEGACY_KEY])
  if (!v) return ''
  if (prefixes?.length && !prefixes.some((p) => v.startsWith(p))) return ''
  return v
}

/**
 * 抽屉开着 id、关着 null 时地址栏应有的参数；和现在一样返回 null（不用改）。
 * 写入或去掉 id 时一并去掉旧的 open，免得关了抽屉刷新又打开。
 */
export function queryWithId<Q extends Record<string, unknown>>(query: Q, id: string | null): Q | null {
  const cur = queryStr(query[DRAWER_ID_KEY])
  const hasLegacy = query[LEGACY_KEY] !== undefined
  if (!hasLegacy && (id ? cur === id && !Array.isArray(query[DRAWER_ID_KEY]) : query[DRAWER_ID_KEY] === undefined)) return null
  const q: Record<string, unknown> = { ...query }
  delete q[LEGACY_KEY]
  if (id) q[DRAWER_ID_KEY] = id
  else delete q[DRAWER_ID_KEY]
  return q as Q
}

export interface DrawerIdOptions {
  /** 抽屉是否开着 */
  visible: () => boolean
  /** 抽屉当前这条记录的对外编号 */
  id: () => string | null | undefined
  /** 按编号打开抽屉（列表里没有就自己去取） */
  open: (id: string) => unknown
  /** 只认这些前缀的编号，别的忽略 */
  prefixes?: readonly string[]
  /** 多个页签各有抽屉时，当前是否归这个抽屉管 id（默认一直是） */
  active?: () => boolean
}

export function useDrawerId(o: DrawerIdOptions): void {
  const route = useRoute()
  const router = useRouter()
  // 只管本页：离开本页（路由变了）时不读也不写
  const path = route.path
  const active = () => route.path === path && (o.active ? o.active() : true)

  function openFromQuery() {
    if (!active()) return
    const id = deepId(route.query, o.prefixes)
    if (id && (id !== o.id() || !o.visible())) void o.open(id)
  }

  onMounted(openFromQuery)

  watch(
    () => [o.visible(), o.id(), active()] as const,
    ([vis, id, act], old) => {
      if (!act) return
      // 刚切到这个页签且抽屉没开：地址栏若带着 id，交给下面的读取逻辑打开，不在这里清掉
      if (old && !old[2] && !vis) return openFromQuery()
      const q = queryWithId(route.query as LocationQuery, vis && id ? id : null)
      if (q) void router.replace({ query: q })
    },
  )

  watch(() => [route.query[DRAWER_ID_KEY], route.query[LEGACY_KEY]], openFromQuery)
}
