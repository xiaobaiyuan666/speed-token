/**
 * 卖家统一待办：顶栏「待办 N」下拉、内容区横幅、侧栏（是否供应商、收到的争议角标）、卖家概览、
 * 我的挂牌「怎么办」共用一份。UserLayout 在卖家中心里每 60 秒和切换页面时刷新；失败不提示，保留上一次的结果。
 * hasCases：卖家有没有过（已披露的）认定程序，决定侧栏「认定程序」显不显示；有待申诉待办即为有，
 * 否则首次加载时查一次 GET /sell/cases?page_size=1（只查到有为止，之后不再查）。
 */
import { defineStore } from 'pinia'
import { ref } from 'vue'
import { getSellerTodos, type SellerTodos } from '@/api/console/sell-todos'
import { listSellerCases } from '@/api/console/cases'

export const useSellerTodosStore = defineStore('seller-todos', () => {
  const data = ref<SellerTodos | null>(null)
  const error = ref('')
  const hasCases = ref(false)
  let casesChecked = false
  let inflight: Promise<void> | null = null
  let last = 0

  /** force=false 时 10 秒内不重复请求（快速切页） */
  async function load(force = false): Promise<void> {
    if (inflight) return inflight
    if (!force && Date.now() - last < 10_000 && data.value) return
    inflight = (async () => {
      try {
        data.value = await getSellerTodos({ silent: true })
        error.value = ''
        last = Date.now()
        if (data.value.todos?.some((t) => t.type === 'case_appeal_pending')) hasCases.value = true
        else void checkCases()
      } catch (e) {
        error.value = (e as Error)?.message || '待办加载失败'
      } finally {
        inflight = null
      }
    })()
    return inflight
  }
  async function checkCases() {
    if (hasCases.value || casesChecked) return
    casesChecked = true
    try {
      hasCases.value = (await listSellerCases({ page_size: 1 }, { silent: true })).total > 0
    } catch {
      casesChecked = false // 下一轮再查
    }
  }
  /** 卖家认定程序页加载到记录时直接标上 */
  function markCases() {
    hasCases.value = true
  }
  /** 侧栏角标：待申诉的认定程序数 */
  const casesToAppeal = () => data.value?.todos?.find((t) => t.type === 'case_appeal_pending')?.count ?? 0
  function clear() {
    data.value = null
    last = 0
    hasCases.value = false
    casesChecked = false
  }
  return { data, error, hasCases, load, clear, markCases, casesToAppeal }
})
