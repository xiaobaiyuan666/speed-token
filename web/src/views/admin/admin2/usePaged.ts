/**
 * 分页列表：加载态、错误态、页码。fetcher 收到 { page, page_size } 返回 Page<T>。
 * 列表加载失败时由 http.ts 默认弹中文提示，这里另记 error 让表格显示「加载失败，点此重试」。
 */
import { reactive, ref, shallowRef } from 'vue'
import type { Page } from '@/api/types'

export function usePaged<T>(fetcher: (q: { page: number; page_size: number }) => Promise<Page<T>>, pageSize = 20) {
  const items = shallowRef<T[]>([])
  const loading = ref(false)
  const error = ref(false)
  const pager = reactive({ current: 1, pageSize, total: 0, showTotal: true, showPageSize: true, pageSizeOptions: [10, 20, 50, 100] })
  let seq = 0

  async function load(page = pager.current) {
    const my = ++seq
    loading.value = true
    error.value = false
    try {
      const r = await fetcher({ page, page_size: pager.pageSize })
      if (my !== seq) return
      items.value = r?.items ?? []
      pager.total = r?.total ?? 0
      pager.current = r?.page ?? page
    } catch {
      if (my !== seq) return
      error.value = true
      items.value = []
      pager.total = 0
    } finally {
      if (my === seq) loading.value = false
    }
  }

  const reload = () => load(1)
  const onPageChange = (p: number) => load(p)
  const onPageSizeChange = (s: number) => {
    pager.pageSize = s
    load(1)
  }

  return { items, loading, error, pager, load, reload, onPageChange, onPageSizeChange }
}

/** 只取总数（页签上的待办数字），失败返回 null，不弹提示 */
export async function countOf(fetcher: () => Promise<Page<unknown>>): Promise<number | null> {
  try {
    const r = await fetcher()
    return r?.total ?? 0
  } catch {
    return null
  }
}
