/**
 * 手机宽度下把控制台内容区里的表格改成卡片：
 * 每行一张卡片，每格前面带上列标题（td 的 data-label）。卡片样式在 styles/mobile.css，开关是布局给内容区 main 加的 .st-m-cards 类
 * （不往 .arco-table 上加类：Arco 表格重渲染时会整串改写自己的 class，加上的类会被冲掉）。
 * 只管内容区（.st-content）里的表格；弹窗、抽屉里的表格不在内容区，仍是整块左右滑动。
 * 某张表不想改卡片（比如列很少、本来就窄）就给 a-table 加 class="st-m-scroll"。
 * 用 MutationObserver 跟着翻页、筛选、异步加载重新贴标题；只监听增删节点，自己写 data-label 不会再触发。
 */
import { watch, type Ref } from 'vue'

/** 这张表自己的 <table>（不含展开行里嵌套的子表）；固定表头时表头和表体是两个 <table> */
function ownTables(t: HTMLElement): HTMLTableElement[] {
  return Array.from(t.querySelectorAll<HTMLTableElement>('table')).filter((el) => el.closest('.arco-table') === t)
}

function headerTitles(tables: HTMLTableElement[]): string[] {
  // 多层表头只取最后一行；有 colspan 的按跨列数展开
  const head = tables.find((el) => el.tHead && el.tHead.rows.length)?.tHead
  const last = head ? head.rows[head.rows.length - 1] : undefined
  if (!last) return []
  const out: string[] = []
  for (const th of Array.from(last.cells)) {
    const t = (th.textContent ?? '').replace(/\s+/g, ' ').trim()
    for (let i = 0; i < (th.colSpan || 1); i++) out.push(t)
  }
  return out
}

/** 一行各格的列标题：跨多列的格（展开行、空数据行）不带标题；titles 已按 colspan 展开 */
export function cellLabels(titles: string[], spans: number[]): string[] {
  let col = 0
  return spans.map((n) => {
    const span = n || 1
    const label = span > 1 ? '' : titles[col] ?? ''
    col += span
    return label
  })
}

export function labelTable(table: HTMLElement) {
  const tables = ownTables(table)
  const titles = headerTitles(tables)
  for (const el of tables) {
    for (const body of Array.from(el.tBodies)) {
      for (const tr of Array.from(body.rows)) {
        const cells = Array.from(tr.cells)
        const labels = cellLabels(titles, cells.map((td) => td.colSpan))
        cells.forEach((td, i) => {
          if (td.getAttribute('data-label') !== labels[i]) td.setAttribute('data-label', labels[i])
        })
      }
    }
  }
}

function apply(root: HTMLElement, on: boolean) {
  if (!on) return
  for (const t of Array.from(root.querySelectorAll<HTMLElement>('.arco-table'))) labelTable(t)
}

/** 在布局里调用一次：root 是内容区元素，mobile 是是否手机宽度 */
export function useTableCards(root: Ref<HTMLElement | null | undefined>, mobile: Readonly<Ref<boolean>>) {
  let mo: MutationObserver | null = null
  // 用 setTimeout 合并一批变动（后台标签页里 requestAnimationFrame 不跑）
  let timer: ReturnType<typeof setTimeout> | null = null
  const schedule = () => {
    if (timer) return
    timer = setTimeout(() => {
      timer = null
      if (root.value) apply(root.value, mobile.value)
    }, 30)
  }
  watch(
    () => [root.value, mobile.value] as const,
    ([el, on]) => {
      mo?.disconnect()
      mo = null
      if (!el) return
      apply(el, on)
      if (on) {
        mo = new MutationObserver(schedule)
        mo.observe(el, { childList: true, subtree: true, characterData: true })
      }
    },
    { immediate: true, flush: 'post' },
  )
  return () => {
    mo?.disconnect()
    if (timer) clearTimeout(timer)
  }
}
