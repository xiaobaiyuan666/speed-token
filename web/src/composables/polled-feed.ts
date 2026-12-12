/**
 * 实时回报列表的轮询（买家总览「成交回报」、卖家概览「卖出回报」共用）。
 * 每 intervalMs 拉一次最新几条；页面切到后台暂停，回到前台立刻补拉；同一时间只发一个请求；
 * 新出现的行（按 key）放进 fresh，1.2 秒后清掉，用来高亮。首次加载不算新行。
 */
import { onBeforeUnmount, onMounted, ref, type Ref } from 'vue'

export function usePolledFeed<T>(fetcher: () => Promise<T[]>, keyOf: (row: T) => string, intervalMs = 10_000, errText: (e: unknown) => string = String) {
  const rows = ref<T[]>([]) as Ref<T[]>
  const loading = ref(true)
  const error = ref('')
  const fresh = ref(new Set<string>())
  let timer: ReturnType<typeof setTimeout> | null = null
  let first = true
  let stopped = false
  let inFlight = false

  async function pull() {
    if (inFlight) return
    inFlight = true
    try {
      const items = await fetcher()
      if (!first) {
        const seen = new Set(rows.value.map(keyOf))
        const added = items.map(keyOf).filter((k) => !seen.has(k))
        if (added.length) {
          fresh.value = new Set(added)
          setTimeout(() => (fresh.value = new Set()), 1200)
        }
      }
      rows.value = items
      error.value = ''
      first = false
    } catch (e) {
      if (!rows.value.length) error.value = errText(e)
    } finally {
      loading.value = false
      inFlight = false
    }
  }

  function schedule() {
    if (timer) clearTimeout(timer)
    if (stopped || document.visibilityState !== 'visible') return
    timer = setTimeout(async () => {
      await pull()
      schedule()
    }, intervalMs)
  }

  function onVisible() {
    if (document.visibilityState === 'visible') {
      void pull().then(schedule)
    } else if (timer) {
      clearTimeout(timer)
      timer = null
    }
  }

  onMounted(async () => {
    await pull()
    schedule()
    document.addEventListener('visibilitychange', onVisible)
  })
  onBeforeUnmount(() => {
    stopped = true
    if (timer) clearTimeout(timer)
    document.removeEventListener('visibilitychange', onVisible)
  })

  return { rows, loading, error, fresh, pull }
}
