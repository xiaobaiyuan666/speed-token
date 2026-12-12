/**
 * 审核抽屉「上一条 / 下一条」「处理并下一条」：按当前列表（当前页签、筛选、排序、当前页）的顺序切换。
 * - 列表页：const nav = useListNav(rows, (r) => r.id, open)，打开时 nav.track(row)，抽屉 @prev/@next 调 nav.go(-1/1)，
 *   抽屉处理完（@processed）调 nav.afterProcessed(load)：开着「处理后自动打开下一条」时先重新拉列表，再打开原位置上的下一条
 *   （处理过的单子离开待审核列表，原位置就是下一条）；没有下一条时关抽屉并提示。
 * - 抽屉：DrawerNav 组件放在底部，快捷键 J 下一条、K 上一条（光标在输入框里时不响应）。
 */
import { computed, onBeforeUnmount, ref, watch, type Ref } from 'vue'
import { Message } from '@arco-design/web-vue'

const AUTO_KEY = 'st_admin_auto_next'
function readAuto(): boolean {
  try {
    return localStorage.getItem(AUTO_KEY) !== '0'
  } catch {
    return true
  }
}
/** 「处理后自动打开下一条」：全后台共用一个开关，默认开，记在本浏览器 */
export const autoNext = ref(readAuto())
watch(autoNext, (v) => {
  try {
    localStorage.setItem(AUTO_KEY, v ? '1' : '0')
  } catch {
    // 存不了只在本次生效
  }
})

export function useListNav<T>(rows: Ref<T[]>, idOf: (t: T) => string, open: (t: T) => void, close: () => void) {
  const currentId = ref('')
  let lastIdx = -1
  const idx = computed(() => rows.value.findIndex((r) => idOf(r) === currentId.value))
  const hasPrev = computed(() => idx.value > 0)
  const hasNext = computed(() => idx.value >= 0 && idx.value < rows.value.length - 1)

  function track(t: T) {
    currentId.value = idOf(t)
    lastIdx = rows.value.findIndex((r) => idOf(r) === currentId.value)
  }
  function go(d: 1 | -1) {
    const t = rows.value[idx.value + d]
    if (!t) return
    track(t)
    open(t)
  }
  async function afterProcessed(reload: () => Promise<unknown>) {
    if (!autoNext.value) {
      await reload()
      return
    }
    const before = lastIdx
    await reload()
    // 刚处理的单子还在列表里（如已通过页签）就取它的下一条；已离开就取原位置
    const still = rows.value.findIndex((r) => idOf(r) === currentId.value)
    const t = still >= 0 ? rows.value[still + 1] : rows.value[Math.max(before, 0)]
    if (t) {
      track(t)
      open(t)
    } else {
      close()
      Message.info('当前列表已经处理完了')
    }
  }
  return { track, go, hasPrev, hasNext, afterProcessed }
}

/** 抽屉里的快捷键：J 下一条、K 上一条；焦点在输入框、文本框、可编辑区域时不响应 */
export function useNavKeys(active: () => boolean, onPrev: () => void, onNext: () => void) {
  function onKey(e: KeyboardEvent) {
    if (!active() || e.ctrlKey || e.metaKey || e.altKey) return
    const t = e.target as HTMLElement | null
    if (t && (t.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(t.tagName))) return
    if (e.key === 'j' || e.key === 'J') {
      e.preventDefault()
      onNext()
    } else if (e.key === 'k' || e.key === 'K') {
      e.preventDefault()
      onPrev()
    }
  }
  window.addEventListener('keydown', onKey)
  onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
}
