/**
 * 管理端待办：顶栏徽标、侧栏每项角标、统一待办工作台、平台采购页共用一份。
 * 数据来自轻量的 GET /api/admin/todos（AdminLayout 每 60 秒和切换路由时刷新；失败不提示，保留上一次的结果）。
 * 管理端任何写操作成功后（api/http.ts setAdminWriteHandler，AdminLayout 注册）调 refreshSoon，防抖 1 秒再刷新，处理完一单数字立刻跟上。
 * - items：待我处理（按四眼规则排除我自己发起、要别人复核的）
 * - waiting：我发起、等别人（只读）
 * - countFor(path)：侧栏某个菜单下的待办数（按待办落点的路径归到菜单）
 * - targetFor(path)：点有角标的菜单时直达的待办落点（没有待办为 null）
 */
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { getAdminTodos, type AdminTodo, type WaitingTodo } from '@/api/admin/overview'
import { MENU_PATH_MERGE } from '@/layouts/admin-menu'

/** 待办落点 → 侧栏菜单路径（旧地址归到合并后的新页） */
const menuPath = (target: string) => {
  const p = target.split('?')[0]
  return MENU_PATH_MERGE[p] ?? p
}

/** 写操作后刷新待办的防抖时长（毫秒） */
export const REFRESH_DEBOUNCE_MS = 1000

export const useAdminTodosStore = defineStore('admin-todos', () => {
  const items = ref<AdminTodo[]>([])
  const waiting = ref<WaitingTodo[]>([])
  const total = ref(0)
  const loadedAt = ref(0)
  let inflight: Promise<void> | null = null

  async function load(): Promise<void> {
    if (inflight) return inflight
    inflight = (async () => {
      try {
        const r = await getAdminTodos({ silent: true, skipAuthRedirect: true })
        items.value = r.items
        waiting.value = r.waiting
        total.value = r.total
        loadedAt.value = Date.now()
      } catch {
        /* 下一轮再试 */
      } finally {
        inflight = null
      }
    })()
    return inflight
  }

  /** 写操作后防抖刷新：delayMs 内多次写只刷一次（批量通过、连续处理时不刷屏） */
  let soonTimer: ReturnType<typeof setTimeout> | null = null
  function refreshSoon(delayMs = REFRESH_DEBOUNCE_MS) {
    if (soonTimer) clearTimeout(soonTimer)
    soonTimer = setTimeout(() => {
      soonTimer = null
      void load()
    }, delayMs)
  }

  function clear() {
    if (soonTimer) clearTimeout(soonTimer)
    soonTimer = null
    items.value = []
    waiting.value = []
    total.value = 0
  }

  const hasOverdue = computed(() => items.value.some((t) => t.overdue))

  /** 侧栏角标：按待办落点的路径归到菜单（/admin/procurement?tab=… → /admin/procurement） */
  const byPath = computed(() => {
    const m = new Map<string, number>()
    for (const t of items.value) {
      const path = menuPath(t.target)
      m.set(path, (m.get(path) ?? 0) + t.count)
    }
    return m
  })
  const countFor = (path: string) => byPath.value.get(path) ?? 0
  /** 侧栏点有角标的菜单时直达待办所在页签（先超期的，再按条数多的）；没有待办返回 null，照常打开菜单默认页 */
  const targetFor = (path: string): string | null => {
    const hits = items.value.filter((t) => t.count > 0 && menuPath(t.target) === path)
    if (!hits.length) return null
    hits.sort((a, b) => Number(!!b.overdue) - Number(!!a.overdue) || b.count - a.count)
    return hits[0].target
  }
  const overdueFor = (path: string) => items.value.some((t) => t.overdue && menuPath(t.target) === path)

  return { items, waiting, total, loadedAt, load, refreshSoon, clear, hasOverdue, countFor, overdueFor, targetFor }
})
