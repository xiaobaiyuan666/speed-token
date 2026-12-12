/**
 * 页签、筛选与地址栏同步：待办直达带 ?tab=&sub=&status=，各页统一用这里读写。
 * - 进页面时按地址栏取初值（不在可选值里的落到默认值）；
 * - 页面里切换时 router.replace 写回地址栏（刷新、复制链接都还在原页签）；
 * - 停在本页时地址栏被改（顶栏待办点到同一页），值跟着变。
 * 顶栏点到同一路由时 AdminLayout 还会让页面重新挂载，所以只在初始化时读地址栏的页面也能落对。
 */
import { ref, watch, type Ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'

/** 取地址栏里一个字符串参数（数组取第一个，没有返回 ''） */
export function queryStr(v: unknown): string {
  if (Array.isArray(v)) return typeof v[0] === 'string' ? v[0] : ''
  return typeof v === 'string' ? v : ''
}

/** 在可选值里就用它，否则用默认值 */
export function pickQuery<T extends string>(v: unknown, allowed: readonly T[], def: T): T {
  const s = queryStr(v)
  return (allowed as readonly string[]).includes(s) ? (s as T) : def
}

/**
 * 把一组参数合进地址栏 query：值为空串 / undefined 的删掉，其余写入。
 * 返回新 query；与原 query 一致时返回 null（不用 replace）。
 */
export function patchQuery(query: Record<string, unknown>, patch: Record<string, string | undefined>): Record<string, unknown> | null {
  const q: Record<string, unknown> = { ...query }
  let changed = false
  for (const [k, v] of Object.entries(patch)) {
    if (v) {
      if (queryStr(q[k]) !== v || Array.isArray(q[k])) changed = true
      q[k] = v
    } else if (k in q) {
      changed = true
      delete q[k]
    }
  }
  return changed ? q : null
}

/**
 * 地址栏 key 等于 value 时执行 fn（已经相等立即执行，否则等地址栏切过去再执行一次）。
 * KeepAlive 页签切回时外层的 router.replace 还没完成，用它等外层写完 ?tab= 再写回子页签自己的筛选。
 */
export function whenQuery(route: { query: Record<string, unknown> }, key: string, value: string, fn: () => void): void {
  if (queryStr(route.query[key]) === value) return fn()
  const stop = watch(
    () => route.query[key],
    (v) => {
      if (queryStr(v) !== value) return
      stop()
      fn()
    },
  )
}

/**
 * 与地址栏 key（默认 tab）双向同步的页签值。
 * `keep`：写回地址栏时保留哪些别的参数（默认全保留）；切换页签时通常要清掉上一个页签的 sub、status，传 clear。
 */
export function useQueryTab<T extends string>(
  allowed: readonly T[],
  def: T | (() => T),
  opts: { key?: string; clear?: string[] } = {},
): Ref<T> {
  const route = useRoute()
  const router = useRouter()
  const key = opts.key ?? 'tab'
  const dflt = () => (typeof def === 'function' ? (def as () => T)() : def)
  const read = () => pickQuery(route.query[key], allowed, dflt())
  const val = ref(read()) as Ref<T>
  // 只管本页：离开本页（路由变了）时不读也不写，免得把别的页面的地址栏改掉
  const path = route.path
  watch(val, (v) => {
    if (route.path !== path || queryStr(route.query[key]) === v) return
    const q: Record<string, unknown> = { ...route.query, [key]: v }
    for (const c of opts.clear ?? []) delete q[c]
    void router.replace({ query: q as Record<string, string> })
  })
  watch(
    () => route.query[key],
    () => {
      // 参数被去掉（比如外层切页签时清掉了 sub）时不跟着改，免得把默认值又写回地址栏
      if (route.path !== path || route.query[key] === undefined) return
      const v = read()
      if (v !== val.value) val.value = v
    },
  )
  return val
}
