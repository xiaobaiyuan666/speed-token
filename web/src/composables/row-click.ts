/**
 * 列表行点击打开详情：
 * 有「详情 / 查看 / 审核」入口的管理端列表，整行可点开，行上手型光标、悬停底色（样式在 styles/theme.css 的 .st-row-click）。
 * 行内按钮、链接、勾选、输入框、展开按钮、下拉等自己处理点击，不触发打开；正在拖选文字（复制编号）时也不打开。
 *
 *   const rowClick = useRowClick((r: Order) => openDetail(r))
 *   <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" ...>
 *
 * 只对部分行生效时传 enabled；表格原来就有 row-class 的传 rowClass，两者合并。
 */

export const ROW_CLICK_CLASS = 'st-row-click'

/** 行内自己处理点击的元素：命中这些（或在它们里面）时不打开详情 */
export const ROW_CLICK_IGNORE = [
  'a',
  'button',
  'input',
  'textarea',
  'select',
  'label',
  '[role="button"]',
  '[role="checkbox"]',
  '[role="radio"]',
  '[role="switch"]',
  '.arco-btn',
  '.arco-link',
  '.arco-checkbox',
  '.arco-radio',
  '.arco-switch',
  '.arco-select',
  '.arco-input-wrapper',
  '.arco-tag-checkable',
  '.arco-table-expand-btn',
  '.arco-table-cell-expand-icon',
  '.arco-table-td.arco-table-operation',
  '[data-no-row-click]',
].join(',')

type ClosestTarget = { closest?: (sel: string) => unknown } | null | undefined

/** 点击是否落在行内可交互元素上 */
export function hitsInteractive(target: ClosestTarget): boolean {
  return !!target?.closest?.(ROW_CLICK_IGNORE)
}

/** 是否正在拖选文字 */
function selecting(): boolean {
  const sel = typeof window !== 'undefined' ? window.getSelection?.() : null
  return !!sel && !sel.isCollapsed && sel.toString().trim() !== ''
}

// eslint-disable-next-line @typescript-eslint/no-explicit-any
export function useRowClick<T = any>(
  open: (record: T) => void,
  opts: { enabled?: (record: T) => boolean; rowClass?: (record: T, index: number) => string } = {},
) {
  const can = (r: T) => (opts.enabled ? opts.enabled(r) : true)
  return {
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    rowClass: (record: any, index: number): string => {
      const own = opts.rowClass?.(record as T, index) ?? ''
      return can(record as T) ? (own ? `${own} ${ROW_CLICK_CLASS}` : ROW_CLICK_CLASS) : own
    },
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    onRowClick: (record: any, ev?: Event) => {
      if (!can(record as T)) return
      if (hitsInteractive(ev?.target as ClosestTarget)) return
      if (selecting()) return
      open(record as T)
    },
  }
}
